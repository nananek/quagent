package hub

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nananek/quagent/internal/console"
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
		if r.URL.Path == "/api/session" {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				var body struct {
					Title    string `json:"title"`
					Location struct {
						Directory string `json:"directory"`
					} `json:"location"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"id":       "ses_new",
						"title":    body.Title,
						"location": map[string]string{"directory": body.Location.Directory},
					},
				})
				return
			}
			_, _ = io.WriteString(w, `{"data":[
				{"id":"ses_busy","title":"実行中のセッション","location":{"directory":"/work/busy"},"time":{"created":1700000000000,"updated":1700000005000,"busy":1700000010000,"idle":1700000009000}},
				{"id":"ses_idle","title":"待機中のセッション","location":{"directory":"/work/idle"},"time":{"created":1700000000000,"updated":1700000004000,"busy":1700000002000,"idle":1700000003000}}
			]}`)
			return
		}
		if r.URL.Path == "/api/skill" {
			dir, err := url.PathUnescape(r.Header.Get("x-opencode-directory"))
			if err != nil || dir != "/work" {
				http.Error(w, "unexpected directory", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"location":{"directory":"/work"},"data":[
				{"id":"skill-demo","name":"Demo","description":"デモ用のスキル","path":"skill://demo/SKILL.md","content":"secret body"},
				{"id":"skill-long","name":"Long","description":"`+strings.Repeat("長", 1200)+`","path":"skill://long/SKILL.md","content":"body"}
			]}`)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/session/") {
			rest := strings.TrimPrefix(r.URL.Path, "/api/session/")
			sid := rest
			suffix := ""
			if base, tail, ok := strings.Cut(rest, "/"); ok {
				sid, suffix = base, "/"+tail
			}
			known := sid == "ses_busy" || sid == "ses_idle"
			switch {
			case known && suffix == "/prompt" && r.Method == http.MethodPost:
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"data":{"id":"msg_new","sessionID":"`+sid+`","type":"user","delivery":"steer"}}`)
				return
			case known && suffix == "/interrupt" && r.Method == http.MethodPost:
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"interrupted":true}`)
				return
			case known && suffix == "" && r.Method == http.MethodDelete:
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		if r.URL.Path == "/api/session/ses_busy" || r.URL.Path == "/api/session/ses_idle" {
			id := r.URL.Path[len("/api/session/"):]
			w.Header().Set("Content-Type", "application/json")
			if id == "ses_busy" {
				_, _ = io.WriteString(w, `{"data":{"id":"ses_busy","title":"実行中のセッション","outcome":"succeeded","tokens":{"input":123,"output":45,"reasoning":6,"cache":{"read":7,"write":8}},"time":{"created":1700000000000,"updated":1700000005000,"busy":1700000010000,"idle":1700000009000}}}`)
			} else {
				_, _ = io.WriteString(w, `{"data":{"id":"ses_idle","title":"待機中のセッション","outcome":"failed","tokens":{"input":1,"output":2,"reasoning":3,"cache":{"read":4,"write":5}},"time":{"created":1700000000000,"updated":1700000004000,"busy":1700000002000,"idle":1700000003000}}}`)
			}
			return
		}
		if r.URL.Path == "/api/session/ses_busy/message" {
			w.Header().Set("Content-Type", "application/json")
			writeFakeOpenCodeMessages(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/session/") {
			http.Error(w, `{"_tag":"SessionNotFoundError"}`, http.StatusNotFound)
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

// fakeOpenCodeTurnUpstream は状態を切り替えられる opencode の状態 API。
type fakeOpenCodeTurnUpstream struct {
	mu              sync.Mutex
	busy            int64
	idle            int64
	updated         int64
	outcome         string
	tokens          openCodeTokenUsage
	reads           int
	descendants     map[string][]string
	active          []string
	failDescendants bool
}

func (f *fakeOpenCodeTurnUpstream) set(busy, idle, updated int64, outcome string) {
	f.mu.Lock()
	f.busy, f.idle, f.updated, f.outcome = busy, idle, updated, outcome
	f.mu.Unlock()
}

func (f *fakeOpenCodeTurnUpstream) setDescendants(parent string, children ...string) {
	f.mu.Lock()
	if f.descendants == nil {
		f.descendants = map[string][]string{}
	}
	f.descendants[parent] = append([]string(nil), children...)
	f.mu.Unlock()
}

func (f *fakeOpenCodeTurnUpstream) setActive(ids ...string) {
	f.mu.Lock()
	f.active = append([]string(nil), ids...)
	f.mu.Unlock()
}

func (f *fakeOpenCodeTurnUpstream) setDescendantsFailure(fail bool) {
	f.mu.Lock()
	f.failDescendants = fail
	f.mu.Unlock()
}

func (f *fakeOpenCodeTurnUpstream) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func startFakeOpenCodeTurnUpstream(t *testing.T, sock string) *fakeOpenCodeTurnUpstream {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeOpenCodeTurnUpstream{
		busy: 1700000010000, idle: 1700000009000,
		updated: 1700000005000, outcome: "running",
		tokens: openCodeTokenUsage{Input: 10, Output: 20},
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/session/active" && r.Method == http.MethodGet {
			f.mu.Lock()
			fail, active := f.failDescendants, append([]string(nil), f.active...)
			f.mu.Unlock()
			if fail {
				http.Error(w, "failed", http.StatusServiceUnavailable)
				return
			}
			items := make(map[string]any, len(active))
			for _, id := range active {
				items[id] = map[string]any{"id": id}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": items})
			return
		}
		if r.URL.Path == "/api/session" && r.Method == http.MethodGet && r.URL.Query().Get("parentID") != "" {
			parent := r.URL.Query().Get("parentID")
			f.mu.Lock()
			fail := f.failDescendants
			children := append([]string(nil), f.descendants[parent]...)
			f.mu.Unlock()
			if fail {
				http.Error(w, "failed", http.StatusServiceUnavailable)
				return
			}
			items := make([]map[string]string, 0, len(children))
			for _, id := range children {
				items = append(items, map[string]string{"id": id})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": items})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/session/") {
			rest := strings.TrimPrefix(r.URL.Path, "/api/session/")
			id := rest
			if base, suffix, ok := strings.Cut(rest, "/"); ok {
				id, rest = base, "/"+suffix
			} else {
				rest = ""
			}
			if rest == "" && r.Method == http.MethodGet && id == "ses_turn" {
				f.mu.Lock()
				f.reads++
				busy, idle, updated, outcome, tokens := f.busy, f.idle, f.updated, f.outcome, f.tokens
				f.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"id": id, "title": id, "outcome": outcome, "tokens": tokens,
						"time": map[string]any{"created": int64(1700000000000), "updated": updated, "busy": busy, "idle": idle},
					},
				})
				return
			}
		}
		http.Error(w, `{"_tag":"SessionNotFoundError"}`, http.StatusNotFound)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return f
}

// startFakeOpenCodeListServer は GET /api/session に固定の JSON を返す偽 opencode。
func startFakeOpenCodeListServer(t *testing.T, sock, sessionsJSON string) func() int {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	calls := 0
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/session" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, sessionsJSON)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return calls
	}
}

