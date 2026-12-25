package guest

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/mdlayher/vsock"
	"github.com/nananek/quagent/internal/sandbox"
)

// SandboxPolicy は VM の中でコマンドにかける一枚 (seccomp / Landlock) の方針。
// Serve が設定ファイルから読み、handle が起動のたびに起動役へ包む。テストでは nil。
var SandboxPolicy *sandbox.Policy

// GuestProxyCacheAddr は guest 内でパッケージキャッシュプロキシの中継を待ち受けるアドレス。
// Flask (5000) など利用者のワークロードが使う既定ポートと衝突しないよう、動的ポート帯の
// 値を使う。host 側が cache から書き換える URL もこのアドレスを指すため、変更は必ずここで行う。
const GuestProxyCacheAddr = "127.0.0.1:51337"

// Serve は VM 内で vsock を待ち受け、host からのコマンドを実行する (`quagent __guest`)。
// 実行するのはこのプロセスのユーザー (作業用の一般ユーザー) の権限。あわせて
// 127.0.0.1:relayPort への接続を host の窓口 (vsock の hostPort) へ中継する。
// hostProxyCachePort が 0 でなければ、GuestProxyCacheAddr への接続を host の
// パッケージキャッシュ窓口 (vsock の hostProxyCachePort) へ中継する。
// SandboxPolicy が有効なら、host から来たコマンドを起動役 (`__sandbox`) 経由で起動し、
// 本人には外せない seccomp / Landlock をかける。
func Serve(relayPort int, hostPort uint32, hostProxyCachePort uint32, remote bool) error {
	policy, err := sandbox.Load(sandbox.ConfigPath)
	if err != nil {
		return fmt.Errorf("sandbox の方針を読めない: %w", err)
	}
	SandboxPolicy = policy
	if policy.On() {
		deny, err := policy.DenyNumbers()
		if err != nil {
			return err
		}
		log.Printf("sandbox: 有効 mode=%s (syscall を %d 個拒否, landlock=%v)", policy.Mode, len(deny), policy.Landlock)
	} else if policy == nil {
		// host が置いたつもりで置けていない場合に、黙って無効にしない。
		log.Printf("sandbox: 方針ファイル %s が無いので無効", sandbox.ConfigPath)
	}
	l, err := vsock.Listen(Port, nil)
	if err != nil {
		return err
	}
	log.Printf("vsock :%d で待ち受け", Port)
	if hostPort != 0 {
		rl, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", relayPort))
		if err != nil {
			return err
		}
		log.Printf("127.0.0.1:%d -> host の窓口 (vsock :%d) を中継", relayPort, hostPort)
		dial := func() (net.Conn, error) { return vsock.Dial(vsock.Host, hostPort, nil) }
		if remote {
			// remote agent ではシェル配下の CLI (quagent) が窓口を使う。外部エージェントが
			// シェルを操作する時点でエージェント本体という区別が無いため、トークンを持つ
			// 要求は受け付ける (実際の許可・PR は引き続き人間が承認する)。
			go relaySimple(rl, dial)
		} else {
			go relay(rl, dial)
		}
	}
	if remote {
		sl, err := vsock.Listen(SSHProxyPort, nil)
		if err != nil {
			return fmt.Errorf("SSH 中継の待ち受けに失敗: %w", err)
		}
		log.Printf("vsock :%d -> 127.0.0.1:22 を中継 (remote agent)", SSHProxyPort)
		go serveSSHProxy(&hostOnly{sl})
	}
	if hostProxyCachePort != 0 {
		dl, err := net.Listen("tcp", GuestProxyCacheAddr)
		if err == nil {
			log.Printf("%s -> host のパッケージキャッシュ (vsock :%d) を中継", GuestProxyCacheAddr, hostProxyCachePort)
			go relaySimple(dl, func() (net.Conn, error) { return vsock.Dial(vsock.Host, hostProxyCachePort, nil) })
		} else {
			log.Printf("パッケージキャッシュ中継の待ち受けに失敗: %v", err)
		}
	}
	if ol, err := vsock.Listen(OpenCodeProxyPort, nil); err == nil {
		log.Printf("vsock :%d -> opencode background service を中継 (host 限定)", OpenCodeProxyPort)
		go serveOpenCodeForward(&hostOnly{ol})
	} else {
		log.Printf("opencode 中継の待ち受けに失敗: %v", err)
	}
	return serve(&hostOnly{l})
}

// serveOpenCodeForward は l への接続を opencode のバックグラウンドサービス
// (service.json の loopback URL) へ中継する。接続元の検証と同時接続上限は
// hostOnly と relaySimple が持つ。ポートは接続ごとに service.json から読むので、
// opencode のサービス再起動でポートが変わっても追従する。
func serveOpenCodeForward(l net.Listener) {
	relaySimple(l, func() (net.Conn, error) {
		addr, err := openCodeServiceAddr()
		if err != nil {
			return nil, err
		}
		return net.DialTimeout("tcp", addr, 5*time.Second)
	})
}

