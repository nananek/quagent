package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/term"

	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/hub"
	"github.com/nananek/quagent/internal/passhash"
	"github.com/nananek/quagent/internal/paths"
	"github.com/nananek/quagent/internal/tailnet"
)

// cmdHub は Web 遠隔操作モード (Tailscale 越しにブラウザからセッションを操作する) を
// 起動する。run 側で登録を有効にしたセッションが対象になる。
func cmdHub(args []string) error {
	if len(args) > 0 && args[0] == "set-password" {
		return cmdHubSetPassword(args[1:])
	}
	fs := flag.NewFlagSet("hub", flag.ExitOnError)
	listen := fs.String("listen", "", `待ち受けアドレス ("tailscale" または host:port。既定: config の hub.listen)`)
	port := fs.Int("port", 0, "待ち受けポート (既定: config の hub.port)")
	baseURL := fs.String("base-url", "", "外部から見た基点 URL (既定: config の hub.base_url)")
	_ = fs.Parse(args)

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	pol := cfg.Hub
	if !pol.IsEnabled() {
		return fmt.Errorf("hub は無効。%s の hub.enabled を true にしてから起動してください", config.Path())
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var (
		addr           string
		base           string
		listenFn       func() (net.Listener, error)
		openCodeListen func() (net.Listener, error)
		openCodeBase   string
		tsSrv          *tailnet.Server
		secure         bool
	)
	if pol.TSNetEnabled() {
		tsPort := pol.TSNet.PortResolved()
		if *port > 0 {
			tsPort = *port
		}
		tsSrv, err = tailnet.Start(ctx, tailnet.Config{
			Hostname: pol.TSNet.HostnameResolved(),
			Dir:      paths.HubTSNetStateDir(),
			Port:     tsPort,
			Logger:   func(s string) { logf("%s", s) },
		})
		if err != nil {
			return err
		}
		defer tsSrv.Close()

		explicitBase := pol.BaseURL
		if *baseURL != "" {
			explicitBase = *baseURL
		}
		base, err = tailnet.ResolveBaseURL(explicitBase, true, tsSrv.DNSName())
		if err != nil {
			return err
		}
		ln := tsSrv.Listener()
		if ln == nil {
			return fmt.Errorf("tsnet の HTTPS リスナーが無い")
		}
		addr = ln.Addr().String()
		listenFn = func() (net.Listener, error) { return ln, nil }
		// opencode Web UI は hub と別オリジン (別ポート) で配信する。
		openCodePort := tsPort + 1
		if openCodePort <= 0 || openCodePort > 65535 {
			return fmt.Errorf("tsnet の opencode 用ポートが範囲外: %d", openCodePort)
		}
		ocLn, err := tsSrv.ListenTLS(openCodePort)
		if err != nil {
			return fmt.Errorf("tsnet で opencode 用 HTTPS を待ち受けできない (:%d): %w", openCodePort, err)
		}
		openCodeListen = func() (net.Listener, error) { return ocLn, nil }
		openCodeBase = "https://" + tsSrv.DNSName() + ":" + strconv.Itoa(openCodePort)
		secure = true
	} else {
		addr, base, err = resolveHubListen(pol, *listen, *port, *baseURL)
		if err != nil {
			return err
		}
	}

	externalTools, etErr := cfg.ExternalTools()
	if etErr != nil {
		logf("外部ツールの一覧を取得できない: %v", etErr)
		externalTools = nil
	}

	srv := hub.New(hub.Config{
		Addr:            addr,
		BaseURL:         base,
		Listen:          listenFn,
		OpenCodeListen:  openCodeListen,
		OpenCodeBaseURL: openCodeBase,
		Secure:          secure,
		WebAuthn: hub.WebAuthnConfig{
			RPID:      pol.WebAuthnRPID(),
			RPOrigins: pol.WebAuthnOrigins(),
		},
		Operator: hub.OperatorAuth{
			Username:     pol.OperatorUsername(),
			PasswordHash: pol.OperatorPasswordHash(),
		},
		RemoteRepos:   cfg.RemoteRepos,
		Remote:        cfg.Remote,
		ExternalTools: externalTools,
		Agents:        AgentCatalog(),
		Logger:        func(s string) { logf("%s", s) },
	})

	go func() {
		<-ctx.Done()
		logf("hub を終了する")
		srv.Close()
	}()

	if cfg.Discord != nil && cfg.Discord.Configured() {
		// MCP の承認依頼も Discord から判断できるよう、中継を開始する。
		// 開始できなくても Web の承認待ち画面で完結するため、起動は止めない。
		if err := srv.EnableMCPDiscordNotify(); err != nil {
			logf("MCP の Discord 中継を開始できない: %v", err)
		}
	}
	logf("hub を起動: %s (run 側は --hub で登録)", srv.BaseURL())
	return srv.Serve(paths.HubSocket())
}

// cmdHubSetPassword は `quagent hub set-password USERNAME` を実行する。
// パスワードは端末からの対話入力だけで受け取り、argv や設定ファイルには平文を載せない。
func cmdHubSetPassword(args []string) error {
	return hubSetPassword(args, func(prompt string) (string, error) {
		return readPasswordInteractive(os.Stdin, os.Stderr, prompt)
	})
}

// hubSetPassword は対話入力を差し替えられる形で set-password の本体を実行する。
func hubSetPassword(args []string, prompt func(string) (string, error)) error {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("hub set-password: ユーザー名を 1 つ指定してください (例: quagent hub set-password alice)")
	}
	username := strings.TrimSpace(args[0])
	if err := config.ValidateHubOperatorUsername(username); err != nil {
		return fmt.Errorf("hub set-password: %w", err)
	}
	pass, err := prompt("パスワード: ")
	if err != nil {
		return err
	}
	if pass == "" {
		return fmt.Errorf("hub set-password: パスワードが空です")
	}
	confirm, err := prompt("パスワード (確認): ")
	if err != nil {
		return err
	}
	if pass != confirm {
		return fmt.Errorf("hub set-password: パスワードが一致しません")
	}
	hash, err := passhash.Hash(pass)
	if err != nil {
		return fmt.Errorf("hub set-password: パスワードのハッシュを作れない: %w", err)
	}
	if err := config.SaveHubOperator(username, hash); err != nil {
		return fmt.Errorf("hub set-password: %w", err)
	}
	fmt.Printf("hub の運用者 %q のパスワードハッシュを %s に保存しました\n", username, config.Path())
	return nil
}