func writeFakeOpenCodeMessages(w http.ResponseWriter, r *http.Request) {
	longText := strings.Repeat("あ", 1200)
	messages := []map[string]any{
		{"id": "msg_001", "type": "user", "time": map[string]any{"created": int64(1700000001000)}, "text": "最初の指示"},
		{"id": "msg_002", "type": "assistant", "time": map[string]any{"created": int64(1700000002000)}, "content": []map[string]any{
			{"type": "text", "text": longText},
			{"type": "tool", "name": "read", "state": map[string]any{"status": "completed", "input": map[string]any{}, "content": []any{}}},
			{"type": "tool", "name": "edit", "state": map[string]any{"status": "completed", "input": map[string]any{}, "content": []any{}}},
			{"type": "reasoning", "text": "考え中"},
		}},
		{"id": "msg_003", "type": "synthetic", "time": map[string]any{"created": int64(1700000003000)}, "text": "通知"},
		{"id": "msg_004", "type": "shell", "time": map[string]any{"created": int64(1700000004000)}, "command": "ls -la", "output": map[string]any{"output": "file1\n", "size": 6, "cursor": 6, "truncated": false}},
		{"id": "msg_005", "type": "idle", "time": map[string]any{"created": int64(1700000005000)}, "outcome": "succeeded"},
	}
	if r.URL.Query().Get("order") == "desc" {
		for i, j := 0, len(messages)-1; i < j; i, j = i+1, j-1 {
			messages[i], messages[j] = messages[j], messages[i]
		}
	}
	offset := 0
	if cursor := r.URL.Query().Get("cursor"); cursor != "" {
		offset, _ = strconv.Atoi(cursor)
	}
	limit := 20
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 {
		limit = v
	}
	if offset < 0 {
		offset = 0
	}
	if offset > len(messages) {
		offset = len(messages)
	}
	end := offset + limit
	if end > len(messages) {
		end = len(messages)
	}
	next := ""
	if end < len(messages) {
		next = strconv.Itoa(end)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data":   messages[offset:end],
		"cursor": map[string]any{"previous": nil, "next": next},
	})
}

// TestParseOpenCodeSessionIDs は実行中セッション集合の object-map 形式と
// 既存の配列形式を受け付けることを確かめる。
func TestParseOpenCodeSessionIDs(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"実行中の object-map", `{"data":{"ses_b":{"id":"ses_b"},"ses_a":null,"other":{}}}`, "ses_a,ses_b"},
		{"空の値でもキーを ID にする", `{"data":{"ses_a":"","ses_b":{}}}`, "ses_a,ses_b"},
		{"空の object-map", `{"data":{}}`, ""},
		{"オブジェクト配列", `{"data":[{"id":"ses_c"}]}`, "ses_c"},
		{"文字列配列", `{"data":["ses_d"]}`, "ses_d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseOpenCodeSessionIDs([]byte(tc.body))
			if err != nil {
				t.Fatalf("parseOpenCodeSessionIDs: %v", err)
			}
			if strings.Join(got, ",") != tc.want {
				t.Errorf("IDs = %v, want %q", got, tc.want)
			}
		})
	}
	if _, err := parseOpenCodeSessionIDs([]byte(`{"data":{"other":{}}}`)); err == nil {
		t.Error("セッション ID キーの無い object-map がエラーにならない")
	}
}

