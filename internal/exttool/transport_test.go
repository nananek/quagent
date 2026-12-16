package exttool

import (
	"io"
	"net"
	"net/http"
	"path/filepath"
	"testing"
)

func TestValidUnixSocketPath(t *testing.T) {
	for _, socket := range []string{"/run/user/1000/mcp.sock", "@quagent-mcp"} {
		if !ValidUnixSocketPath(socket) {
			t.Errorf("ValidUnixSocketPath(%q) = false", socket)
		}
	}
	for _, socket := range []string{"", "@", "relative.sock", "./mcp.sock", "/run/bad\x00.sock"} {
		if ValidUnixSocketPath(socket) {
			t.Errorf("ValidUnixSocketPath(%q) = true", socket)
		}
	}
}

func TestHTTPPath(t *testing.T) {
	for in, want := range map[string]string{
		"":       "",
		"/":      "/",
		"mcp":    "/mcp",
		"/api/":  "/api/",
		" /mcp ": "/mcp",
	} {
		got, err := HTTPPath(in)
		if err != nil || got != want {
			t.Errorf("HTTPPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"/mcp?x=1", "/mcp#frag", "/mcp path", "//example.com/mcp", "https://example.com/mcp", `\\server\mcp`} {
		if _, err := HTTPPath(in); err == nil {
			t.Errorf("HTTPPath(%q) がエラーにならなかった", in)
		}
	}
}

func TestUnixHTTPTransport(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "http.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "localhost" || r.URL.Path != "/mcp" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		io.WriteString(w, "ok")
	})}
	go srv.Serve(ln)
	defer srv.Close()

	client := &http.Client{Transport: UnixHTTPTransport(socket)}
	resp, err := client.Get("http://localhost/mcp")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || string(b) != "ok" {
		t.Fatalf("status=%d body=%q", resp.StatusCode, b)
	}
}
