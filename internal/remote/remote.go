// Package remote は remote agent モードの Tailscale ノード (host 側 sidecar) と、
// Tailscale から届いた SSH を vsock 経由でゲストへ中継するブリッジを扱う。
//
// VM ごとに userspace-networking の tailscaled を 1 つ起動し、ephemeral ノードとして
// Tailscale に参加させる。auth key は host 側の tailscaled にだけ渡し、ゲストには
// 置かない。ゲストの sshd は 127.0.0.1:22 だけを待ち受け、SSH 接続は vsock 上の
// 専用ポートから中継される。ゲストから tailnet へ出る経路は追加しない。
package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Info は remote agent の接続情報。work ディレクトリの remote.json に保存する。
type Info struct {
	Hostname   string   `json:"hostname"`
	DNSName    string   `json:"dns_name,omitempty"`
	IPs        []string `json:"ips,omitempty"`
	SSHUser    string   `json:"ssh_user"`
	SSHCommand string   `json:"ssh_command"`
	SSHPort    int      `json:"ssh_port"`
	CID        uint32   `json:"cid,omitempty"`
}

// InfoPath は remote.json のパスを返す。
func InfoPath(workDir string) string { return filepath.Join(workDir, "remote.json") }

// WriteInfo は接続情報を remote.json に書く (0600)。
func WriteInfo(path string, info Info) error {
	b, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

// ReadInfo は remote.json を読む。
func ReadInfo(path string) (Info, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Info{}, err
	}
	var info Info
	if err := json.Unmarshal(b, &info); err != nil {
		return Info{}, err
	}
	return info, nil
}