// TestOpenCodeRequestGeneralized は共通クライアントがメソッド・パス・クエリ・
// 本文・追加ヘッダーを送り、非 2xx をエラーにすることを確かめる。
func TestOpenCodeRequestGeneralized(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "opencode.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	type captured struct {
		method, path, query, body, header string
	}
	gotCh := make(chan captured, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/fail" {
			http.Error(w, "failed", http.StatusBadGateway)
			return
		}
		body, _ := io.ReadAll(r.Body)
		gotCh <- captured{
			method: r.Method, path: r.URL.Path, query: r.URL.RawQuery,
			body: string(body), header: r.Header.Get("X-Test"),
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	s := newTestServer()
	sess := &Session{ID: "r1", OpenCode: sock}
	body, err := s.openCodeRequest(context.Background(), sess, openCodeAPIRequest{
		method:  http.MethodPost,
		path:    "/api/echo",
		query:   url.Values{"x": {"1 2"}},
		body:    []byte(`{"hello":"world"}`),
		headers: map[string]string{"X-Test": "yes"},
	})
	if err != nil {
		t.Fatalf("openCodeRequest: %v", err)
	}
	if string(body) != `{"ok":true}` {
		t.Errorf("body = %q", body)
	}
	got := <-gotCh
	if got.method != http.MethodPost || got.path != "/api/echo" || got.query != "x=1+2" ||
		got.body != `{"hello":"world"}` || got.header != "yes" {
		t.Errorf("上流へ送った要求 = %+v", got)
	}

	_, err = s.openCodeRequest(context.Background(), sess, openCodeAPIRequest{path: "/api/fail"})
	var apiErr *openCodeAPIError
	if !errors.As(err, &apiErr) || apiErr.status != http.StatusBadGateway {
		t.Errorf("非 2xx のエラー = %v", err)
	}
	if _, err := s.openCodeRequest(context.Background(), &Session{ID: "r2"}, openCodeAPIRequest{path: "/api/session"}); err == nil {
		t.Error("opencode socket が無いのに成功した")
	}
}

