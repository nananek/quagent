package hub

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/console"
)

// fakeConsole は console.sock の代わりに届いたメッセージを記録する。
func fakeConsole(t *testing.T, sess *Session) chan console.Msg {
	t.Helper()
	path := filepath.Join(t.TempDir(), "console.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	sess.Console = path
	ch := make(chan console.Msg, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var m console.Msg
				if err := json.NewDecoder(c).Decode(&m); err == nil {
					ch <- m
				}
			}(c)
		}
	}()
	return ch
}

func sessionAPITestSetup(t *testing.T) (*Server, chan console.Msg, string, string) {
	t.Helper()
	s := newTestServer()
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	ch := fakeConsole(t, sess)
	other := mustTestSession(t, "r2", "beta", "/repo/b", "codex")
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	if err := s.reg.add(other); err != nil {
		t.Fatal(err)
	}
	opTok, err := s.newLoginToken()
	if err != nil {
		t.Fatal(err)
	}
	sessTok, ok := sess.Exchange(sess.secret)
	if !ok {
		t.Fatal("交換に失敗した")
	}
	return s, ch, opTok, sessTok
}

func postTerminate(t *testing.T, ts *httptest.Server, id, cookieTok, origin string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/sessions/"+id+"/terminate", nil)
	if cookieTok != "" {
		req.AddCookie(&http.Cookie{Name: cookieName, Value: cookieTok})
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func quitReceived(ch chan console.Msg) bool {
	select {
	case m := <-ch:
		return m.Type == "quit"
	case <-time.After(300 * time.Millisecond):
		return false
	}
}

// TestTerminateRejectsForeignOrigin は、許可した基点以外の Origin からの
// 終了要求を拒否し、quit を送らないことを確かめる。同一ホストの別ポートも
// 拒否する (Cookie はポートに紐づかないため)。
func TestTerminateRejectsForeignOrigin(t *testing.T) {
	for _, origin := range []string{"http://127.0.0.1:31337", "https://evil.example.com"} {
		s, ch, opTok, _ := sessionAPITestSetup(t)
		ts := httptest.NewServer(s.routes())
		code := postTerminate(t, ts, "r1", opTok, origin)
		ts.Close()
		if code != http.StatusForbidden {
			t.Errorf("Origin %q からの終了 = %d, want 403", origin, code)
		}
		if quitReceived(ch) {
			t.Errorf("Origin %q からの終了で quit が送られた", origin)
		}
	}
}

// TestTerminateAllowsLegitOrigin は、正規の Origin と Origin 無しの
// 終了要求が通り、quit が送られることを確かめる。
func TestTerminateAllowsLegitOrigin(t *testing.T) {
	s, ch, opTok, _ := sessionAPITestSetup(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	if code := postTerminate(t, ts, "r1", opTok, "http://127.0.0.1:9999"); code != http.StatusOK {
		t.Errorf("正規 Origin の終了 = %d, want 200", code)
	}
	if !quitReceived(ch) {
		t.Error("正規 Origin の終了で quit が送られていない")
	}
}

// TestTerminateSecondRequestDoesNotSendQuitAgain は、既に終了要求済みの
// セッションへ 2 回目の終了要求が来ても quit を送り直さないことを確かめる
// (画面側の二重送信ガードと合わせて、サーバー側でも終了要求を 1 回にする)。
func TestTerminateSecondRequestDoesNotSendQuitAgain(t *testing.T) {
	s, ch, opTok, _ := sessionAPITestSetup(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	if code := postTerminate(t, ts, "r1", opTok, ""); code != http.StatusOK {
		t.Fatalf("1 回目の終了 = %d, want 200", code)
	}
	if !quitReceived(ch) {
		t.Fatal("1 回目の終了で quit が送られていない")
	}
	if code := postTerminate(t, ts, "r1", opTok, ""); code != http.StatusOK {
		t.Errorf("2 回目の終了 = %d, want 200", code)
	}
	if quitReceived(ch) {
		t.Error("2 回目の終了で quit が送り直された")
	}
}

// TestSessionAPIAuth は詳細・終了 API の認証と認可を確かめる。未認証と
// 別セッションの Cookie は 401、運用者と自セッションは詳細を読める。
func TestSessionAPIAuth(t *testing.T) {
	s, _, opTok, sessTok := sessionAPITestSetup(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	get := func(path, tok string) int {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		if tok != "" {
			req.AddCookie(&http.Cookie{Name: cookieName, Value: tok})
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	if code := get("/api/sessions/r1", ""); code != http.StatusUnauthorized {
		t.Errorf("未認証の詳細 = %d, want 401", code)
	}
	if code := postTerminate(t, ts, "r1", "", ""); code != http.StatusUnauthorized {
		t.Errorf("未認証の終了 = %d, want 401", code)
	}
	if code := get("/api/sessions/r2", sessTok); code != http.StatusUnauthorized {
		t.Errorf("別セッション Cookie の詳細 = %d, want 401", code)
	}
	if code := postTerminate(t, ts, "r2", sessTok, ""); code != http.StatusUnauthorized {
		t.Errorf("別セッション Cookie の終了 = %d, want 401", code)
	}
	if code := get("/api/sessions/r1", opTok); code != http.StatusOK {
		t.Errorf("運用者の詳細 = %d, want 200", code)
	}
	if code := get("/api/sessions/r1", sessTok); code != http.StatusOK {
		t.Errorf("自セッションの詳細 = %d, want 200", code)
	}
	if code := get("/api/sessions/r404", opTok); code != http.StatusNotFound {
		t.Errorf("存在しない詳細 = %d, want 404", code)
	}
}