// readPasswordInteractive は端末からパスワードをエコーなしで読む。
func readPasswordInteractive(f *os.File, out io.Writer, prompt string) (string, error) {
	if !term.IsTerminal(int(f.Fd())) {
		return "", fmt.Errorf("パスワードは端末で対話入力してください")
	}
	fmt.Fprint(out, prompt)
	b, err := term.ReadPassword(int(f.Fd()))
	fmt.Fprintln(out)
	if err != nil {
		return "", fmt.Errorf("パスワードを読めない: %w", err)
	}
	return string(b), nil
}

// resolveHubListen は待ち受けアドレスと外部から見た基点 URL を決める。
func resolveHubListen(pol *config.HubPolicy, listenOverride string, portOverride int, baseOverride string) (addr, base string, err error) {
	listen := pol.ListenResolved()
	if listenOverride != "" {
		listen = listenOverride
	}
	port := pol.PortResolved()
	if portOverride > 0 {
		port = portOverride
	}

	if listen == "tailscale" {
		ip, err := tailscaleIP()
		if err != nil {
			return "", "", err
		}
		addr = net.JoinHostPort(ip, strconv.Itoa(port))
	} else {
		addr = listen
		if _, _, e := net.SplitHostPort(listen); e != nil {
			addr = net.JoinHostPort(listen, strconv.Itoa(port))
		}
	}

	base = pol.BaseURL
	if baseOverride != "" {
		base = baseOverride
	}
	if base == "" {
		base = "http://" + addr
	}
	return addr, strings.TrimRight(base, "/"), nil
}

// tailscaleIP は Tailscale の IPv4 アドレスを返す。
func tailscaleIP() (string, error) {
	out, err := exec.Command("tailscale", "ip", "-4").Output()
	if err != nil {
		return "", fmt.Errorf("Tailscale の IP を取得できない (tailscale ip -4): %w", err)
	}
	ip := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	if net.ParseIP(ip) == nil {
		return "", fmt.Errorf("Tailscale の IP が不正: %q", ip)
	}
	return ip, nil
}
