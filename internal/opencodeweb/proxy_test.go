package opencodeweb

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type upstreamState struct {
	mu       sync.Mutex
	lastAuth string
	lastCook string
	hits     int
	release  chan struct{}
}

func startFakeUpstream(t *testing.T) (string, *upstreamState) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "upstream.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	st := &upstreamState{release: make(chan struct{})}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		st.lastAuth = r.Header.Get("Authorization")
		st.lastCook = r.Header.Get("Cookie")
		st.hits++
		st.mu.Unlock()
		switch r.URL.Path {
		case "/api/event":
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, "data: first\n\n")
			if fl != nil {
				fl.Flush()
			}
			select {
			case <-st.release:
			case <-r.Context().Done():
			}
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"path": r.URL.Path,
				"auth": r.Header.Get("Authorization"),
			})
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		close(st.release)
		_ = srv.Close()
	})
	return sock, st
}

func startProxy(t *testing.T, upstreamSock string) (*Server, *http.Client) {
	t.Helper()
	opt := Options{
		UpstreamPassword: "upstream-secret",
		SocketPath:       filepath.Join(t.TempDir(), "opencode.sock"),
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", upstreamSock)
		},
	}
	s, err := Start(opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, &http.Client{Timeout: 5 * time.Second}
}

func proxyBase(t *testing.T, s *Server) (base, token string) {
	t.Helper()
	u, err := url.Parse(s.URL())
	if err != nil {
		t.Fatal(err)
	}
	token = u.Query().Get("password")
	if token == "" {
		t.Fatalf("URL にアクセストークンが無い: %q", s.URL())
	}
	u.RawQuery = ""
	u.Path = ""
	return u.String(), token
}

func basic(token string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("opencode:"+token))
}

func TestProxyDirectAuthAndHeaderScrubbing(t *testing.T) {
	up, st := startFakeUpstream(t)
	s, client := startProxy(t, up)
	base, token := proxyBase(t, s)

	// root はブートストラップ用に素通し。
	resp, err := client.Get(base + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("root = %d", resp.StatusCode)
	}
	// openapi.json も API 同様にトークン必須。
	resp, err = client.Get(base + "/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("未認証 openapi.json = %d, want 401", resp.StatusCode)
	}

	// API はアクセストークン必須。上流へは届かない。
	resp, err = client.Get(base + "/api/echo")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), "UnauthorizedError") {
		t.Fatalf("未認証 API = %d %s", resp.StatusCode, body)
	}
	if resp.Header.Get("WWW-Authenticate") == "" {
		t.Error("WWW-Authenticate が無い")
	}

	// 上流パスワードそのものはブラウザ用トークンとして受け付けない。
	req, _ := http.NewRequest(http.MethodGet, base+"/api/echo", nil)
	req.Header.Set("Authorization", basic("upstream-secret"))
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("上流パスワードでのアクセス = %d, want 401", resp.StatusCode)
	}

	// 正しいアクセストークン: 上流には upstream パスワードだけを渡し、Cookie を漏らさない。
	req, _ = http.NewRequest(http.MethodPost, base+"/api/echo?x=1", strings.NewReader(`{}`))
	req.Header.Set("Authorization", basic(token))
	req.Header.Set("Cookie", "quagent_hub=very-secret")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("認証済み API = %d %s", resp.StatusCode, body)
	}
	var got map[string]string
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	wantAuth := basic("upstream-secret")
	if got["auth"] != wantAuth || got["path"] != "/api/echo" {
		t.Errorf("上流へのリクエスト = %v, want auth=%q path=/api/echo", got, wantAuth)
	}
	st.mu.Lock()
	lastAuth, lastCook := st.lastAuth, st.lastCook
	st.mu.Unlock()
	if lastAuth != wantAuth || lastCook != "" {
		t.Errorf("上流が受けた auth=%q cookie=%q", lastAuth, lastCook)
	}
}

func TestProxyDirectHostAndOriginChecks(t *testing.T) {
	up, _ := startFakeUpstream(t)
	s, client := startProxy(t, up)
	base, token := proxyBase(t, s)

	req, _ := http.NewRequest(http.MethodGet, base+"/", nil)
	req.Host = "evil.example"
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("不正 Host = %d, want 403", resp.StatusCode)
	}

	req, _ = http.NewRequest(http.MethodGet, base+"/api/echo", nil)
	req.Header.Set("Authorization", basic(token))
	req.Header.Set("Origin", "http://evil.example")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("不正 Origin = %d, want 403", resp.StatusCode)
	}

	req, _ = http.NewRequest(http.MethodGet, base+"/api/echo", nil)
	req.Header.Set("Authorization", basic(token))
	req.Header.Set("Origin", base)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("正しい Origin = %d, want 200", resp.StatusCode)
	}
}

func TestProxyUnixSocketTrustsHub(t *testing.T) {
	up, st := startFakeUpstream(t)
	s, _ := startProxy(t, up)

	info, err := os.Stat(s.Sock())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("socket の権限 = %04o, want 0600", info.Mode().Perm())
	}

	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", s.Sock())
		},
	}}
	req, _ := http.NewRequest(http.MethodGet, "http://opencode/api/echo", nil)
	req.Header.Set("Cookie", "quagent_hub=secret")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unix proxy = %d %s", resp.StatusCode, body)
	}
	var got map[string]string
	_ = json.Unmarshal(body, &got)
	if got["auth"] != basic("upstream-secret") {
		t.Errorf("unix proxy の上流 auth = %q", got["auth"])
	}
	st.mu.Lock()
	cook := st.lastCook
	st.mu.Unlock()
	if cook != "" {
		t.Errorf("unix proxy が Cookie を上流へ漏らした: %q", cook)
	}

	s.Close()
	if _, err := os.Stat(s.Sock()); !os.IsNotExist(err) {
		t.Errorf("Close 後も socket が残っている: %v", err)
	}
}

func TestProxySSEStreamsImmediately(t *testing.T) {
	up, st := startFakeUpstream(t)
	_ = st
	s, client := startProxy(t, up)
	base, token := proxyBase(t, s)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/event", nil)
	req.Header.Set("Authorization", basic(token))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE = %d", resp.StatusCode)
	}
	lineCh := make(chan string, 1)
	go func() {
		br := bufio.NewReader(resp.Body)
		line, _ := br.ReadString('\n')
		lineCh <- line
	}()
	select {
	case line := <-lineCh:
		if !strings.Contains(line, "data: first") {
			t.Fatalf("SSE の先頭 = %q", line)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SSE がフラッシュされず最初のイベントが届かない")
	}
}

func TestAllowBodyLimit(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("x"))
	req.ContentLength = maxRequestBody + 1
	rr := httptest.NewRecorder()
	if allowBody(rr, req) || rr.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("上限超過の本文が拒否されない: code=%d", rr.Code)
	}
}
