package hub

import (
	"encoding/json"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
)

// TestConsoleBridge は console.sock を模した相手と中継ができることを検証する。
func TestConsoleBridge(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "console.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	decisions := make(chan console.Msg, 4)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		dec, enc := json.NewDecoder(c), json.NewEncoder(c)
		var hello console.Msg
		if dec.Decode(&hello) != nil || hello.Type != "ui" {
			return
		}
		// 承認要求を 1 件送る。
		_ = enc.Encode(console.Msg{Type: "request", ID: 7, Domains: []string{"example.com"}, Reason: "test"})
		for {
			var d console.Msg
			if dec.Decode(&d) != nil {
				return
			}
			decisions <- d
		}
	}()

	msgs := make(chan console.Msg, 4)
	b := newConsoleBridge(sock, func(m console.Msg) { msgs <- m })
	defer b.Close()

	select {
	case m := <-msgs:
		if m.Type != "request" || m.ID != 7 || len(m.Domains) != 1 {
			t.Fatalf("受信: %+v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("承認要求が中継されない")
	}

	// ブラウザの判断が console.sock へ流れる。
	if err := b.Send(console.Msg{Type: "decide", ID: 7, Status: access.Approved, Kind: access.Once}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	select {
	case d := <-decisions:
		if d.Type != "decide" || d.ID != 7 || d.Status != access.Approved {
			t.Fatalf("判断: %+v", d)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("判断が届かない")
	}
}