// TestOpenCodeFetchMessageLimits は get_opencode_messages の limit 既定値と
// 上限が upstream への limit に反映されることを確かめる。
func TestOpenCodeFetchMessageLimits(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "opencode.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var limits []string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		limits = append(limits, r.URL.Query().Get("limit"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[],"cursor":{"previous":null,"next":null}}`)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	s := newTestServer()
	sess := &Session{ID: "r1", OpenCode: sock}
	if _, err := s.fetchOpenCodeMessages(context.Background(), sess, "ses_x", 0, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.fetchOpenCodeMessages(context.Background(), sess, "ses_x", 999, ""); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := append([]string(nil), limits...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "20" || got[1] != "50" {
		t.Errorf("upstream の limit = %v, want [20 50]", got)
	}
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
	ocHref := "http://127.0.0.1:10000/opencode/r1/" + sess.opencodeToken + "/"
	for _, want := range []string{
		`id="terminal-open" href="/session/r1"`,
		`class="toolbar-link" id="opencode-link" href="` + ocHref + `" target="_blank" rel="noopener noreferrer"`,
		`OpenCode Web<svg class="external-icon"`,
		`stroke="currentColor"`,
		`id="opencode-sessions"`,
		`id="opencode-sessions-status"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("session detail に %q が無い: %s", want, body)
		}
	}
	if strings.Contains(body, "OpenCode を開く") {
		t.Error("session detail に旧ラベル OpenCode を開く が残っている")
	}
	if strings.Contains(body, `id="opencode-open"`) {
		t.Error("ツールバーに重複する OpenCode リンク (opencode-open) が残っている")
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

func TestOpenCodeOriginHandlerProxyAndAuth(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r1"))
	startFakeOpenCodeUpstream(t, sock)
	s := newTestServer()
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.OpenCode = sock
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	ots := httptest.NewServer(s.openCodeRoutes())
	defer ots.Close()
	s.lnMu.Lock()
	s.openCodeBaseURL = ots.URL
	s.lnMu.Unlock()
	opTok, err := s.newLoginToken()
	if err != nil {
		t.Fatal(err)
	}
	sessTok, _ := sess.Exchange(sess.secret)

	capPath := "/opencode/r1/" + sess.opencodeToken

	// 未認証・capability なしは 401。
	resp, err := http.Get(ots.URL + "/opencode/r1/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("未認証 = %d, want 401", resp.StatusCode)
	}

	// operator Cookie だけでは別セッションにも自身にも入れない。
	resp, err = http.DefaultClient.Do(mustReq(t, http.MethodGet, ots.URL+"/opencode/r1/", opTok, ""))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("operator Cookie のみ = %d, want 401", resp.StatusCode)
	}

	// capability パス付きなら通常のオリジンで CSP sandbox を付けずに上流の CSP を通す。
	resp, err = http.DefaultClient.Do(mustReq(t, http.MethodGet, ots.URL+capPath+"/", opTok, ""))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "<html>/</html>" {
		t.Fatalf("root = %d %q", resp.StatusCode, body)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); csp != "custom-csp" {
		t.Errorf("CSP = %q, want 上流の custom-csp (sandbox を強制しない)", csp)
	}

	// セッション束縛 Cookie で API を中継し、Cookie/Authorization/Referer を漏らさない。
	req := mustReq(t, http.MethodGet, ots.URL+"/opencode/r1/api/echo?a=1", sessTok, "")
	req.Header.Set("Origin", ots.URL)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("api = %d %s", resp.StatusCode, body)
	}
	var got map[string]string
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got["path"] != "/api/echo" || got["cookie"] != "" || got["auth"] != "" || got["referer"] != "" {
		t.Errorf("upstream 転送内容 = %v", got)
	}
	if ck := resp.Header.Get("Set-Cookie"); ck != "" {
		t.Errorf("Set-Cookie が透過された: %q", ck)
	}

	// 別 Origin からの要求は拒否。
	req = mustReq(t, http.MethodGet, ots.URL+capPath+"/api/echo", opTok, "")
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

func mustReq(t *testing.T, method, rawURL, tok, origin string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tok != "" {
		req.AddCookie(&http.Cookie{Name: cookieName, Value: tok})
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	return req
}

func TestOpenCodeSessionsAPI(t *testing.T) {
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
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	code, body, _ := getWithCookie(t, http.MethodGet, ts.URL+"/api/sessions/r1/opencode", opTok)
	if code != http.StatusOK {
		t.Fatalf("opencode セッション一覧 API = %d: %s", code, body)
	}
	var doc struct {
		Sessions []openCodeSessionSummary `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Sessions) != 2 {
		t.Fatalf("sessions = %d, want 2: %s", len(doc.Sessions), body)
	}
	if got := doc.Sessions[0]; got.ID != "ses_busy" || got.Title != "実行中のセッション" ||
		got.Directory != "/work/busy" || !got.Busy || got.UpdatedAt != "2023-11-14T22:13:25Z" {
		t.Errorf("busy セッション = %+v", got)
	}
	if got := doc.Sessions[1]; got.ID != "ses_idle" || got.Busy || got.UpdatedAt != "2023-11-14T22:13:24Z" {
		t.Errorf("idle セッション = %+v", got)
	}

	if code, _, _ := getWithCookie(t, http.MethodGet, ts.URL+"/api/sessions/r1/opencode", ""); code != http.StatusUnauthorized {
		t.Errorf("未認証 = %d, want 401", code)
	}
	if code, _, _ := getWithCookie(t, http.MethodGet, ts.URL+"/api/sessions/r2/opencode", opTok); code != http.StatusNotFound {
		t.Errorf("OpenCode の無いセッション = %d, want 404", code)
	}
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/sessions/r1/opencode", nil)
	req.AddCookie(&http.Cookie{Name: cookieName, Value: opTok})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /api/sessions/r1/opencode = %d, want 405", resp.StatusCode)
	}
}

// TestOpenCodeSessionsAPIWaitingInput は未回答フォームがある OpenCode セッションに
// waiting_input が付き、画面 JS がスピナーではなく質問回答待ちを出すことを確かめる。
func TestOpenCodeSessionsAPIWaitingInput(t *testing.T) {
	consolePath := testConsolePath(t, "r1")
	fc := newApprovalsConsole(t, consolePath)
	sock := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r1"))
	startFakeOpenCodeUpstream(t, sock)
	s := newTestServer()
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.Console = consolePath
	sess.OpenCode = sock
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	s.startTracker(sess)
	t.Cleanup(func() { s.stopTracker(sess) })
	opTok, err := s.newLoginToken()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	fc.send(t, console.Msg{Type: "opencodeforms", OpenCodeForms: []console.OpenCodeForm{
		{ID: "frm_wait", SessionID: "ses_busy", Title: "Questions", Summary: "q0: 選ぶ"},
		{ID: "frm_other", SessionID: "ses_other", Title: "Other", Summary: "other"},
	}})
	waitRegistered(t, "未回答フォームの反映", func() bool {
		pending, _ := s.openCodeFormsSnapshot("r1", "")
		return len(pending) == 2
	})

	load := func() map[string]map[string]any {
		t.Helper()
		code, body, _ := getWithCookie(t, http.MethodGet, ts.URL+"/api/sessions/r1/opencode", opTok)
		if code != http.StatusOK {
			t.Fatalf("opencode セッション一覧 API = %d: %s", code, body)
		}
		var doc struct {
			Sessions []map[string]any `json:"sessions"`
		}
		if err := json.Unmarshal([]byte(body), &doc); err != nil {
			t.Fatal(err)
		}
		out := map[string]map[string]any{}
		for _, item := range doc.Sessions {
			id, _ := item["id"].(string)
			out[id] = item
		}
		return out
	}
	got := load()
	if got["ses_busy"]["waiting_input"] != true || got["ses_busy"]["busy"] != true {
		t.Errorf("フォームのあるセッション = %v", got["ses_busy"])
	}
	if v, ok := got["ses_idle"]["waiting_input"]; ok && v != false {
		t.Errorf("フォームの無いセッション = %v", got["ses_idle"])
	}

	fc.send(t, console.Msg{Type: "opencodeforms", OpenCodeForms: []console.OpenCodeForm{}})
	waitRegistered(t, "フォームの消滅", func() bool {
		pending, _ := s.openCodeFormsSnapshot("r1", "")
		return len(pending) == 0
	})
	got = load()
	if v, ok := got["ses_busy"]["waiting_input"]; ok && v != false {
		t.Errorf("フォーム消滅後のセッション = %v", got["ses_busy"])
	}

	appJS := readAsset(t, "assets/app.js")
	for _, want := range []string{
		"s.waiting_input", "opencode-session-waiting", `"⚠️ 質問回答待ち"`,
	} {
		if !strings.Contains(appJS, want) {
			t.Errorf("app.js に %q が無い", want)
		}
	}
	appCSS := readAsset(t, "assets/app.css")
	for _, want := range []string{
		".opencode-session.waiting", ".opencode-session-waiting",
	} {
		if !strings.Contains(appCSS, want) {
			t.Errorf("app.css に %q が無い", want)
		}
	}
}

func TestOpenCodeSessionDetailTabsDefaultToOpenCode(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := newTestServer()
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.OpenCode = paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r1"))
	sess.Remote = true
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
		t.Fatalf("session detail = %d: %s", code, body)
	}
	for _, want := range []string{
		`id="detail-tabs"`,
		`id="tab-opencode" role="tab" aria-controls="opencode-section" aria-selected="true"`,
		`id="tab-history" role="tab" aria-controls="history-card" aria-selected="false"`,
		`id="opencode-section" role="tabpanel" aria-labelledby="tab-opencode"`,
		`id="history-card" role="tabpanel" aria-labelledby="tab-history" hidden`,
		`id="approvals"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("session detail に %q が無い: %s", want, body)
		}
	}
	if strings.Contains(body, `id="opencode-open"`) {
		t.Error("ツールバーに重複する OpenCode リンクが残っている")
	}
}

// TestOpenCodeOriginOperatorCookieCannotCrossSessions は、opencode 別オリジンで
// 共有 operator Cookie だけでは任意のセッションへ入れないこと、および
// capability を欠いた別セッションアクセスが拒否されることを確かめる。
func TestOpenCodeOriginOperatorCookieCannotCrossSessions(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock1 := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r1"))
	sock2 := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r2"))
	startFakeOpenCodeUpstream(t, sock1)
	startFakeOpenCodeUpstream(t, sock2)

	s := newTestServer()
	sess1 := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess1.OpenCode = sock1
	if err := s.reg.add(sess1); err != nil {
		t.Fatal(err)
	}
	sess2 := mustTestSession(t, "r2", "beta", "/repo/b", "opencode")
	sess2.OpenCode = sock2
	if err := s.reg.add(sess2); err != nil {
		t.Fatal(err)
	}
	ots := httptest.NewServer(s.openCodeRoutes())
	defer ots.Close()
	s.lnMu.Lock()
	s.openCodeBaseURL = ots.URL
	s.lnMu.Unlock()

	opTok, err := s.newLoginToken()
	if err != nil {
		t.Fatal(err)
	}
	sessTok1, _ := sess1.Exchange(sess1.secret)

	// operator Cookie だけでは r2 へ入れない。
	for _, p := range []string{"/opencode/r2/", "/opencode/r2/api/echo"} {
		resp, err := http.DefaultClient.Do(mustReq(t, http.MethodGet, ots.URL+p, opTok, ""))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("operator Cookie のみの %s = %d, want 401", p, resp.StatusCode)
		}
	}
	// セッション束縛 Cookie r1 でも r2 へは入れない。
	resp, err := http.DefaultClient.Do(mustReq(t, http.MethodGet, ots.URL+"/opencode/r2/api/echo", sessTok1, ""))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("別セッション Cookie の r2 = %d, want 401", resp.StatusCode)
	}
	// r2 の capability パスならアクセスできる。
	resp, err = http.DefaultClient.Do(mustReq(t, http.MethodGet, ots.URL+"/opencode/r2/"+sess2.opencodeToken+"/api/echo", "", ""))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("capability 付き r2 = %d, want 200", resp.StatusCode)
	}
}

// TestOpenCodeWriteRequests は作成・プロンプト送信・中断・削除が
// opencode の HTTP API へ期待どおりのメソッド・パス・本文を送ることを確かめる。
func TestOpenCodeWriteRequests(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "opencode.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	type captured struct {
		method, path, body, contentType string
	}
	gotCh := make(chan captured, 8)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotCh <- captured{
			method: r.Method, path: r.URL.Path, body: string(body),
			contentType: r.Header.Get("Content-Type"),
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/session":
			_, _ = io.WriteString(w, `{"data":{"id":"ses_created"}}`)
		case strings.HasSuffix(r.URL.Path, "/prompt"):
			_, _ = io.WriteString(w, `{"data":{"id":"msg_created"}}`)
		case strings.HasSuffix(r.URL.Path, "/interrupt"):
			_, _ = io.WriteString(w, `{"interrupted":true}`)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	s := newTestServer()
	sess := &Session{ID: "r1", OpenCode: sock}
	ctx := context.Background()

	id, err := s.createOpenCodeSession(ctx, sess, " 新しいセッション ", "")
	if err != nil {
		t.Fatalf("createOpenCodeSession: %v", err)
	}
	if id != "ses_created" {
		t.Errorf("作成したセッション ID = %q", id)
	}
	got := <-gotCh
	if got.method != http.MethodPost || got.path != "/api/session" || got.contentType != "application/json" {
		t.Errorf("作成要求 = %+v", got)
	}
	type createPayload struct {
		Title    string `json:"title"`
		Location struct {
			Directory string `json:"directory"`
		} `json:"location"`
	}
	var createBody createPayload
	if err := json.Unmarshal([]byte(got.body), &createBody); err != nil {
		t.Fatalf("作成本文を解釈できない: %q", got.body)
	}
	if createBody.Title != "新しいセッション" || createBody.Location.Directory != "/work" {
		t.Errorf("作成本文 = %+v", createBody)
	}

	if _, err := s.createOpenCodeSession(ctx, sess, "", "/work/sub"); err != nil {
		t.Fatalf("createOpenCodeSession (directory 指定): %v", err)
	}
	got = <-gotCh
	createBody = createPayload{}
	if err := json.Unmarshal([]byte(got.body), &createBody); err != nil {
		t.Fatalf("作成本文を解釈できない: %q", got.body)
	}
	if createBody.Title != "" || createBody.Location.Directory != "/work/sub" {
		t.Errorf("ディレクトリ指定の作成本文 = %q", got.body)
	}

	msgID, err := s.promptOpenCodeSession(ctx, sess, "ses_busy", "  こんにちは  ",
		[]openCodePromptSkill{{ID: " skill-demo "}})
	if err != nil {
		t.Fatalf("promptOpenCodeSession: %v", err)
	}
	if msgID != "msg_created" {
		t.Errorf("メッセージ ID = %q", msgID)
	}
	got = <-gotCh
	if got.method != http.MethodPost || got.path != "/api/session/ses_busy/prompt" {
		t.Errorf("プロンプト要求 = %+v", got)
	}
	var promptBody struct {
		Text   string `json:"text"`
		Skills []struct {
			ID string `json:"id"`
		} `json:"skills"`
	}
	if err := json.Unmarshal([]byte(got.body), &promptBody); err != nil {
		t.Fatalf("プロンプト本文を解釈できない: %q", got.body)
	}
	if promptBody.Text != "こんにちは" || len(promptBody.Skills) != 1 || promptBody.Skills[0].ID != "skill-demo" {
		t.Errorf("プロンプト本文 = %+v", promptBody)
	}

	if _, err := s.promptOpenCodeSession(ctx, sess, "ses_busy", "次", nil); err != nil {
		t.Fatalf("promptOpenCodeSession (skills なし): %v", err)
	}
	got = <-gotCh
	if strings.Contains(got.body, "skills") {
		t.Errorf("skills 未指定の本文に skills が含まれている: %q", got.body)
	}

	interrupted, err := s.interruptOpenCodeSession(ctx, sess, "ses_busy")
	if err != nil {
		t.Fatalf("interruptOpenCodeSession: %v", err)
	}
	if !interrupted {
		t.Error("interrupted = false, want true")
	}
	got = <-gotCh
	if got.method != http.MethodPost || got.path != "/api/session/ses_busy/interrupt" {
		t.Errorf("中断要求 = %+v", got)
	}

	if err := s.deleteOpenCodeSession(ctx, sess, "ses_busy"); err != nil {
		t.Fatalf("deleteOpenCodeSession: %v", err)
	}
	got = <-gotCh
	if got.method != http.MethodDelete || got.path != "/api/session/ses_busy" {
		t.Errorf("削除要求 = %+v", got)
	}
}

// TestOpenCodeWriteValidationAndErrors は書き込み系の入力検証と
// 未知セッション (HTTP 404) のエラー変換を確かめる。
func TestOpenCodeWriteValidationAndErrors(t *testing.T) {
	s := newTestServer()
	sess := &Session{ID: "r1", OpenCode: filepath.Join(t.TempDir(), "missing.sock")}
	ctx := context.Background()

	for _, tc := range []struct {
		name  string
		text  string
		skill []openCodePromptSkill
	}{
		{"空 text", "", nil},
		{"空白だけの text", " \t\n ", nil},
		{"長すぎる text", strings.Repeat("あ", openCodePromptTextMaxRunes+1), nil},
		{"空の skill id", "hello", []openCodePromptSkill{{ID: " "}}},
	} {
		if _, err := s.promptOpenCodeSession(ctx, sess, "ses_busy", tc.text, tc.skill); err == nil {
			t.Errorf("%s: エラーにならなかった", tc.name)
		}
	}

	sock := filepath.Join(t.TempDir(), "notfound.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"_tag":"SessionNotFoundError"}`, http.StatusNotFound)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	sess.OpenCode = sock

	if _, err := s.promptOpenCodeSession(ctx, sess, "ses_missing", "hello", nil); err == nil || !strings.Contains(err.Error(), "見つからない") {
		t.Errorf("prompt の 404 = %v", err)
	}
	if _, err := s.interruptOpenCodeSession(ctx, sess, "ses_missing"); err == nil || !strings.Contains(err.Error(), "見つからない") {
		t.Errorf("interrupt の 404 = %v", err)
	}
	if err := s.deleteOpenCodeSession(ctx, sess, "ses_missing"); err == nil || !strings.Contains(err.Error(), "見つからない") {
		t.Errorf("delete の 404 = %v", err)
	}
}

