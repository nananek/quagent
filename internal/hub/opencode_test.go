package hub

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/paths"
)

func startFakeOpenCodeUpstream(t *testing.T, sock string) *http.Server {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var lastCookie, lastAuth, lastReferer string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastCookie = r.Header.Get("Cookie")
		lastAuth = r.Header.Get("Authorization")
		lastReferer = r.Header.Get("Referer")
		mu.Unlock()
		if r.URL.Path == "/api/event" {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, "data: hello\n\n")
			if fl != nil {
				fl.Flush()
			}
			<-r.Context().Done()
			return
		}
		if r.URL.Path == "/api/echo" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Set-Cookie", "upstream=secret")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"path": r.URL.Path, "query": r.URL.RawQuery,
				"cookie": lastCookie, "auth": lastAuth, "referer": lastReferer,
			})
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Content-Security-Policy", "custom-csp")
		_, _ = io.WriteString(w, "<html>"+r.URL.Path+"</html>")
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}

func TestOpenCodeProxyPathAuthAndHeaders(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r1"))
	startFakeOpenCodeUpstream(t, sock)

	s := newTestServer()
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.OpenCode = sock
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	other := mustTestSession(t, "r2", "beta", "/repo/b", "opencode")
	if err := s.reg.add(other); err != nil {
		t.Fatal(err)
	}
	opTok, err := s.newLoginToken()
	if err != nil {
		t.Fatal(err)
	}
	sessTok, _ := sess.Exchange(sess.secret)
	otherTok, _ := other.Exchange(other.secret)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	if code, _, _ := getWithCookie(t, http.MethodGet, ts.URL+"/opencode/r1/", ""); code != http.StatusUnauthorized {
		t.Errorf("未認証 = %d, want 401", code)
	}
	if code, _, _ := getWithCookie(t, http.MethodGet, ts.URL+"/opencode/r1/", otherTok); code != http.StatusUnauthorized {
		t.Errorf("別セッション Cookie = %d, want 401", code)
	}
	if code, _, _ := getWithCookie(t, http.MethodGet, ts.URL+"/opencode/r2/", opTok); code != http.StatusNotFound {
		t.Errorf("OpenCode の無いセッション = %d, want 404", code)
	}

	// 末尾スラッシュへ転送 (相対アセットの解決先を保つ)。
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/opencode/r1", nil)
	req.AddCookie(&http.Cookie{Name: cookieName, Value: opTok})
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTemporaryRedirect || resp.Header.Get("Location") != "/opencode/r1/" {
		t.Errorf("末尾スラッシュ転送 = %d Location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// ルートは上流の "/" へ。VM 制御の HTML は hub オリジンから隔離する CSP を強制する。
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/opencode/r1/", nil)
	req.AddCookie(&http.Cookie{Name: cookieName, Value: opTok})
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "<html>/</html>" {
		t.Errorf("root = %d %q", resp.StatusCode, body)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "sandbox") || strings.Contains(csp, "allow-same-origin") || csp == "custom-csp" {
		t.Errorf("CSP が VM 制御のままか sandbox 隔離されていない: %q", csp)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("X-Frame-Options") != "DENY" {
		t.Errorf("防御ヘッダが無い: nosniff=%q xfo=%q", resp.Header.Get("X-Content-Type-Options"), resp.Header.Get("X-Frame-Options"))
	}

	// パス接頭辞を外して転送し、hub の Cookie / Referer を漏らさない。
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/opencode/r1/api/echo?a=1", nil)
	req.AddCookie(&http.Cookie{Name: cookieName, Value: sessTok})
	req.Header.Set("Referer", "http://hub.example/secret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("api/echo = %d %s", resp.StatusCode, body)
	}
	var got map[string]string
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got["path"] != "/api/echo" || got["query"] != "a=1" || got["cookie"] != "" || got["auth"] != "" || got["referer"] != "" {
		t.Errorf("上流への転送内容 = %v", got)
	}
	if ck := resp.Header.Get("Set-Cookie"); ck != "" {
		t.Errorf("上流の Set-Cookie が透過された: %q", ck)
	}

	// クロスサイト Origin は拒否。
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/opencode/r1/api/echo", nil)
	req.AddCookie(&http.Cookie{Name: cookieName, Value: opTok})
	req.Header.Set("Origin", "http://evil.example")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("不正 Origin = %d, want 403", resp.StatusCode)
	}
}

func TestOpenCodeCapabilitySandboxAndCORS(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r1"))
	startFakeOpenCodeUpstream(t, sock)
	s := newTestServer()
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.OpenCode = sock
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	capPath := "/opencode/r1/" + sess.opencodeToken

	// sandbox 内 (Cookie なし・Opaque origin) からの API 呼び出しは capability パスで通る。
	req, _ := http.NewRequest(http.MethodGet, ts.URL+capPath+"/api/echo?a=1&password="+sess.opencodeToken, nil)
	req.Header.Set("Origin", "null")
	req.Header.Set("Authorization", "Basic "+basicAuthString("opencode:"+sess.opencodeToken))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("capability API = %d %s", resp.StatusCode, body)
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "*" || resp.Header.Get("Access-Control-Expose-Headers") != "*" {
		t.Errorf("CORS ヘッダが無い: %v", resp.Header)
	}
	if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("capability 応答にも sandbox CSP が必要: %q", resp.Header.Get("Content-Security-Policy"))
	}
	var got map[string]string
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got["path"] != "/api/echo" || got["query"] != "a=1" {
		t.Errorf("capability パス/クエリが上流へ正しく渡らない: %v", got)
	}
	if strings.Contains(got["query"], "password") {
		t.Errorf("capability の password クエリが上流へ漏れた: %v", got)
	}

	// preflight は Cookie なしで 204 と CORS 許可を返す。
	req, _ = http.NewRequest(http.MethodOptions, ts.URL+capPath+"/api/echo", nil)
	req.Header.Set("Origin", "null")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "authorization,content-type")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Access-Control-Allow-Origin") != "*" ||
		!strings.Contains(resp.Header.Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Errorf("preflight = %d %v", resp.StatusCode, resp.Header)
	}

	// 不正な capability は 401。
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/opencode/r1/not-the-token/api/echo", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("不正 capability = %d, want 401", resp.StatusCode)
	}
}