// Hostname は Tailscale のホスト名を組み立てる。DNS ラベルとして使える文字だけを残す。
func Hostname(prefix, suffix string) string {
	clean := func(s string) string {
		s = strings.ToLower(s)
		var b strings.Builder
		lastDash := false
		for _, r := range s {
			ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
			if ok {
				b.WriteRune(r)
				lastDash = false
			} else if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
		return strings.Trim(b.String(), "-")
	}
	p := clean(prefix)
	if p == "" {
		p = "quagent"
	}
	s := clean(suffix)
	name := p
	if s != "" {
		name = p + "-" + s
	}
	if len(name) > 63 {
		name = strings.TrimRight(name[:63], "-")
	}
	if name == "" {
		return "quagent-vm"
	}
	return name
}

// Config は sidecar の起動設定。
type Config struct {
	WorkDir       string
	Hostname      string
	AuthKey       string
	SSHPort       int
	CID           uint32
	DialGuest     func() (net.Conn, error)
	TailscaleBin  string
	TailscaledBin string
	Logf          func(string, ...any)
	// PollInterval と ReadyTimeout は主にテスト用 (0 なら既定値)。
	PollInterval time.Duration
	ReadyTimeout time.Duration
}

// ResolveBin はコマンドの場所を返す。configured に設定で指定された場所があれば
// それを実行できるか確かめて使い、空なら PATH から探す。setting はエラーに出す
// 設定項目名 (例: remote.tailscaled_bin)。
func ResolveBin(name, setting, configured string) (string, error) {
	if configured != "" {
		path, err := exec.LookPath(configured)
		if err != nil {
			return "", fmt.Errorf("%s に指定した %s を実行できない: %w", setting, configured, err)
		}
		return path, nil
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("%s コマンドが見つからない (%s で場所を指定できる): %w", name, setting, err)
	}
	return path, nil
}

// Access は起動した sidecar のハンドル。
type Access struct {
	Info  Info
	dir   string
	tsBin string

	socket     string
	bridgeLn   net.Listener
	bridgeDone chan struct{}
	proc       *exec.Cmd
	exited     chan error

	closeOnce sync.Once
}

// Start は per-run の tailscaled を起動し、ephemeral auth key でノードとして参加させ、
// Tailscale 上の SSH ポートをゲストへの vsock ブリッジへ転送する。
func Start(ctx context.Context, cfg Config) (*Access, error) {
	if cfg.WorkDir == "" {
		return nil, fmt.Errorf("WorkDir が必要")
	}
	if cfg.Hostname == "" {
		return nil, fmt.Errorf("Hostname が必要")
	}
	if cfg.AuthKey == "" {
		return nil, fmt.Errorf("Tailscale の auth key が必要")
	}
	if cfg.SSHPort == 0 {
		cfg.SSHPort = 22
	}
	if cfg.DialGuest == nil {
		return nil, fmt.Errorf("DialGuest が必要")
	}
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	poll := cfg.PollInterval
	if poll <= 0 {
		poll = 500 * time.Millisecond
	}
	timeout := cfg.ReadyTimeout
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	tsBin, err := ResolveBin("tailscale", "remote.tailscale_bin", cfg.TailscaleBin)
	if err != nil {
		return nil, err
	}
	tsdBin, err := ResolveBin("tailscaled", "remote.tailscaled_bin", cfg.TailscaledBin)
	if err != nil {
		return nil, err
	}

	dir := filepath.Join(cfg.WorkDir, "remote")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	logFile, err := os.OpenFile(filepath.Join(dir, "tailscaled.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer logFile.Close()

	bridgeLn, bridgePort, err := startSSHBridge(cfg.DialGuest)
	if err != nil {
		return nil, fmt.Errorf("SSH ブリッジを開始できない: %w", err)
	}
	started := false
	defer func() {
		if !started {
			bridgeLn.Close()
		}
	}()

	socket := filepath.Join(dir, "tailscaled.sock")
	state := filepath.Join(dir, "tailscaled.state")
	proc := exec.Command(tsdBin,
		"--tun=userspace-networking",
		"--state="+state,
		"--socket="+socket,
		"--port=0",
	)
	proc.Stdout = logFile
	proc.Stderr = logFile
	// Pdeathsig は子を作ったスレッドに紐づくため、スレッドを固定した goroutine で
	// Start と Wait を続ける。親が SIGKILL されても tailscaled は道連れになる。
	proc.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	startCh := make(chan error, 1)
	exited := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := proc.Start(); err != nil {
			startCh <- err
			return
		}
		startCh <- nil
		exited <- proc.Wait()
	}()
	if err := <-startCh; err != nil {
		return nil, fmt.Errorf("tailscaled を起動できない: %w", err)
	}

	a := &Access{
		tsBin: tsBin, socket: socket, bridgeLn: bridgeLn,
		proc: proc, exited: exited,
	}
	started = true
	cleanup := func() {
		_ = a.Close(context.Background())
	}
	// tailscaled の socket ができる (status が応答する) まで待つ。
	deadline := time.Now().Add(min(timeout, 15*time.Second))
	for {
		_, _, err := statusAt(ctx, tsBin, socket)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			cleanup()
			return nil, fmt.Errorf("tailscaled が応答しない: %w。ログ: %s", err, filepath.Join(dir, "tailscaled.log"))
		}
		select {
		case err := <-exited:
			cleanup()
			return nil, fmt.Errorf("tailscaled が終了した (%v)。ログ: %s", err, filepath.Join(dir, "tailscaled.log"))
		case <-time.After(poll):
		case <-ctx.Done():
			cleanup()
			return nil, ctx.Err()
		}
	}

	// tailscale up。ephemeral ノードとしての参加は auth key の ephemeral 属性による
	// (`tailscale up` のフラグではない)。auth key は 0600 のファイルに書いて file: 指定で渡し、
	// コマンドライン引数や環境変数には載せない。使い終わったらすぐ消す。
	authKeyPath := filepath.Join(dir, "authkey")
	if err := os.WriteFile(authKeyPath, []byte(cfg.AuthKey), 0o600); err != nil {
		cleanup()
		return nil, fmt.Errorf("auth key の一時ファイルを書けない: %w", err)
	}
	defer os.Remove(authKeyPath)
	up := exec.CommandContext(ctx, tsBin, "--socket="+socket, "up",
		"--hostname="+cfg.Hostname,
		"--auth-key=file:"+authKeyPath,
	)
	if out, err := up.CombinedOutput(); err != nil {
		cleanup()
		return nil, fmt.Errorf("tailscale up に失敗: %v: %s", err, strings.TrimSpace(string(out)))
	}

	// Running になってノード情報が取れるまで待つ。
	var last statusJSON
	deadline = time.Now().Add(timeout)
	for {
		st, raw, err := statusAt(ctx, tsBin, socket)
		if err == nil {
			last = st
			if st.BackendState == "Running" && st.Self != nil && st.Self.DNSName != "" {
				break
			}
		}
		if time.Now().After(deadline) {
			cleanup()
			return nil, fmt.Errorf("Tailscale ノードがオンラインにならない (state=%s): %s。ログ: %s",
				last.BackendState, strings.TrimSpace(string(raw)), filepath.Join(dir, "tailscaled.log"))
		}
		select {
		case err := <-exited:
			cleanup()
			return nil, fmt.Errorf("tailscaled が終了した (%v)。ログ: %s", err, filepath.Join(dir, "tailscaled.log"))
		case <-time.After(poll):
		case <-ctx.Done():
			cleanup()
			return nil, ctx.Err()
		}
	}

	// Tailscale 上の SSH ポートをローカル bridge へ転送する。
	serve := exec.CommandContext(ctx, tsBin, "--socket="+socket, "serve", "--bg",
		fmt.Sprintf("--tcp=%d", cfg.SSHPort),
		fmt.Sprintf("tcp://127.0.0.1:%d", bridgePort),
	)
	if out, err := serve.CombinedOutput(); err != nil {
		cleanup()
		return nil, fmt.Errorf("tailscale serve に失敗: %v: %s", err, strings.TrimSpace(string(out)))
	}

	dns := strings.TrimSuffix(last.Self.DNSName, ".")
	command := "ssh " + "agent@" + dns
	if cfg.SSHPort != 22 {
		command = fmt.Sprintf("ssh -p %d agent@%s", cfg.SSHPort, dns)
	}
	info := Info{
		Hostname:   cfg.Hostname,
		DNSName:    dns,
		IPs:        append([]string(nil), last.Self.TailscaleIPs...),
		SSHUser:    "agent",
		SSHCommand: command,
		SSHPort:    cfg.SSHPort,
		CID:        cfg.CID,
	}
	a.Info = info
	if err := WriteInfo(InfoPath(cfg.WorkDir), info); err != nil {
		cleanup()
		return nil, fmt.Errorf("remote.json を書けない: %w", err)
	}
	logf("Tailscale ノード %s を起動した (%s)", cfg.Hostname, dns)
	return a, nil
}

type statusJSON struct {
	BackendState string `json:"BackendState"`
	Self         *struct {
		HostName     string   `json:"HostName"`
		DNSName      string   `json:"DNSName"`
		TailscaleIPs []string `json:"TailscaleIPs"`
		Online       bool     `json:"Online"`
	} `json:"Self"`
}

func statusAt(ctx context.Context, tsBin, socket string) (statusJSON, []byte, error) {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, tsBin, "--socket="+socket, "status", "--json")
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	raw := out.Bytes()
	if err != nil {
		raw = append(raw, errb.Bytes()...)
		return statusJSON{}, raw, fmt.Errorf("%v: %s", err, strings.TrimSpace(string(raw)))
	}
	var st statusJSON
	if err := json.Unmarshal(raw, &st); err != nil {
		return statusJSON{}, raw, fmt.Errorf("status JSON を解析できない: %w", err)
	}
	return st, raw, nil
}