// TestOpenCodeMessageTruncationAndSkillsFull はメッセージ本文の切り詰め表示と
// スキル説明の既定切り詰め・full 指定を確かめる。
func TestOpenCodeMessageTruncationAndSkillsFull(t *testing.T) {
	long := openCodeRawMessage{ID: "m1", Type: "user", Text: strings.Repeat("あ", 10)}
	truncated := summarizeOpenCodeMessage(long, 5)
	if !truncated.Truncated || utf8.RuneCountInString(truncated.Text) != 6 || !strings.HasSuffix(truncated.Text, "…") {
		t.Errorf("maxText=5 の要約 = %+v", truncated)
	}
	short := summarizeOpenCodeMessage(openCodeRawMessage{ID: "m2", Type: "user", Text: "abc"})
	if short.Truncated || short.Text != "abc" {
		t.Errorf("短い本文の要約 = %+v", short)
	}
	clamped := summarizeOpenCodeMessage(openCodeRawMessage{
		ID: "m3", Type: "user", Text: strings.Repeat("あ", openCodeMessageTextMaxRunes+50),
	}, openCodeMessageTextMaxRunes+100)
	if !clamped.Truncated || utf8.RuneCountInString(clamped.Text) != openCodeMessageTextMaxRunes+1 {
		t.Errorf("クランプ後の要約 = %d ルーン, truncated=%v", utf8.RuneCountInString(clamped.Text), clamped.Truncated)
	}

	sock := filepath.Join(t.TempDir(), "opencode.sock")
	startFakeOpenCodeUpstream(t, sock)
	s := newTestServer()
	sess := &Session{ID: "r1", OpenCode: sock}
	ctx := context.Background()
	if _, err := s.fetchOpenCodeMessages(ctx, sess, "ses_busy", 0, "", -1); err == nil {
		t.Error("負の max_text がエラーにならない")
	}

	skills, err := s.fetchOpenCodeSkills(ctx, sess)
	if err != nil {
		t.Fatalf("fetchOpenCodeSkills: %v", err)
	}
	if len(skills) != 2 {
		t.Fatalf("fetchOpenCodeSkills = %d 件", len(skills))
	}
	if utf8.RuneCountInString(skills[1].Description) != openCodeSkillDescriptionRunes+1 ||
		!strings.HasSuffix(skills[1].Description, "…") {
		t.Errorf("既定の説明 = %d ルーン", utf8.RuneCountInString(skills[1].Description))
	}
	full, err := s.fetchOpenCodeSkills(ctx, sess, true)
	if err != nil {
		t.Fatalf("fetchOpenCodeSkills(full): %v", err)
	}
	if full[1].Description != strings.Repeat("長", 1200) {
		t.Errorf("full の説明 = %d ルーン", utf8.RuneCountInString(full[1].Description))
	}
}

