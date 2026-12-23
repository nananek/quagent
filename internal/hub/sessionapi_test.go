package hub

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/remote"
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

func postTerminateResponse(t *testing.T, ts *httptest.Server, id, cookieTok, origin string) (int, string) {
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
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

// TestTerminateMissingSession は存在しないセッションへの終了要求が 404 と
// 決められた文言を返すことを確かめる。
func TestTerminateMissingSession(t *testing.T) {
	s, _, opTok, _ := sessionAPITestSetup(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	code, body := postTerminateResponse(t, ts, "r404", opTok, "")
	if code != http.StatusNotFound {
		t.Errorf("存在しないセッションの終了 = %d, want 404: %s", code, body)
	}
	if !strings.Contains(body, "セッションが終了している") {
		t.Errorf("存在しないセッションの終了の文言 = %q, want セッションが終了している", body)
	}
}

// TestTerminateSendFailure は quit を送れなかったときに 502 と決められた
// 文言を返し、終了要求済みの記録を取り消して再試行できることを確かめる。
func TestTerminateSendFailure(t *testing.T) {
	s, _, opTok, _ := sessionAPITestSetup(t)
	sess, ok := s.reg.get("r1")
	if !ok {
		t.Fatal("セッションが見つからない")
	}
	sess.Console = filepath.Join(t.TempDir(), "missing.sock")
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	for i := 1; i <= 2; i++ {
		code, body := postTerminateResponse(t, ts, "r1", opTok, "")
		if code != http.StatusBadGateway {
			t.Errorf("%d 回目の終了 = %d, want 502: %s", i, code, body)
		}
		if !strings.Contains(body, "エージェントを終了できない") {
			t.Errorf("%d 回目の終了の文言 = %q, want エージェントを終了できない", i, body)
		}
	}
}

// TestTerminateAlreadyTerminating は既に終了要求済みのセッションへ来た
// 終了要求が quit を送らず 200 とセッション詳細を返すことを確かめる。
func TestTerminateAlreadyTerminating(t *testing.T) {
	s, ch, opTok, _ := sessionAPITestSetup(t)
	sess, ok := s.reg.get("r1")
	if !ok {
		t.Fatal("セッションが見つからない")
	}
	if !sess.MarkTerminating() {
		t.Fatal("終了要求済みにできない")
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	code, body := postTerminateResponse(t, ts, "r1", opTok, "")
	if code != http.StatusOK {
		t.Errorf("終了要求済みの終了 = %d, want 200: %s", code, body)
	}
	if !strings.Contains(body, `"id":"r1"`) {
		t.Errorf("終了要求済みの応答にセッション詳細が無い: %s", body)
	}
	if quitReceived(ch) {
		t.Error("終了要求済みの終了で quit が送られた")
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

func newRemoteHistorySession(t *testing.T, remote bool) (*Session, string) {
	t.Helper()
	consolePath := testConsolePath(t, "r1")
	sess, err := newSession("r1", "alpha", "/repo/a", "none", "quagent-r1", consolePath)
	if err != nil {
		t.Fatal(err)
	}
	sess.Remote = remote
	return sess, filepath.Dir(consolePath)
}

func writeRemoteHistoryLog(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, remote.HistoryFileName), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestRemoteHistoryEntries は remote agent の SSH コマンド履歴ファイルの
// 解釈と、ファイル欠落・remote でないセッション・末尾 200 件の制限を固定する。
func TestRemoteHistoryEntries(t *testing.T) {
	t.Run("missing file returns empty non-nil slice", func(t *testing.T) {
		sess, _ := newRemoteHistorySession(t, true)
		got := remoteHistoryEntries(sess)
		if got == nil || len(got) != 0 {
			t.Errorf("entries = %#v, want empty non-nil slice", got)
		}
	})

	t.Run("non-remote session returns empty non-nil slice", func(t *testing.T) {
		sess, dir := newRemoteHistorySession(t, false)
		writeRemoteHistoryLog(t, dir, "1700000000\tcmd\n")
		got := remoteHistoryEntries(sess)
		if got == nil || len(got) != 0 {
			t.Errorf("entries = %#v, want empty non-nil slice", got)
		}
	})

	t.Run("normal lines use UTC RFC3339", func(t *testing.T) {
		sess, dir := newRemoteHistorySession(t, true)
		writeRemoteHistoryLog(t, dir, "1700000000\tcd /work\n1700000005\tgit status\n")
		got := remoteHistoryEntries(sess)
		want := []remoteHistoryEntry{
			{At: "2023-11-14T22:13:20Z", Command: "cd /work"},
			{At: "2023-11-14T22:13:25Z", Command: "git status"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("entries = %#v, want %#v", got, want)
		}
	})

	t.Run("tabless and non-numeric prefix lines have empty At", func(t *testing.T) {
		sess, dir := newRemoteHistorySession(t, true)
		writeRemoteHistoryLog(t, dir, "plain command\nabc\tdef\n")
		got := remoteHistoryEntries(sess)
		want := []remoteHistoryEntry{
			{At: "", Command: "plain command"},
			{At: "", Command: "abc\tdef"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("entries = %#v, want %#v", got, want)
		}
	})

	t.Run("empty command after epoch is skipped", func(t *testing.T) {
		sess, dir := newRemoteHistorySession(t, true)
		writeRemoteHistoryLog(t, dir, "1700000000\t\n1700000001\tok\n")
		got := remoteHistoryEntries(sess)
		want := []remoteHistoryEntry{
			{At: "2023-11-14T22:13:21Z", Command: "ok"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("entries = %#v, want %#v", got, want)
		}
	})

	t.Run("CRLF leaves no carriage return in command", func(t *testing.T) {
		sess, dir := newRemoteHistorySession(t, true)
		writeRemoteHistoryLog(t, dir, "1700000000\tcmd\r\n1700000001\techo hi\r\n")
		got := remoteHistoryEntries(sess)
		want := []remoteHistoryEntry{
			{At: "2023-11-14T22:13:20Z", Command: "cmd"},
			{At: "2023-11-14T22:13:21Z", Command: "echo hi"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("entries = %#v, want %#v", got, want)
		}
	})

	t.Run("keeps only last 200 entries", func(t *testing.T) {
		sess, dir := newRemoteHistorySession(t, true)
		const total = remoteHistoryLimit + 5
		var raw strings.Builder
		for i := 0; i < total; i++ {
			fmt.Fprintf(&raw, "%d\tcmd-%03d\n", 1700000000+i, i)
		}
		writeRemoteHistoryLog(t, dir, raw.String())
		got := remoteHistoryEntries(sess)
		want := make([]remoteHistoryEntry, 0, remoteHistoryLimit)
		for i := total - remoteHistoryLimit; i < total; i++ {
			want = append(want, remoteHistoryEntry{
				At:      time.Unix(int64(1700000000+i), 0).UTC().Format(time.RFC3339),
				Command: fmt.Sprintf("cmd-%03d", i),
			})
		}
		if len(got) != len(want) {
			t.Fatalf("entries len = %d, want %d", len(got), len(want))
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("entries first/last = %+v/%+v, want %+v/%+v",
				got[0], got[len(got)-1], want[0], want[len(want)-1])
		}
	})
}
