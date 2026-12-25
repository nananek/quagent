package guest

import (
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestServeOpenCodeForwardUsesServiceJSON(t *testing.T) {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	go func() {
		for {
			c, err := upstream.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()

	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	dir := filepath.Join(state, "opencode")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{
		"url": "http://" + upstream.Addr().String(), "password": "pw",
	})
	if err := os.WriteFile(filepath.Join(dir, "service.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go serveOpenCodeForward(ln)

	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(c, "opencode-ping"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len("opencode-ping"))
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatal(err)
	}
	if got := string(buf); !strings.EqualFold(got, "opencode-ping") {
		t.Fatalf("転送内容 = %q", got)
	}

	// service.json が非 loopback を指す場合は接続を拒否する。
	data, _ = json.Marshal(map[string]any{"url": "http://198.51.100.1:9999", "password": "pw"})
	if err := os.WriteFile(filepath.Join(dir, "service.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := openCodeServiceAddr(); err == nil || got != "" {
		t.Fatalf("非 loopback の service.json を許可した: %q, %v", got, err)
	}
}

func TestOpenCodeServiceAddrMissing(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if _, err := openCodeServiceAddr(); err == nil {
		t.Fatal("service.json が無いのに成功した")
	}
}