// TestStopTrackerClosesFormsNotify は停止時に待機チャネルを閉じて待ち手を
// 起こし、同じ ID の別セッションの中継には触らないことを確かめる。
func TestStopTrackerClosesFormsNotify(t *testing.T) {
	s := newTestServer()
	oldSess := mustTestSession(t, "r1", "old", "/repo/a", "opencode")
	newSess := mustTestSession(t, "r1", "new", "/repo/a", "opencode")
	oldNotify := make(chan struct{})
	newNotify := make(chan struct{})
	oldBridge := newConsoleBridge(filepath.Join(t.TempDir(), "old.sock"), nil)
	newBridge := newConsoleBridge(filepath.Join(t.TempDir(), "new.sock"), nil)
	t.Cleanup(oldBridge.Close)
	t.Cleanup(newBridge.Close)

	s.trackersMu.Lock()
	s.trackers[oldSess.ID] = &sessionTracker{sess: oldSess, bridge: oldBridge, formsNotify: oldNotify}
	s.trackersMu.Unlock()
	s.stopTracker(oldSess)
	select {
	case <-oldNotify:
	default:
		t.Fatal("停止で待機チャネルが閉じなかった")
	}

	s.trackersMu.Lock()
	s.trackers[newSess.ID] = &sessionTracker{sess: newSess, bridge: newBridge, formsNotify: newNotify}
	s.trackersMu.Unlock()
	s.stopTracker(oldSess)
	select {
	case <-newNotify:
		t.Fatal("別セッションの待機チャネルが閉じた")
	default:
	}
	s.trackersMu.Lock()
	cur := s.trackers[newSess.ID]
	s.trackersMu.Unlock()
	if cur == nil || cur.sess != newSess {
		t.Fatal("同じ ID の別セッションの中継が消えた")
	}
	s.stopTracker(newSess)
	select {
	case <-newNotify:
	default:
		t.Fatal("別セッションの停止で待機チャネルが閉じなかった")
	}
}

