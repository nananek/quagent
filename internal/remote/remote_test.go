package remote

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestHostname(t *testing.T) {
	if got := Hostname("quagent", "20261216-123456-abc"); got != "quagent-20261216-123456-abc" {
		t.Errorf("Hostname = %q", got)
	}
	if got := Hostname("My_Prefix!", "Var/Name"); got != "my-prefix-var-name" {
		t.Errorf("sanitized Hostname = %q", got)
	}
	long := Hostname("quagent", strings.Repeat("a", 100))
	if len(long) > 63 || strings.Contains(long, "_") {
		t.Errorf("long Hostname = %q (len %d)", long, len(long))
	}
	if got := Hostname("---", "///"); got != "quagent" {
		t.Errorf("fallback prefix Hostname = %q", got)
	}
}

func TestInfoRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "remote.json")
	want := Info{Hostname: "quagent-x", DNSName: "x.tail.ts.net", IPs: []string{"100.64.0.1"}, SSHUser: "agent", SSHCommand: "ssh agent@x.tail.ts.net", SSHPort: 22, CID: 9}
	if err := WriteInfo(path, want); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o", info.Mode().Perm())
	}
	got, err := ReadInfo(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Hostname != want.Hostname || got.DNSName != want.DNSName || len(got.IPs) != 1 || got.IPs[0] != want.IPs[0] || got.SSHCommand != want.SSHCommand || got.CID != want.CID {
		t.Errorf("ReadInfo = %+v", got)
	}
}