func basicAuthString(raw string) string {
	return base64.StdEncoding.EncodeToString([]byte(raw))
}

func TestOpenCodeProxySSE(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r1"))
	startFakeOpenCodeUpstream(t, sock)
	s := newTestServer()
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.OpenCode = sock
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	opTok, err := s.newLoginToken()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/opencode/r1/api/event", nil)
	req.AddCookie(&http.Cookie{Name: cookieName, Value: opTok})
	resp, err := http.DefaultClient.Do(req)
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
		if !strings.Contains(line, "data: hello") {
			t.Fatalf("SSE 先頭 = %q", line)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SSE が届かない")
	}
}

func TestOpenCodeSessionPageAndRegister(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r1"))
	if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
		t.Fatal(err)
	}
	if !validOpenCodePath(sock) {
		t.Fatalf("validOpenCodePath(%q) = false", sock)
	}
	if validOpenCodePath(filepath.Join(paths.RunsDir(), "r1", "other.sock")) {
		t.Error("別名の socket を許可した")
	}

	s := newTestServer()
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.OpenCode = sock
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	opTok, err := s.newLoginToken()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	code, body, _ := getWithCookie(t, http.MethodGet, ts.URL+"/sessions/r1", opTok)
	if code != http.StatusOK {
		t.Fatalf("session detail = %d %s", code, body)
	}
	ocHref := "/opencode/r1/" + sess.opencodeToken + "/"
	for _, want := range []string{
		`id="terminal-open" href="/session/r1"`,
		`id="opencode-open" href="` + ocHref + `"`,
		`id="opencode-link" href="` + ocHref + `"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("session detail に %q が無い: %s", want, body)
		}
	}
	for _, unwanted := range []string{`id="terminal"`, `/assets/xterm.js`} {
		if strings.Contains(body, unwanted) {
			t.Errorf("opencode web の詳細画面に %q が残っている: %s", unwanted, body)
		}
	}
	// /session/<id> は xterm の端末画面をそのまま返す (opencode でもリダイレクトしない)。
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/session/r1", nil)
	req.AddCookie(&http.Cookie{Name: cookieName, Value: opTok})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	termBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(termBody), `id="terminal"`) ||
		!strings.Contains(string(termBody), `/assets/xterm.js`) {
		t.Errorf("/session/r1 = %d %s", resp.StatusCode, termBody)
	}

	// 登録 API は socket パス検証を通ったものだけ受け取る。
	hubSock := filepath.Join(t.TempDir(), "hub.sock")
	s2 := newTestServer()
	ln, err := s2.listenRegister(hubSock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	reg, err := Register(hubSock, Request{
		ID: "r1", Name: "repo", Repo: "/repo", Agent: "opencode",
		Session: "quagent-r1", Console: filepath.Join(paths.RunsDir(), "r1", "console.sock"),
		OpenCode: sock, Version: ProtocolVersion,
	}, 2*time.Second)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	defer reg.Close()
	if got, _ := s2.reg.get("r1"); got == nil || got.OpenCode != sock {
		t.Errorf("登録された OpenCode = %v, want %q", got, sock)
	}
	if _, err := Register(hubSock, Request{
		ID: "bad", Name: "repo", Repo: "/repo", Agent: "opencode",
		Session: "quagent-bad", Console: filepath.Join(paths.RunsDir(), "bad", "console.sock"),
		OpenCode: "/etc/passwd", Version: ProtocolVersion,
	}, 2*time.Second); err == nil {
		t.Error("run の外の OpenCode パスを登録できてしまった")
	}
}