// Close は Tailscale ノードからログアウトし、tailscaled と SSH ブリッジを止める。
// ephemeral auth key で参加しているのでログアウト (または切断) で tailnet から自動的に消える。
func (a *Access) Close(ctx context.Context) error {
	if a == nil {
		return nil
	}
	a.closeOnce.Do(func() {
		if a.socket != "" {
			bin := a.tsBin
			if bin == "" {
				bin = "tailscale"
			}
			cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			cmd := exec.CommandContext(cctx, bin, "--socket="+a.socket, "logout")
			_ = cmd.Run()
			cancel()
		}
		if a.bridgeLn != nil {
			_ = a.bridgeLn.Close()
		}
		if a.proc != nil && a.proc.Process != nil {
			_ = a.proc.Process.Signal(syscall.SIGTERM)
			select {
			case <-a.exited:
			case <-time.After(5 * time.Second):
				_ = a.proc.Process.Kill()
				select {
				case <-a.exited:
				case <-time.After(2 * time.Second):
				}
			}
		}
	})
	return nil
}

// startSSHBridge は 127.0.0.1 の空きポートで待ち受け、接続をゲストの SSH へ中継する。
func startSSHBridge(dial func() (net.Conn, error)) (net.Listener, int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				up, err := dial()
				if err != nil {
					return
				}
				defer up.Close()
				done := make(chan struct{}, 2)
				go func() { _, _ = io.Copy(up, c); closeWrite(up); done <- struct{}{} }()
				go func() { _, _ = io.Copy(c, up); closeWrite(c); done <- struct{}{} }()
				<-done
				<-done
			}(c)
		}
	}()
	return ln, port, nil
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}