func TestStartAndCloseWithFakeTailscale(t *testing.T) {
	dir := t.TempDir()
	tsLog := filepath.Join(dir, "ts.log")
	t.Setenv("FAKE_TS_LOG", tsLog)

	tsBin := filepath.Join(dir, "tailscale")
	script := `#!/bin/sh
echo "$@" >> "$FAKE_TS_LOG"
echo "key=${TS_AUTHKEY:-}" >> "$FAKE_TS_LOG"
for a in "$@"; do
  if [ "$a" = "status" ]; then
    echo '{"BackendState":"Running","Self":{"HostName":"quagent-test","DNSName":"test-node.tailnet.ts.net.","TailscaleIPs":["100.64.0.10","fd7a:115c:a1e0::1"],"Online":true}}'
    exit 0
  fi
done
exit 0
`
	if err := os.WriteFile(tsBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	tsdBin := filepath.Join(dir, "tailscaled")
	if err := os.WriteFile(tsdBin, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	var logs []string
	access, err := Start(context.Background(), Config{
		WorkDir: work, Hostname: "quagent-test", AuthKey: "tskey-auth-secret",
		SSHPort: 2222, CID: 42,
		DialGuest:    func() (net.Conn, error) { return nil, errors.New("unused") },
		TailscaleBin: tsBin, TailscaledBin: tsdBin,
		PollInterval: 5 * time.Millisecond, ReadyTimeout: 2 * time.Second,
		Logf: func(f string, a ...any) { logs = append(logs, f) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if access.Info.DNSName != "test-node.tailnet.ts.net" || access.Info.SSHCommand != "ssh -p 2222 agent@test-node.tailnet.ts.net" || access.Info.CID != 42 {
		t.Fatalf("Info = %+v", access.Info)
	}
	if len(access.Info.IPs) != 2 || access.Info.IPs[0] != "100.64.0.10" {
		t.Fatalf("IPs = %v", access.Info.IPs)
	}
	info, err := ReadInfo(InfoPath(work))
	if err != nil || info.Hostname != "quagent-test" || info.SSHPort != 2222 {
		t.Fatalf("remote.json = %+v, %v", info, err)
	}
	raw, err := os.ReadFile(tsLog)
	if err != nil {
		t.Fatal(err)
	}
	log := string(raw)
	for _, want := range []string{
		"up --hostname=quagent-test --auth-key=file:",
		"serve --bg --tcp=2222 tcp://127.0.0.1:",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("tailscale log に %q が無い:\n%s", want, log)
		}
	}
	if strings.Contains(log, "tskey-auth-secret") {
		t.Errorf("auth key が tailscale の引数に露出している:\n%s", log)
	}
	if err := access.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(tsLog)
	if !strings.Contains(string(raw), "logout") {
		t.Errorf("Close が logout を呼んでいない:\n%s", raw)
	}
}

func TestSSHBridgeEcho(t *testing.T) {
	// ゲスト側の代わりになる echo サーバー
	guestL, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer guestL.Close()
	go func() {
		for {
			c, err := guestL.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()

	ln, port, err := startSSHBridge(func() (net.Conn, error) {
		return net.Dial("tcp", guestL.Addr().String())
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if port <= 0 {
		t.Fatalf("port = %d", port)
	}
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Write([]byte("hello-ssh")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 9)
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "hello-ssh" {
		t.Fatalf("echo = %q", buf)
	}
}

func writePdeathsigScripts(t *testing.T, dir string) {
	t.Helper()
	ts := "#!/bin/sh\n" +
		"echo \"$@\" >> \"$QUAGENT_TEST_TS_LOG\"\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$a\" = \"status\" ]; then\n" +
		"    echo '" + `{"BackendState":"Running","Self":{"HostName":"quagent-test","DNSName":"test.tailnet.ts.net.","TailscaleIPs":["100.64.0.1"]}}` + "'\n" +
		"    exit 0\n" +
		"  fi\n" +
		"done\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "tailscale"), []byte(ts), 0o755); err != nil {
		t.Fatal(err)
	}
	tsd := "#!/bin/sh\necho $$ > \"$QUAGENT_TEST_TS_PID\"\nexec sleep 60\n"
	if err := os.WriteFile(filepath.Join(dir, "tailscaled"), []byte(tsd), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestTailscaledDiesWithParentHelper(t *testing.T) {
	if os.Getenv("QUAGENT_TEST_PDEATHSIG_HELPER") != "1" {
		t.Skip("helper only")
	}
	dir := os.Getenv("QUAGENT_TEST_PDEATHSIG_DIR")
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		os.Exit(2)
	}
	_, err := Start(context.Background(), Config{
		WorkDir: work, Hostname: "quagent-test", AuthKey: "tskey-auth-test", SSHPort: 22, CID: 3,
		DialGuest:    func() (net.Conn, error) { return nil, errors.New("unused") },
		TailscaleBin: filepath.Join(dir, "tailscale"), TailscaledBin: filepath.Join(dir, "tailscaled"),
		PollInterval: 5 * time.Millisecond, ReadyTimeout: 2 * time.Second,
	})
	if err != nil {
		_ = os.WriteFile(filepath.Join(dir, "ready"), []byte("error: "+err.Error()), 0o600)
		os.Exit(2)
	}
	_ = os.WriteFile(filepath.Join(dir, "ready"), []byte("ok"), 0o600)
	select {}
}

func TestTailscaledDiesWithParent(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	writePdeathsigScripts(t, dir)
	pidFile := filepath.Join(dir, "tsd.pid")
	cmd := exec.Command(os.Args[0], "-test.run=^TestTailscaledDiesWithParentHelper$", "-test.timeout=30s")
	cmd.Env = append(os.Environ(),
		"QUAGENT_TEST_PDEATHSIG_HELPER=1",
		"QUAGENT_TEST_PDEATHSIG_DIR="+dir,
		"QUAGENT_TEST_TS_PID="+pidFile,
		"QUAGENT_TEST_TS_LOG="+filepath.Join(dir, "ts.log"),
	)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	ready := filepath.Join(dir, "ready")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		select {
		case err := <-waitCh:
			t.Fatalf("helper が終了した: %v: %s", err, out.String())
		default:
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatalf("helper の ready 待ちがタイムアウト: %s", out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if raw, err := os.ReadFile(ready); err != nil || string(raw) != "ok" {
		_ = cmd.Process.Kill()
		t.Fatalf("helper 起動失敗: %q %v: %s", raw, err, out.String())
	}
	pidRaw, err := os.ReadFile(pidFile)
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatal(err)
	}
	tpid, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatal(err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-waitCh
	time.Sleep(500 * time.Millisecond)
	alive := syscall.Kill(tpid, 0) == nil
	if alive {
		if b, err := os.ReadFile("/proc/" + strconv.Itoa(tpid) + "/stat"); err == nil {
			if i := strings.LastIndex(string(b), ") "); i >= 0 && len(string(b)) > i+2 && string(b)[i+2] == 'Z' {
				alive = false
			}
		}
	}
	if alive {
		_ = syscall.Kill(tpid, syscall.SIGKILL)
		t.Fatalf("親の終了後も tailscaled (pid %d) が生存している", tpid)
	}
}

func TestResolveBin(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "custom-tailscaled")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveBin("tailscaled", "remote.tailscaled_bin", exe)
	if err != nil {
		t.Fatalf("指定した実行ファイルが使えない: %v", err)
	}
	if got != exe {
		t.Errorf("ResolveBin = %q, want %q", got, exe)
	}

	missing := filepath.Join(dir, "missing")
	if _, err := ResolveBin("tailscaled", "remote.tailscaled_bin", missing); err == nil || !strings.Contains(err.Error(), "remote.tailscaled_bin") {
		t.Errorf("存在しない指定のエラー = %v (remote.tailscaled_bin を含むこと)", err)
	}

	notExec := filepath.Join(dir, "not-exec")
	if err := os.WriteFile(notExec, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveBin("tailscale", "remote.tailscale_bin", notExec); err == nil || !strings.Contains(err.Error(), "remote.tailscale_bin") {
		t.Errorf("実行できない指定のエラー = %v (remote.tailscale_bin を含むこと)", err)
	}

	t.Setenv("PATH", dir)
	if _, err := ResolveBin("tailscale", "remote.tailscale_bin", ""); err == nil || !strings.Contains(err.Error(), "remote.tailscale_bin") {
		t.Errorf("PATH に無いときのエラー = %v (remote.tailscale_bin を含むこと)", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tailscale"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err = ResolveBin("tailscale", "remote.tailscale_bin", "")
	if err != nil {
		t.Fatalf("PATH から探せない: %v", err)
	}
	if got != filepath.Join(dir, "tailscale") {
		t.Errorf("PATH の ResolveBin = %q", got)
	}
}

func TestStartRejectsInvalidTailscaleBin(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := Start(context.Background(), Config{
		WorkDir: work, Hostname: "quagent-test", AuthKey: "tskey-auth-test",
		DialGuest:     func() (net.Conn, error) { return nil, errors.New("unused") },
		TailscaleBin:  filepath.Join(dir, "missing-tailscale"),
		TailscaledBin: filepath.Join(dir, "missing-tailscaled"),
	})
	if err == nil || !strings.Contains(err.Error(), "remote.tailscale_bin") {
		t.Fatalf("エラー = %v (remote.tailscale_bin を含むこと)", err)
	}
}
