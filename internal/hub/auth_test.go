package hub

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func mustTestSession(t *testing.T, id, name, repo, agent string) *Session {
	t.Helper()
	sess, err := newSession(id, name, repo, agent, "quagent-"+id, "/tmp/c.sock")
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

// TestUnauthenticatedRejects は Cookie が無い (または不正な) リクエストが
// セッション一覧・セッション画面・API・WebSocket の入口に入れないことを確かめる。
func TestUnauthenticatedRejects(t *testing.T) {
	s := newTestServer()
	if err := s.reg.add(mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	for _, path := range []string{
		"/",
		"/session/r1",
		"/api/session",
		"/api/session?session=r1",
		"/api/terminal",
		"/api/terminal?session=r1",
		"/api/console",
		"/api/console?session=r1",
	} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("未認証の %s = %d, want 401", path, resp.StatusCode)
		}
	}

	// 未知の Cookie も 401。
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: cookieName, Value: "bogus"})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("不正な Cookie の / = %d, want 401", resp.StatusCode)
	}
}

// TestOperatorSessionListAndLegacyIsolation はパスキーでログインした運用者が
// セッション一覧から各セッションへ入れること、ワンタイム URL の Cookie は
// 交換したセッションの外へ出られないことを確かめる。
func TestOperatorSessionListAndLegacyIsolation(t *testing.T) {
	s := newTestServer()
	s1 := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	s2 := mustTestSession(t, "r2", "beta", "/repo/b", "codex")
	for _, sess := range []*Session{s1, s2} {
		if err := s.reg.add(sess); err != nil {
			t.Fatal(err)
		}
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	op := newJarClient(t)
	tok, err := s.newLoginToken()
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	op.Jar.SetCookies(u, []*http.Cookie{{Name: cookieName, Value: tok, Path: "/"}})

	// 一覧には登録中の全セッションが並ぶ。
	status, body := getBodyStatus(t, op, ts.URL+"/")
	if status != http.StatusOK {
		t.Fatalf("運用者の / = %d: %s", status, body)
	}
	for _, want := range []string{"alpha", "beta", `href="/session/r1"`, `href="/session/r2"`} {
		if !strings.Contains(body, want) {
			t.Errorf("セッション一覧に %q が無い: %s", want, body)
		}
	}
	if strings.Contains(body, "data-session") {
		t.Error("一覧の画面にセッション画面の属性が混ざっている")
	}

	// 一覧から各セッションの画面と API へ入れる。
	status, body = getBodyStatus(t, op, ts.URL+"/session/r2")
	if status != http.StatusOK || !strings.Contains(body, `data-session="r2"`) {
		t.Errorf("運用者の /session/r2 = %d: %s", status, body)
	}
	status, body = getBodyStatus(t, op, ts.URL+"/api/session?session=r2")
	if status != http.StatusOK || !strings.Contains(body, `"name":"beta"`) {
		t.Errorf("運用者の /api/session?session=r2 = %d: %s", status, body)
	}
	// WebSocket の入口も認証を通る (アップグレードしないので 401 以外になる)。
	for _, p := range []string{"/api/terminal?session=r2", "/api/console?session=r2"} {
		if status, _ := getBodyStatus(t, op, ts.URL+p); status == http.StatusUnauthorized {
			t.Errorf("運用者の %s が 401 になった", p)
		}
	}
	// 対象のセッションが無い・指定が無い・存在しない ID。
	if status, _ := getBodyStatus(t, op, ts.URL+"/api/terminal"); status != http.StatusUnauthorized {
		t.Errorf("session 未指定の /api/terminal = %d, want 401", status)
	}
	if status, _ := getBodyStatus(t, op, ts.URL+"/api/session?session=nope"); status != http.StatusNotFound {
		t.Errorf("未知セッションの /api/session = %d, want 404", status)
	}
	if status, _ := getBodyStatus(t, op, ts.URL+"/session/nope"); status != http.StatusNotFound {
		t.Errorf("未知セッションの /session/nope = %d, want 404", status)
	}

	// ワンタイム URL を交換した端末は、そのセッションだけを開ける。
	legacy := newJarClient(t)
	resp, err := legacy.Get(ts.URL + "/s/" + s1.secret)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("交換 = %d, want 302", resp.StatusCode)
	}
	status, body = getBodyStatus(t, legacy, ts.URL+"/")
	if status != http.StatusOK || !strings.Contains(body, `data-session="r1"`) {
		t.Errorf("交換後の / = %d: %s", status, body)
	}
	if status, body := getBodyStatus(t, legacy, ts.URL+"/api/session"); status != http.StatusOK || !strings.Contains(body, `"name":"alpha"`) {
		t.Errorf("交換後の /api/session = %d: %s", status, body)
	}
	if status, _ := getBodyStatus(t, legacy, ts.URL+"/api/session?session=r1"); status != http.StatusOK {
		t.Errorf("交換後の /api/session?session=r1 = %d, want 200", status)
	}
	// 交換したセッション以外へは出られない。
	for _, p := range []string{
		"/session/r2",
		"/api/session?session=r2",
		"/api/terminal?session=r2",
		"/api/console?session=r2",
	} {
		if status, _ := getBodyStatus(t, legacy, ts.URL+p); status != http.StatusUnauthorized {
			t.Errorf("交換済み端末の %s = %d, want 401", p, status)
		}
	}
	// 自分のセッションの画面は開ける。
	if status, body := getBodyStatus(t, legacy, ts.URL+"/session/r1"); status != http.StatusOK || !strings.Contains(body, `data-session="r1"`) {
		t.Errorf("交換済み端末の /session/r1 = %d: %s", status, body)
	}
}
