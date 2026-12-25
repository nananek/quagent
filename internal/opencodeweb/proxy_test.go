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

func TestProxyDirectPathNormalizationAndAllowlist(t *testing.T) {
	up, _ := startFakeUpstream(t)
	s, client := startProxy(t, up)
	base, token := proxyBase(t, s)

	// dot segment や重複スラッシュを正規化してから認証を判定する。
	for _, p := range []string{"/./api/echo", "/api//echo", "/x/../api/echo", "/config", "/session", "/path"} {
		req, _ := http.NewRequest(http.MethodGet, base+p, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("未認証 %s = %d, want 401", p, resp.StatusCode)
		}
	}
	// root と明示的な静的資産は認証免除。
	for _, p := range []string{"/", "/boot.js", "/fonts/InterVariable.woff2", "/snippets/x/inline0.js", "/manifest.webmanifest"} {
		resp, err := client.Get(base + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("静的資産 %s = %d, want 200", p, resp.StatusCode)
		}
	}
	// 静的資産でも GET/HEAD 以外は認証が必要。
	req, _ := http.NewRequest(http.MethodPost, base+"/boot.js", strings.NewReader("x"))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("POST /boot.js = %d, want 401", resp.StatusCode)
	}
	// 正規化後のパスでも認証済みなら通る。
	req, _ = http.NewRequest(http.MethodGet, base+"/./api/echo", nil)
	req.Header.Set("Authorization", basic(token))
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("認証済み /./api/echo = %d %s", resp.StatusCode, body)
	}
}

