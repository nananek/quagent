package netns

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/contentguard"
)

// TestDLPRejectsUpgradeRequest は Content Guard 有効時に Upgrade 要求を
// 403 で拒否し、101 後の raw トンネルで検査を迂回させないことを確かめる。
func TestDLPRejectsUpgradeRequest(t *testing.T) {
	clientConn, proxyClient := net.Pipe()
	proxyUp, upstreamConn := net.Pipe()
	defer clientConn.Close()
	defer proxyClient.Close()
	defer proxyUp.Close()
	defer upstreamConn.Close()

	p := newWebProxy(1, func(string) bool { return true }, func(string) {})
	p.dlp = contentguard.NewDLPScanner()
	p.dial = func(network, addr string, mark int) (net.Conn, error) { return proxyUp, nil }

	upstreamHit := make(chan struct{}, 1)
	go func() {
		br := bufio.NewReader(upstreamConn)
		if _, err := http.ReadRequest(br); err == nil {
			upstreamHit <- struct{}{}
		}
	}()
	go p.serveHTTP1(proxyClient, bufio.NewReader(proxyClient), "203.0.113.10:80", "allowed.example", false)

	_, _ = io.WriteString(clientConn, "GET /ws HTTP/1.1\r\nHost: allowed.example\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(clientConn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Upgrade response = %d, want 403", resp.StatusCode)
	}
	select {
	case <-upstreamHit:
		t.Fatal("Upgrade 要求が上流へ転送された")
	default:
	}
}