func openCodeServicePath() (string, error) {
	state := strings.TrimSpace(os.Getenv("XDG_STATE_HOME"))
	if state == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "opencode", "service.json"), nil
}

// openCodeServiceAddr は service.json から opencode の loopback サービス先を読む。
// VM 内のファイルなので、http の loopback アドレスだけを許可する。
func openCodeServiceAddr() (string, error) {
	path, err := openCodeServicePath()
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var doc struct {
		URL      string `json:"url"`
		Password string `json:"password"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", fmt.Errorf("service.json が不正: %w", err)
	}
	if doc.Password == "" {
		return "", errors.New("service.json にパスワードが無い")
	}
	u, err := url.Parse(doc.URL)
	if err != nil || u.Scheme != "http" || u.Hostname() == "" {
		return "", fmt.Errorf("service.json の url が不正: %q", doc.URL)
	}
	host := u.Hostname()
	if host != "localhost" {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return "", fmt.Errorf("service.json の url が loopback ではない: %q", doc.URL)
		}
	}
	port := u.Port()
	if port == "" {
		return "", fmt.Errorf("service.json の url にポートが無い: %q", doc.URL)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("service.json のポートが不正: %q", port)
	}
	return net.JoinHostPort(host, port), nil
}

// hostOnly は host (CID 2) 以外からの接続を切る。ほかの VM や、VM の中から自分自身への
// vsock の接続はここで落とす。
type hostOnly struct{ net.Listener }

func (l *hostOnly) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if a, ok := c.RemoteAddr().(*vsock.Addr); ok && a.ContextID == vsock.Host {
			return c, nil
		}
		log.Printf("vsock host 以外からの接続を拒否: remote=%v", c.RemoteAddr())
		c.Close()
	}
}

// relay は l への接続を dial 先へそのまま中継する (同時 64 本まで)。
func relay(l net.Listener, dial func() (net.Conn, error)) {
	sem := make(chan struct{}, 64)
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		leader := GetSessionPID()
		if leader <= 0 {
			log.Printf("relay: セッションリーダー未設定のため窓口接続を遮断 (remote=%v)", c.RemoteAddr())
			c.Close()
			continue
		}
		callerPID, err := CallerPID(c.RemoteAddr())
		if err != nil {
			log.Printf("relay: 接続元プロセスの特定に失敗したため拒否 (remote=%v): %v", c.RemoteAddr(), err)
			c.Close()
			continue
		}
		if !IsAllowedCaller(procDir, callerPID, leader) {
			log.Printf("relay: 未許可プロセス (PID %d) からの窓口接続を遮断 (sessionLeader=%d)", callerPID, leader)
			c.Close()
			continue
		}
		select {
		case sem <- struct{}{}:
		default:
			c.Close()
			continue
		}
		go func() {
			defer func() { <-sem }()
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
		}()
	}
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

// relaySimple は l への接続を dial 先へそのまま中継する (同時 64 本まで、PID 検証なし)。
// rootless dockerd 等、エージェントツリー外のプロセスからの通信を中継するために使用する。
func relaySimple(l net.Listener, dial func() (net.Conn, error)) {
	sem := make(chan struct{}, 64)
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		select {
		case sem <- struct{}{}:
		default:
			c.Close()
			continue
		}
		go func() {
			defer func() { <-sem }()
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
		}()
	}
}

// serveSSHProxy は host の SSH ブリッジから来た vsock 接続をゲストの
// 127.0.0.1:22 (remote mode の sshd) へそのまま中継する。
func serveSSHProxy(l net.Listener) {
	const maxConns = 32
	sem := make(chan struct{}, maxConns)
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		select {
		case sem <- struct{}{}:
		default:
			c.Close()
			continue
		}
		go func(c net.Conn) {
			defer func() { <-sem }()
			defer c.Close()
			up, err := net.Dial("tcp", "127.0.0.1:22")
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
}

// maxGuestConns は VM 内の受け口で同時に受け付けるコマンド接続の上限。
const maxGuestConns = 64

func serve(l net.Listener) error {
	env := baseEnv()
	sem := make(chan struct{}, maxGuestConns)
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		select {
		case sem <- struct{}{}:
			go func() {
				defer func() { <-sem }()
				handle(c, env)
			}()
		default:
			log.Printf("vsock 同時接続上限 (%d) 超過のため拒否: remote=%v", maxGuestConns, c.RemoteAddr())
			c.Close()
		}
	}
}

// baseEnv はログインに近い環境変数を作る (systemd から起動されるので最小限しか無い)。
func baseEnv() []string {
	vars := map[string]string{
		"PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"LANG": "C.UTF-8",
	}
	if u, err := user.Current(); err == nil {
		vars["HOME"] = u.HomeDir
		vars["USER"] = u.Username
		vars["LOGNAME"] = u.Username
		vars["XDG_RUNTIME_DIR"] = "/run/user/" + u.Uid
	}
	vars["SHELL"] = "/bin/bash"
	// システムのロケール (Arch は /etc/locale.conf、Debian は /etc/default/locale)
	for _, path := range []string{"/etc/default/locale", "/etc/locale.conf"} {
		readEnvFile(path, vars, func(k string) bool { return k == "LANG" || strings.HasPrefix(k, "LC_") })
	}
	// /etc/environment (DOCKER_HOST など)
	readEnvFile("/etc/environment", vars, func(string) bool { return true })
	env := make([]string, 0, len(vars))
	for k, v := range vars {
		env = append(env, k+"="+v)
	}
	return env
}

// readEnvFile は KEY=VALUE の行が並ぶファイルから、want に当たる変数を vars に入れる。
func readEnvFile(path string, vars map[string]string, want func(string) bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") || !want(k) {
			continue
		}
		vars[k] = strings.Trim(v, `"'`)
	}
}