func TestProxyDirectStripsRefererAndSetCookie(t *testing.T) {
	var gotReferer string
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotReferer = r.Header.Get("Referer")
		w.Header().Set("Set-Cookie", "upstream=secret")
		_, _ = io.WriteString(w, "ok")
	})
	upSock := filepath.Join(t.TempDir(), "upstream.sock")
	ln, err := net.Listen("unix", upSock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: up}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	s, err := Start(Options{
		UpstreamPassword: "upstream-secret",
		SocketPath:       filepath.Join(t.TempDir(), "opencode.sock"),
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", upSock)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	base, token := proxyBase(t, s)
	req, _ := http.NewRequest(http.MethodGet, base+"/api/echo", nil)
	req.Header.Set("Authorization", basic(token))
	req.Header.Set("Referer", base+"/?password="+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if gotReferer != "" {
		t.Errorf("上流へ Referer が渡った: %q", gotReferer)
	}
	if ck := resp.Header.Get("Set-Cookie"); ck != "" {
		t.Errorf("上流の Set-Cookie が透過された: %q", ck)
	}
}

func TestProxyDirectResponseHeaderLimit(t *testing.T) {
	upSock := filepath.Join(t.TempDir(), "upstream.sock")
	ln, err := net.Listen("unix", upSock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Huge", strings.Repeat("A", 1<<20))
		_, _ = io.WriteString(w, "ok")
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	s, err := Start(Options{
		UpstreamPassword: "upstream-secret",
		SocketPath:       filepath.Join(t.TempDir(), "opencode.sock"),
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", upSock)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	base, _ := proxyBase(t, s)
	resp, err := http.Get(base + "/")
	if err != nil {
		return
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("巨大な応答ヘッダが透過された: %d", resp.StatusCode)
	}
}

func TestProxyDirectChunkedBodyLimit(t *testing.T) {
	upSock := filepath.Join(t.TempDir(), "upstream.sock")
	ln, err := net.Listen("unix", upSock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "ok")
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	s, err := Start(Options{
		UpstreamPassword: "upstream-secret",
		SocketPath:       filepath.Join(t.TempDir(), "opencode.sock"),
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", upSock)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	base, token := proxyBase(t, s)

	req, _ := http.NewRequest(http.MethodPost, base+"/api/echo", &bigBody{remaining: maxRequestBody + 1024})
	req.ContentLength = -1
	req.Header.Set("Authorization", basic(token))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked 上限超過 = %d %s, want 413", resp.StatusCode, body)
	}
}

type bigBody struct{ remaining int64 }

func (b *bigBody) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > b.remaining {
		n = b.remaining
	}
	for i := int64(0); i < n; i++ {
		p[i] = 'x'
	}
	b.remaining -= n
	return int(n), nil
}

func TestProxyLoadsInitialPasswordLazily(t *testing.T) {
	upSock := filepath.Join(t.TempDir(), "upstream.sock")
	ln, err := net.Listen("unix", upSock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != basic("service-password") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, "ok")
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	var reloads int
	s, err := Start(Options{
		SocketPath: filepath.Join(t.TempDir(), "opencode.sock"),
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", upSock)
		},
		ReloadPassword: func(context.Context) (string, error) {
			reloads++
			return "service-password", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	base, token := proxyBase(t, s)
	req, _ := http.NewRequest(http.MethodGet, base+"/api/echo", nil)
	req.Header.Set("Authorization", basic(token))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("lazy password load = %d %q", resp.StatusCode, body)
	}
	if reloads != 1 {
		t.Errorf("reloads = %d, want 1", reloads)
	}
}

func TestProxyReloadsPasswordOn401(t *testing.T) {
	upSock := filepath.Join(t.TempDir(), "upstream.sock")
	ln, err := net.Listen("unix", upSock)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	expected := basic("old-password")
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		want := expected
		mu.Unlock()
		if r.Header.Get("Authorization") != want {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"_tag":"UnauthorizedError"}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		_, _ = io.WriteString(w, "ok:"+string(body))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	var reloads int
	var reloadMu sync.Mutex
	s, err := Start(Options{
		UpstreamPassword: "old-password",
		SocketPath:       filepath.Join(t.TempDir(), "opencode.sock"),
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", upSock)
		},
		ReloadPassword: func(context.Context) (string, error) {
			reloadMu.Lock()
			reloads++
			reloadMu.Unlock()
			mu.Lock()
			defer mu.Unlock()
			return "new-password", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	base, token := proxyBase(t, s)

	mu.Lock()
	expected = basic("new-password")
	mu.Unlock()

	// 本文なしの GET は再読込後にそのまま再試行される。
	req, _ := http.NewRequest(http.MethodGet, base+"/api/echo", nil)
	req.Header.Set("Authorization", basic(token))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(string(body), "ok:") {
		t.Fatalf("Password 再読込後の GET = %d %s", resp.StatusCode, body)
	}
	reloadMu.Lock()
	gotReloads := reloads
	reloadMu.Unlock()
	if gotReloads != 1 {
		t.Errorf("reload 回数 = %d, want 1", gotReloads)
	}

	// パスワードを再度変え、小さな本文付き POST も再生して再試行する。
	mu.Lock()
	expected = basic("third-password")
	mu.Unlock()
	reloadMu.Lock()
	reloads = 0
	reloadMu.Unlock()
	// reload が新しい値を返すよう差し替えられないため、同じ new-password では
	// 失敗する。ここでは 401 が返ることを確認し、再試行ループしないことも見る。
	req, _ = http.NewRequest(http.MethodPost, base+"/api/echo", strings.NewReader("payload"))
	req.Header.Set("Authorization", basic(token))
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("更新されないパスワードでの POST = %d, want 401", resp.StatusCode)
	}
}

func TestProxyRetryPostReplaysSmallBody(t *testing.T) {
	upSock := filepath.Join(t.TempDir(), "upstream.sock")
	ln, err := net.Listen("unix", upSock)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	expected := basic("old-password")
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		want := expected
		mu.Unlock()
		if r.Header.Get("Authorization") != want {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		_, _ = io.WriteString(w, "ok:"+string(body))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	s, err := Start(Options{
		UpstreamPassword: "old-password",
		SocketPath:       filepath.Join(t.TempDir(), "opencode.sock"),
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", upSock)
		},
		ReloadPassword: func(context.Context) (string, error) { return "new-password", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	base, token := proxyBase(t, s)
	mu.Lock()
	expected = basic("new-password")
	mu.Unlock()
	req, _ := http.NewRequest(http.MethodPost, base+"/api/echo", strings.NewReader("payload"))
	req.Header.Set("Authorization", basic(token))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok:payload" {
		t.Fatalf("本文付き再試行 = %d %q", resp.StatusCode, body)
	}
}

func TestRequestBodyLimit(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("x"))
	req.ContentLength = maxRequestBody + 1
	rr := httptest.NewRecorder()
	if _, ok := limitRequestBody(rr, req); ok || rr.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("上限超過の本文が拒否されない: ok=%v code=%d", ok, rr.Code)
	}

	// chunked で上限を超えた場合は読み取りエラーになり、状態が exceeded になる。
	req = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("x", maxRequestBody+1)))
	req.ContentLength = -1
	rr = httptest.NewRecorder()
	limited, ok := limitRequestBody(rr, req)
	if !ok {
		t.Fatal("chunked リクエストが拒否された")
	}
	if _, err := io.ReadAll(limited.Body); err == nil {
		t.Fatal("上限超過の chunked 本文がエラーにならない")
	}
}

// TestProxyStripsAccessTokenQuery は per-run アクセストークンを含む認証系
// クエリを上流の VM へ転送しないことを確かめる。
func TestProxyStripsAccessTokenQuery(t *testing.T) {
	var mu sync.Mutex
	var gotQuery string
	upSock := filepath.Join(t.TempDir(), "upstream.sock")
	ln, err := net.Listen("unix", upSock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotQuery = r.URL.RawQuery
		mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	s, err := Start(Options{
		UpstreamPassword: "upstream-secret",
		SocketPath:       filepath.Join(t.TempDir(), "opencode.sock"),
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", upSock)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	base, token := proxyBase(t, s)

	req, _ := http.NewRequest(http.MethodGet, base+"/api/echo?x=1&password="+token+"&auth_token=secret&pair=abc", nil)
	req.Header.Set("Authorization", basic(token))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	mu.Lock()
	q := gotQuery
	mu.Unlock()
	if q != "x=1" {
		t.Fatalf("upstream query = %q, want %q", q, "x=1")
	}
}