func TestSessionListOpenCodeCounts(t *testing.T) {
	consolePath := testConsolePath(t, "r1")
	fc := newApprovalsConsole(t, consolePath)
	sock := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r1"))
	listCalls := startFakeOpenCodeListServer(t, sock, `{"data":[
		{"id":"ses_busy","title":"Busy","location":{"directory":"/work"},"time":{"updated":1700000003000,"busy":3000,"idle":1000}},
		{"id":"ses_wait","title":"Wait","location":{"directory":"/work"},"time":{"updated":1700000003000,"busy":3000,"idle":1000}},
		{"id":"ses_idle","title":"Idle","location":{"directory":"/work"},"time":{"updated":1700000003000,"busy":1000,"idle":2000}}
	]}`)
	zeroSock := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r3"))
	startFakeOpenCodeListServer(t, zeroSock, `{"data":[]}`)
	failSock := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r4"))

	s := newTestServer()
	alpha := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	alpha.Console = consolePath
	alpha.OpenCode = sock
	if err := s.reg.add(alpha); err != nil {
		t.Fatal(err)
	}
	s.startTracker(alpha)
	t.Cleanup(func() { s.stopTracker(alpha) })
	beta := mustTestSession(t, "r2", "beta", "/repo/b", "claude")
	if err := s.reg.add(beta); err != nil {
		t.Fatal(err)
	}
	zero := mustTestSession(t, "r3", "zero", "/repo/c", "opencode")
	zero.OpenCode = zeroSock
	if err := s.reg.add(zero); err != nil {
		t.Fatal(err)
	}
	failed := mustTestSession(t, "r4", "failed", "/repo/d", "opencode")
	failed.OpenCode = failSock
	if err := s.reg.add(failed); err != nil {
		t.Fatal(err)
	}

	fc.send(t, console.Msg{Type: "opencodeforms", OpenCodeForms: []console.OpenCodeForm{
		{ID: "frm_wait", SessionID: "ses_wait", Title: "Questions", Summary: "q0: 選ぶ"},
	}})
	waitRegistered(t, "未回答フォームの反映", func() bool {
		pending, _ := s.openCodeFormsSnapshot("r1", "ses_wait")
		return len(pending) == 1
	})

	opTok, err := s.newLoginToken()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	code, body, _ := getWithCookie(t, http.MethodGet, ts.URL+"/", opTok)
	if code != http.StatusOK {
		t.Fatalf("セッション一覧 = %d: %s", code, body)
	}
	for _, want := range []string{
		"opencode-count-busy", "opencode-spinner",
		"opencode-count-waiting", "⚠️1",
		"opencode-count-idle", "・ 1",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("セッション一覧に %q が無い: %s", want, body)
		}
	}
	// OpenCode があるセッションが 0 件のときだけ「セッションなし」を出す。
	if got := strings.Count(body, "セッションなし"); got != 1 {
		t.Errorf("「セッションなし」の数 = %d, want 1: %s", got, body)
	}
	if !strings.Contains(body, "取得できません") {
		t.Errorf("取得失敗の控えめな表示が無い: %s", body)
	}
	if !strings.Contains(body, `>alpha<`) || !strings.Contains(body, `>beta<`) {
		t.Errorf("セッション名が無い: %s", body)
	}

	sums := s.openCodeListSummaries([]*Session{alpha, beta, zero, failed})
	if got := sums["r1"].Counts; got.Busy != 1 || got.Waiting != 1 || got.Idle != 1 {
		t.Errorf("alpha の内訳 = %+v, want busy1 waiting1 idle1", got)
	}
	if sums["r2"].Supported || sums["r2"].None() {
		t.Errorf("OpenCode を使わないセッション = %+v, want 表示なし", sums["r2"])
	}
	if !sums["r3"].Supported || !sums["r3"].None() {
		t.Errorf("0 件のセッション = %+v, want セッションなし", sums["r3"])
	}
	if !sums["r4"].Supported || !sums["r4"].Failed {
		t.Errorf("取得失敗のセッション = %+v, want failed", sums["r4"])
	}

	// キャッシュが効いている間は同じ opencode へ再問い合わせしない。
	if listCalls() != 1 {
		t.Fatalf("初回の一覧取得 = %d 回, want 1", listCalls())
	}
	if code, _, _ := getWithCookie(t, http.MethodGet, ts.URL+"/", opTok); code != http.StatusOK {
		t.Fatalf("2 回目のセッション一覧 = %d", code)
	}
	if listCalls() != 1 {
		t.Errorf("キャッシュ中の一覧取得 = %d 回, want 1", listCalls())
	}
}