func handle(c net.Conn, env []string) {
	defer c.Close()
	br := bufio.NewReader(c)
	fw := &frameWriter{w: c}
	line, err := readLine(br, maxFrame)
	if err != nil {
		return
	}
	var h Header
	if err := json.Unmarshal(line, &h); err != nil || len(h.Argv) == 0 {
		_ = fw.write(fError, []byte("不正なヘッダ"))
		return
	}
	argv := h.Argv
	if SandboxPolicy.On() {
		self, err := os.Executable()
		if err != nil {
			_ = fw.write(fError, []byte("sandbox: 自分のパスを取れない: "+err.Error()))
			return
		}
		argv = sandbox.Wrap(self, argv)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = h.Dir
	cmd.Env = env
	if h.Dir == "" {
		cmd.Dir, _ = os.UserHomeDir()
	}
	if h.TTY {
		term := h.Term
		if term == "" {
			term = "xterm-256color"
		}
		cmd.Env = append(cmd.Env, "TERM="+term)
		runTTY(cmd, h, br, fw)
	} else {
		runPipe(cmd, br, fw)
	}
}

// readLine は改行までを読む。max バイトを超えたらエラー (改行の無い送りつけで膨らませない)。
func readLine(br *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(line)+len(chunk) > max {
			return nil, errors.New("ヘッダが長すぎる")
		}
		line = append(line, chunk...)
		if err != bufio.ErrBufferFull {
			return line, err
		}
	}
}

func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	if err != nil {
		return 255
	}
	return 0
}

func sendExit(fw *frameWriter, code int) {
	var p [4]byte
	binary.BigEndian.PutUint32(p[:], uint32(int32(code)))
	_ = fw.write(fExit, p[:])
}

func runPipe(cmd *exec.Cmd, br *bufio.Reader, fw *frameWriter) {
	// 接続が切れたらプロセスグループごと止める
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = fw.write(fError, []byte(err.Error()))
		return
	}
	cmd.Stdout = frameStream{fw, fStdout}
	cmd.Stderr = frameStream{fw, fStderr}
	if err := cmd.Start(); err != nil {
		_ = fw.write(fError, []byte(err.Error()))
		return
	}
	go func() {
		for {
			t, p, err := readFrame(br)
			if err != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				return
			}
			switch t {
			case fStdin:
				_, _ = stdin.Write(p)
			case fStdinEOF:
				_ = stdin.Close()
			}
		}
	}()
	sendExit(fw, exitCode(cmd.Wait()))
}

func runTTY(cmd *exec.Cmd, h Header, br *bufio.Reader, fw *frameWriter) {
	size := &pty.Winsize{Rows: h.Rows, Cols: h.Cols}
	if size.Rows == 0 || size.Cols == 0 {
		size = &pty.Winsize{Rows: 24, Cols: 80}
	}
	f, err := pty.StartWithSize(cmd, size)
	if err != nil {
		_ = fw.write(fError, []byte(err.Error()))
		return
	}
	defer f.Close()
	SetSessionPID(cmd.Process.Pid)
	defer SetSessionPID(0)
	go func() {
		for {
			t, p, err := readFrame(br)
			if err != nil {
				// pty の session leader に HUP を送る (端末を閉じたのと同じ)
				_ = cmd.Process.Signal(syscall.SIGHUP)
				return
			}
			switch t {
			case fStdin:
				_, _ = f.Write(p)
			case fResize:
				if len(p) == 4 {
					_ = pty.Setsize(f, &pty.Winsize{
						Rows: binary.BigEndian.Uint16(p[0:2]),
						Cols: binary.BigEndian.Uint16(p[2:4]),
					})
				}
			}
		}
	}()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(frameStream{fw, fStdout}, f)
		close(done)
	}()
	err = cmd.Wait()
	<-done
	sendExit(fw, exitCode(err))
}
