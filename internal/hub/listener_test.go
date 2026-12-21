package hub

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// TestServeUsesInjectedListener は Config.Listen で差し替えたリスナーで
// hub が待ち受けることを確かめる。
func TestServeUsesInjectedListener(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(t.TempDir(), "hub.sock")
	called := false
	s := New(Config{
		Addr:    "unused:0",
		BaseURL: "http://" + ln.Addr().String(),
		Listen: func() (net.Listener, error) {
			called = true
			return ln, nil
		},
		Logger: func(string) {},
	})
	served := make(chan error, 1)
	go func() { served <- s.Serve(sock) }()
	t.Cleanup(s.Close)

	deadline := time.Now().Add(3 * time.Second)
	for s.Addr() != ln.Addr().String() {
		if time.Now().After(deadline) {
			t.Fatalf("待ち受けが始まらない (Addr=%q, want %q)", s.Addr(), ln.Addr().String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !called {
		t.Fatal("差し替えたリスナー生成が呼ばれていない")
	}

	resp, err := http.Get("http://" + ln.Addr().String() + "/")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("未認証の / は 401 のはず: %d", resp.StatusCode)
	}

	s.Close()
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close 後も Serve が終わらない")
	}
}

// TestSecureCookieWhenTSNet は tsnet 有効時 (Secure 指定) に HTTPS でない
// base_url でも Cookie の Secure が有効になることを確かめる。
func TestSecureCookieWhenTSNet(t *testing.T) {
	s := New(Config{
		Addr:    "127.0.0.1:0",
		BaseURL: "http://127.0.0.1:9999",
		Secure:  true,
		Logger:  func(string) {},
	})
	sess, err := newSession("r1", "repo", "/repo", "opencode", "quagent-r1", "/tmp/c.sock")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Get(ts.URL + "/s/" + sess.secret)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("交換は 302 のはず: %d", resp.StatusCode)
	}
	var cookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == cookieName {
			cookie = c
		}
	}
	if cookie == nil || !cookie.Secure {
		t.Fatalf("Secure な Cookie が発行されていない: %+v", cookie)
	}
}