// TestOpenCodeSessionEventsSSE は opencode セッションの状態が SSE で
// busy → waiting_input → busy → idle (終端) と流れ、idle を送ったら閉じることを
// 確かめる。
func TestOpenCodeSessionEventsSSE(t *testing.T) {
	shortenOpenCodeTurnPoll(t, 10*time.Millisecond)
	s := newOperatorTestServer(t, testOperatorAuth(t))
	consolePath := testConsolePath(t, "r1")
	fc := newApprovalsConsole(t, consolePath)
	sock := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r1"))
	upstream := startFakeOpenCodeTurnUpstream(t, sock)
	upstream.set(1700000020000, 1700000010000, 1700000015000, "running")
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.Console = consolePath
	sess.OpenCode = sock
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	s.startTracker(sess)
	t.Cleanup(func() { s.stopTracker(sess) })
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	eventPath := "/api/sessions/r1/opencode/ses_turn/events"
	if resp, err := http.Get(ts.URL + eventPath); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("未認証の SSE = %d, want 401", resp.StatusCode)
		}
	}

	c := newJarClient(t)
	if resp, body := loginWithPassword(t, c, ts.URL, testOperatorUsername, testOperatorPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("login = %d: %s", resp.StatusCode, body)
	}
	resp, err := c.Get(ts.URL + eventPath)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("SSE 応答 = %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	type result struct {
		state openCodeTurnState
		err   error
	}
	events := make(chan result, 16)
	go func() {
		br := bufio.NewReader(resp.Body)
		for {
			var data string
			for {
				line, err := br.ReadString('\n')
				if err != nil {
					events <- result{err: err}
					close(events)
					return
				}
				line = strings.TrimRight(line, "\r\n")
				if line == "" {
					break
				}
				if strings.HasPrefix(line, "data: ") {
					data = strings.TrimPrefix(line, "data: ")
				}
			}
			var st openCodeTurnState
			if err := json.Unmarshal([]byte(data), &st); err != nil {
				events <- result{err: err}
				close(events)
				return
			}
			events <- result{state: st}
		}
	}()
	next := func() openCodeTurnState {
		t.Helper()
		select {
		case r, ok := <-events:
			if !ok {
				t.Fatal("SSE が閉じた")
			}
			if r.err != nil {
				t.Fatalf("SSE を読めない: %v", r.err)
			}
			return r.state
		case <-time.After(3 * time.Second):
			t.Fatal("SSE の更新が届かない")
		}
		return openCodeTurnState{}
	}

	if st := next(); st.State != openCodeTurnStateBusy || !st.Busy {
		t.Fatalf("初回イベント = %+v", st)
	}
	fc.send(t, console.Msg{Type: "opencodeforms", OpenCodeForms: []console.OpenCodeForm{
		{ID: "frm_sse", SessionID: "ses_turn", Title: "質問", Summary: "q0: 選ぶ"},
	}})
	st := next()
	if st.State != openCodeTurnStateWaitingInput || len(st.Pending) != 1 ||
		st.Pending[0].ID != "frm_sse" || st.Pending[0].Title != "質問" {
		t.Fatalf("waiting_input のイベント = %+v", st)
	}
	fc.send(t, console.Msg{Type: "opencodeforms", OpenCodeForms: []console.OpenCodeForm{}})
	if st := next(); st.State != openCodeTurnStateBusy || len(st.Pending) != 0 {
		t.Fatalf("フォーム消滅後のイベント = %+v", st)
	}
	upstream.set(1700000020000, 1700000030000, 1700000025000, "succeeded")
	st = next()
	if st.State != openCodeTurnStateIdle || st.Busy || st.Outcome != "succeeded" {
		t.Fatalf("終端イベント = %+v", st)
	}
	select {
	case r, ok := <-events:
		if ok && r.err == nil {
			t.Fatalf("終端後にイベントが続いた: %+v", r.state)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SSE が終端で閉じない")
	}
}

// TestOpenCodeSessionEventsRejectsBadRequests は SSE の認可と入力検査を確かめる。
func TestOpenCodeSessionEventsRejectsBadRequests(t *testing.T) {
	shortenOpenCodeTurnPoll(t, 10*time.Millisecond)
	s := newOperatorTestServer(t, testOperatorAuth(t))
	sock := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r1"))
	startFakeOpenCodeTurnUpstream(t, sock)
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.OpenCode = sock
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	noOpenCode := mustTestSession(t, "r2", "beta", "/repo/b", "opencode")
	if err := s.reg.add(noOpenCode); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	c := newJarClient(t)
	if resp, body := loginWithPassword(t, c, ts.URL, testOperatorUsername, testOperatorPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("login = %d: %s", resp.StatusCode, body)
	}
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/api/sessions/r1/opencode/ses_turn/extra", http.StatusNotFound},
		{"/api/sessions/r1/opencode/ses_turn", http.StatusNotFound},
		{"/api/sessions/r2/opencode/ses_turn/events", http.StatusNotFound},
		{"/api/sessions/nope/opencode/ses_turn/events", http.StatusNotFound},
	} {
		resp, err := c.Get(ts.URL + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("GET %s = %d, want %d", tc.path, resp.StatusCode, tc.want)
		}
	}
}
