package remote

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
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
		"up --hostname=quagent-test --ephemeral --auth-key=tskey-auth-secret",
		"key=tskey-auth-secret",
		"serve --bg --tcp=2222 tcp://127.0.0.1:",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("tailscale log に %q が無い:\n%s", want, log)
		}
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
