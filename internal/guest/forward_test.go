package guest

import (
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestServeLoopbackForward(t *testing.T) {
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

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go serveLoopbackForward(ln, upstream.Addr().String())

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
}
