package hub

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/paths"
	"github.com/nananek/quagent/internal/remote"
)

// getWithCookie は指定した Cookie トークンで GET し、状態と本文を返す。
func getWithCookie(t *testing.T, method, rawURL, tok string) (int, string, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tok != "" {
		req.AddCookie(&http.Cookie{Name: cookieName, Value: tok})
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func decodeJSONMap(t *testing.T, body string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("JSON を読めない: %v: %s", err, body)
	}
	return m
}

// TestSessionOperationPageStructuredAndAuth は構造化されたセッション操作画面が
// 運用者と自セッションの端末だけに開け、メタデータ・操作・端末・承認の各
// セクションを持つことを確かめる。
func TestSessionOperationPageStructuredAndAuth(t *testing.T) {
	s := newTestServer()
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	other := mustTestSession(t, "r2", "beta", "/repo/b", "codex")
	for _, s0 := range []*Session{sess, other} {
		if err := s.reg.add(s0); err != nil {
			t.Fatal(err)
		}
	}
	opTok, err := s.newLoginToken()
	if err != nil {
		t.Fatal(err)
	}
	sessTok, ok := sess.Exchange(sess.secret)
	if !ok {
		t.Fatal("交換に失敗した")
	}
	otherTok, ok := other.Exchange(other.secret)
	if !ok {
		t.Fatal("交換に失敗した")
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	if code, _, _ := getWithCookie(t, http.MethodGet, ts.URL+"/sessions/r1", ""); code != http.StatusUnauthorized {
		t.Errorf("未認証の操作画面 = %d, want 401", code)
	}
	if code, _, _ := getWithCookie(t, http.MethodGet, ts.URL+"/sessions/r1", otherTok); code != http.StatusUnauthorized {
		t.Errorf("別セッション Cookie の操作画面 = %d, want 401", code)
	}
	code, body, _ := getWithCookie(t, http.MethodGet, ts.URL+"/sessions/r1", opTok)
	if code != http.StatusOK {
		t.Fatalf("運用者の操作画面 = %d: %s", code, body)
	}
	for _, want := range []string{
		`data-screen="detail"`, `data-session="r1"`,
		`id="detail-fields"`, `id="session-details-open"`, `id="session-terminate"`,
		`id="confirm-dialog"`, `id="confirm-dialog-cancel"`, `id="confirm-dialog-confirm"`,
		`id="terminal"`, `/assets/xterm.js`, `id="approvals"`, `class="hub-brand"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("操作画面に %q が無い: %s", want, body)
		}
	}
	if code, body, _ := getWithCookie(t, http.MethodGet, ts.URL+"/sessions/r1", sessTok); code != http.StatusOK {
		t.Errorf("自セッション Cookie の操作画面 = %d: %s", code, body)
	}
	// ワンタイム URL を交換した端末の "/" も構造化された操作画面になる。
	code, body, _ = getWithCookie(t, http.MethodGet, ts.URL+"/", sessTok)
	if code != http.StatusOK || !strings.Contains(body, `id="detail-fields"`) {
		t.Errorf("交換後の / が操作画面でない: %d %s", code, body)
	}
	// 起動ログ画面は運用者だけが開ける (古い run でログが無くてもページは出る)。
	if code, _, _ := getWithCookie(t, http.MethodGet, ts.URL+"/sessions/r1/startup", sessTok); code != http.StatusUnauthorized {
		t.Errorf("端末セッションの起動ログ画面 = %d, want 401", code)
	}
	code, body, _ = getWithCookie(t, http.MethodGet, ts.URL+"/sessions/r1/startup", opTok)
	if code != http.StatusOK {
		t.Fatalf("運用者の起動ログ画面 = %d: %s", code, body)
	}
	for _, want := range []string{`data-screen="startup"`, `id="startup-panel"`, `id="startup-log"`, `id="startup-copy"`} {
		if !strings.Contains(body, want) {
			t.Errorf("起動ログ画面に %q が無い: %s", want, body)
		}
	}
}

// TestSessionOperationRemoteLoginStructured は remote login のセッション
// (agent=none) で xterm を強制せず、承認パネルと構造化された接続情報
// (既存の remote.json) を出すことを確かめる。remote.json が無い run でも
// 画面は壊れない。
func TestSessionOperationRemoteLoginStructured(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	work := filepath.Join(paths.RunsDir(), "remote-run")
	console := filepath.Join(work, "console.sock")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteInfo(remote.InfoPath(work), remote.Info{
		Hostname: "quagent-test", DNSName: "quagent-test.tailnet.ts.net",
		IPs: []string{"100.64.0.1"}, SSHUser: "agent",
		SSHCommand: "ssh agent@quagent-test.tailnet.ts.net", SSHPort: 22,
	}); err != nil {
		t.Fatal(err)
	}
	s := newTestServer()
	sess, err := newSession("remote-run", "remote-repo", "/repo/r", "none", "quagent-remote-run", console)
	if err != nil {
		t.Fatal(err)
	}
	sess.Remote = true
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	old := mustTestSession(t, "old-remote", "old", "/repo/old", "none")
	old.Remote = true
	old.Console = "/tmp/not-under-runs/console.sock"
	if err := s.reg.add(old); err != nil {
		t.Fatal(err)
	}
	opTok, err := s.newLoginToken()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	code, body, _ := getWithCookie(t, http.MethodGet, ts.URL+"/sessions/remote-run", opTok)
	if code != http.StatusOK {
		t.Fatalf("remote agent の操作画面 = %d: %s", code, body)
	}
	for _, want := range []string{
		`id="history-card"`, `id="subnav-repo"`, `class="sub-nav"`, `id="approvals"`,
		`id="session-terminate"`, `id="confirm-dialog"`, `id="confirm-dialog-confirm"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("remote agent の操作画面に %q が無い: %s", want, body)
		}
	}
	if strings.Contains(body, `id="terminal"`) || strings.Contains(body, "/assets/xterm.js") {
		t.Errorf("remote agent に xterm を強制している: %s", body)
	}

	code, body, _ = getWithCookie(t, http.MethodGet, ts.URL+"/api/sessions/remote-run", opTok)
	if code != http.StatusOK {
		t.Fatalf("remote agent の詳細 API = %d: %s", code, body)
	}
	m := decodeJSONMap(t, body)
	if m["remote_hostname"] != "quagent-test" || m["remote_dns"] != "quagent-test.tailnet.ts.net" ||
		m["remote_ips"] != "100.64.0.1" || m["remote_ssh"] != "ssh agent@quagent-test.tailnet.ts.net" {
		t.Errorf("remote 接続情報が API に出ていない: %v", m)
	}

	// remote.json が無い古い run でもエラーにせず、接続情報の項目を空のまま返す。
	code, body, _ = getWithCookie(t, http.MethodGet, ts.URL+"/api/sessions/old-remote", opTok)
	if code != http.StatusOK {
		t.Fatalf("remote.json の無い詳細 API = %d: %s", code, body)
	}
	m = decodeJSONMap(t, body)
	if _, ok := m["remote_ssh"]; ok {
		t.Errorf("remote.json が無いのに接続情報が入っている: %v", m)
	}
	if code, body, _ := getWithCookie(t, http.MethodGet, ts.URL+"/sessions/old-remote", opTok); code != http.StatusOK {
		t.Errorf("remote.json の無い操作画面 = %d: %s", code, body)
	}
}

// TestStartupLogAPIAndStates は起動ログ API の認証・GET 限定・状態遷移と、
// 失敗後もログ全文が読めることを確かめる。
func TestStartupLogAPIAndStates(t *testing.T) {
	s := newTestServer()
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	if err := s.reg.add(sess); err != nil {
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
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	if code, _, _ := getWithCookie(t, http.MethodGet, ts.URL+"/api/startup/s1", ""); code != http.StatusUnauthorized {
		t.Errorf("未認証の起動ログ API = %d, want 401", code)
	}
	if code, _, _ := getWithCookie(t, http.MethodGet, ts.URL+"/api/startup/s1", sessTok); code != http.StatusUnauthorized {
		t.Errorf("端末セッションの起動ログ API = %d, want 401", code)
	}
	code, _, hdr := getWithCookie(t, http.MethodPost, ts.URL+"/api/startup/s1", opTok)
	if code != http.StatusMethodNotAllowed || !strings.Contains(hdr.Get("Allow"), "GET") {
		t.Errorf("POST の起動ログ API = %d (Allow=%q), want 405 GET", code, hdr.Get("Allow"))
	}

	// ログの無い ID はエラーにせず unavailable を返す。
	code, body, _ := getWithCookie(t, http.MethodGet, ts.URL+"/api/startup/missing", opTok)
	if code != http.StatusOK {
		t.Fatalf("ログなしの起動ログ API = %d: %s", code, body)
	}
	if got := decodeJSONMap(t, body); got["state"] != StartupStateUnavailable || got["log"] != "" {
		t.Errorf("ログなしの応答: %v", got)
	}

	s.BeginStartupLog("s1", "repo-one")
	s.AppendStartupLog("s1", []byte("line1\n"))
	s.AppendStartupLog("s1", []byte("line2\n"))
	code, body, _ = getWithCookie(t, http.MethodGet, ts.URL+"/api/startup/s1", opTok)
	if code != http.StatusOK {
		t.Fatalf("起動中の起動ログ API = %d: %s", code, body)
	}
	m := decodeJSONMap(t, body)
	if m["state"] != StartupStateStarting || m["name"] != "repo-one" || m["log"] != "line1\nline2\n" {
		t.Errorf("起動中の応答: %v", m)
	}

	// 失敗してもログは消さず、失敗状態と理由を返す。
	s.FailStartupLog("s1", "spawn failed: boom")
	code, body, _ = getWithCookie(t, http.MethodGet, ts.URL+"/api/startup/s1", opTok)
	if code != http.StatusOK {
		t.Fatalf("失敗後の起動ログ API = %d: %s", code, body)
	}
	m = decodeJSONMap(t, body)
	if m["state"] != StartupStateFailed || m["error"] != "spawn failed: boom" || m["log"] != "line1\nline2\n" {
		t.Errorf("失敗後の応答: %v", m)
	}

	// 成功の記録は running になる。
	s.BeginStartupLog("s2", "repo-two")
	s.AppendStartupLog("s2", []byte("ok\n"))
	s.FinishStartupLog("s2")
	code, body, _ = getWithCookie(t, http.MethodGet, ts.URL+"/api/startup/s2", opTok)
	if code != http.StatusOK {
		t.Fatalf("成功後の起動ログ API = %d: %s", code, body)
	}
	if got := decodeJSONMap(t, body); got["state"] != StartupStateRunning || got["log"] != "ok\n" {
		t.Errorf("成功後の応答: %v", got)
	}
}

// TestStartupLogTransitionsOnRegister は hub が記録した起動ログが、run の登録で
// running に遷移し、操作画面への URL を返すことを確かめる (成功時のフォーク元)。
func TestStartupLogTransitionsOnRegister(t *testing.T) {
	console := testConsolePath(t, "s3")
	sock := filepath.Join(t.TempDir(), "hub.sock")
	s := newTestServer()
	ln, err := s.listenRegister(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	s.BeginStartupLog("s3", "launch-repo")
	s.AppendStartupLog("s3", []byte("booting\n"))
	reg, err := Register(sock, Request{
		ID: "s3", Name: "launch-repo", Repo: "/repo/s", Agent: "opencode",
		Session: "quagent-s3", Console: console, Version: ProtocolVersion,
	}, 2*time.Second)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	defer reg.Close()

	opTok, err := s.newLoginToken()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	code, body, _ := getWithCookie(t, http.MethodGet, ts.URL+"/api/startup/s3", opTok)
	if code != http.StatusOK {
		t.Fatalf("登録後の起動ログ API = %d: %s", code, body)
	}
	m := decodeJSONMap(t, body)
	if m["state"] != StartupStateRunning || m["session_exists"] != true ||
		m["session_url"] != "/sessions/s3" || !strings.Contains(m["log"].(string), "booting") {
		t.Errorf("登録後の応答: %v", m)
	}
}

// TestStartupPageOldRunWithoutLog は起動ログの無い古い run でも、起動ログ画面と
// API がエラーにならず「ログなし」を返すことを確かめる。
func TestStartupPageOldRunWithoutLog(t *testing.T) {
	s := newTestServer()
	if err := s.reg.add(mustTestSession(t, "old", "alpha", "/repo/a", "opencode")); err != nil {
		t.Fatal(err)
	}
	opTok, err := s.newLoginToken()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	code, body, _ := getWithCookie(t, http.MethodGet, ts.URL+"/sessions/old/startup", opTok)
	if code != http.StatusOK || !strings.Contains(body, `id="startup-panel"`) {
		t.Errorf("古い run の起動ログ画面 = %d: %s", code, body)
	}
	code, body, _ = getWithCookie(t, http.MethodGet, ts.URL+"/api/startup/old", opTok)
	if code != http.StatusOK {
		t.Fatalf("古い run の起動ログ API = %d: %s", code, body)
	}
	m := decodeJSONMap(t, body)
	if m["state"] != StartupStateUnavailable || m["log"] != "" || m["session_exists"] != true {
		t.Errorf("古い run の起動ログ応答: %v", m)
	}
	if code, _, _ := getWithCookie(t, http.MethodGet, ts.URL+"/api/startup/", opTok); code != http.StatusNotFound {
		t.Errorf("ID の無い起動ログ API = %d, want 404", code)
	}
}

// TestStartupLogSSEStreamsUpdates は起動ログが SSE で初期状態・追記・完了を
// 順に流し、terminal 状態を送ったら閉じることを確かめる。
func TestStartupLogSSEStreamsUpdates(t *testing.T) {
	s := newTestServer()
	s.BeginStartupLog("launch-sse", "repo")
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	// 未認証は開けない。
	if status, _, _ := getWithCookie(t, http.MethodGet, ts.URL+"/api/startup/launch-sse/events", ""); status != http.StatusUnauthorized {
		t.Errorf("未認証の SSE = %d, want 401", status)
	}

	opTok, err := s.newLoginToken()
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/startup/launch-sse/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: cookieName, Value: opTok})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("SSE 応答 = %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	type result struct {
		info startupInfo
		err  error
	}
	events := make(chan result, 8)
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
			var info startupInfo
			if err := json.Unmarshal([]byte(data), &info); err != nil {
				events <- result{err: err}
				close(events)
				return
			}
			events <- result{info: info}
		}
	}()
	next := func() startupInfo {
		t.Helper()
		select {
		case r, ok := <-events:
			if !ok {
				t.Fatal("SSE が閉じた")
			}
			if r.err != nil {
				t.Fatalf("SSE を読めない: %v", r.err)
			}
			return r.info
		case <-time.After(3 * time.Second):
			t.Fatal("SSE の更新が届かない")
		}
		return startupInfo{}
	}

	if info := next(); info.ID != "launch-sse" || info.State != StartupStateStarting {
		t.Fatalf("初回イベント = %+v", info)
	}
	s.AppendStartupLog("launch-sse", []byte("booting\n"))
	if info := next(); info.State != StartupStateStarting || !strings.Contains(info.Log, "booting") {
		t.Fatalf("追記イベント = %+v", info)
	}
	s.FinishStartupLog("launch-sse")
	if info := next(); info.State != StartupStateRunning {
		t.Fatalf("完了イベント = %+v", info)
	}
	select {
	case r, ok := <-events:
		if ok && r.err == nil {
			t.Fatalf("terminal 後もイベントが来た: %+v", r.info)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("terminal 後に SSE が閉じない")
	}
}

// TestSessionEndReturnsToSessionList は終了や切断でセッションが消えたとき、
// 画面に留まって再接続を繰り返さずセッション一覧へ戻すことを確かめる。
func TestSessionEndReturnsToSessionList(t *testing.T) {
	js := readAsset(t, "assets/app.js")
	for _, want := range []string{
		"function leaveToSessionList() {",
		`location.replace("/");`,
		"function currentSessionID() {",
		"async function waitAndLeaveToSessionList(id) {",
		"waitAndLeaveToSessionList(sessionID);",
		"if (!aliveTimer) aliveTimer = setInterval(checkAlive, 3000);",
		"leaveToSessionList();",
		`if (ev && ev.code === 1000) {`,
		`showTerminalNotice("セッションが終了しました。セッション一覧へ戻ります…", false);`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js に %q が無い", want)
		}
	}
	detail := extractJSFunction(t, js, "initSessionDetail")
	pollStart := strings.Index(detail, "pollTimer = setInterval(async () => {")
	if pollStart < 0 {
		t.Fatal("終了後ポーリングが無い")
	}
	open := strings.Index(detail[pollStart:], "{") + pollStart
	closePos := matchJSBrace(detail, open)
	if closePos < 0 {
		t.Fatal("終了後ポーリングの終端が無い")
	}
	callback := detail[pollStart : closePos+1]
	gone := jsBraceBlock(t, callback, `if (result === "gone") {`)
	if !strings.Contains(gone, "leaveToSessionList();") {
		t.Error("終了を検知したポーリングがセッション一覧へ戻さない")
	}
}

// TestTerminalLeaseOneBrowserSession は端末を保持できるブラウザセッションが
// 1 つに限られ、別の保持者は拒否されることを確かめる。同じブラウザの複数タブは
// 同じ保持者なので許可され、参照が 0 になると解放される。
func TestTerminalLeaseOneBrowserSession(t *testing.T) {
	s := newTestServer()
	if !s.acquireTerminal("r1", "cookie-a") {
		t.Fatal("最初の保持者が拒否された")
	}
	if s.acquireTerminal("r1", "cookie-b") {
		t.Fatal("別のブラウザセッションが端末を保持できてしまう")
	}
	if !s.acquireTerminal("r1", "cookie-a") {
		t.Fatal("同じ保持者の 2 つ目の接続が拒否された")
	}
	if got := s.terminalHolder("r1"); got != "cookie-a" {
		t.Errorf("保持者 = %q, want cookie-a", got)
	}
	s.releaseTerminal("r1", "cookie-a")
	if got := s.terminalHolder("r1"); got != "cookie-a" {
		t.Errorf("タブが残っているのに解放された: %q", got)
	}
	s.releaseTerminal("r1", "cookie-a")
	if got := s.terminalHolder("r1"); got != "" {
		t.Errorf("全て解放したのに保持者が残る: %q", got)
	}
	if !s.acquireTerminal("r1", "cookie-b") {
		t.Fatal("解放後に別の保持者が取得できない")
	}
	s.releaseTerminal("r1", "cookie-b")
	// 別セッションは独立して保持できる。
	if !s.acquireTerminal("r2", "cookie-b") || !s.acquireTerminal("r1", "cookie-a") {
		t.Fatal("別セッションの保持が干渉した")
	}
}

// TestStructuredUIAssets は構造化画面と起動ログ画面の資産が CSP に反する
// インラインコードを持たず、必要な要素と JS の分岐を持つことを確かめる。
func TestStructuredUIAssets(t *testing.T) {
	detail := readAsset(t, "assets/session_detail.html")
	// detail-fields は共通 partial へ移ったため、存在は dialog_fields_test.go の描画検査で確認する。
	for _, want := range []string{
		`id="session-details-open"`, `id="session-terminate"`,
		`id="terminal"`, `id="history-card"`, `id="approvals"`,
		`id="history-dialog"`, `id="history-dialog-lines"`, `{{if eq .Remote "true"}}`,
		"/assets/xterm.js", "/assets/app.js",
	} {
		if !strings.Contains(detail, want) {
			t.Errorf("session_detail.html に %q が無い", want)
		}
	}
	startup := readAsset(t, "assets/startup.html")
	for _, want := range []string{
		`data-screen="startup"`, `id="startup-panel"`, `id="startup-heading"`,
		`id="startup-log"`, `id="startup-copy"`, `id="startup-open-session"`,
	} {
		if !strings.Contains(startup, want) {
			t.Errorf("startup.html に %q が無い", want)
		}
	}
	for name, html := range map[string]string{"session_detail.html": detail, "startup.html": startup, "index.html": readAsset(t, "assets/index.html")} {
		if strings.Contains(html, "<script>") || strings.Contains(html, "<script type") || strings.Contains(html, "<style") {
			t.Errorf("%s にインラインの script/style がある", name)
		}
	}
	index := readAsset(t, "assets/index.html")
	// detail-fields と各項目、remote-fields は共通 partial へ移ったため、
	// 存在は dialog_fields_test.go の描画検査で確認する。
	for _, want := range []string{
		`id="session-details-open"`, `id="session-details-dialog"`,
		`href="/sessions/{{.ID}}/startup"`,
		`id="session-terminate"`, `aria-haspopup="dialog"`,
	} {
		if !strings.Contains(index, want) {
			t.Errorf("index.html に %q が無い", want)
		}
	}
	js := readAsset(t, "assets/app.js")
	for _, want := range []string{
		`"/api/startup/"`, "location.replace(", "起動に失敗しました",
		"ev.code === 4001", "startApprovalsOnce", "startTerminalComponent",
		`getElementById("session-details-dialog")`,
		`getElementById("session-details-open")`, "dialog.showModal()",
		"ui.confirm({",
		`"/api/sessions/" + encodeURIComponent(job.id) + "/terminate"`,
		"job.onSuccess(result.value, job.id);",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js に %q が無い", want)
		}
	}
	hubUI := readAsset(t, "assets/hub-ui.js")
	for _, want := range []string{
		"function confirmDialog(options)",
		"if (!state || state.busy) return;",
		"setConfirmButtonsDisabled(true);",
		`document.getElementById("confirm-dialog-status")`,
		`else dialog.removeAttribute("open");`,
	} {
		if !strings.Contains(hubUI, want) {
			t.Errorf("hub-ui.js に %q が無い", want)
		}
	}
	// 終了の確認はブラウザの confirm/alert ではなく、共有の確認モーダル
	// (ui.confirm) だけで行う。キャンセルと Esc は要求を送らない。
	start := strings.Index(js, "// --- セッション詳細と終了操作 ---")
	end := strings.Index(js, "// --- 起動ログ ---")
	if start < 0 || end <= start {
		t.Fatal("app.js にセッション詳細と終了操作の区間が無い")
	}
	terminateJS := js[start:end]
	for _, banned := range []string{"confirmTerminate", "window.confirm(", "window.alert(", "window.prompt(", "innerHTML"} {
		if strings.Contains(terminateJS, banned) {
			t.Errorf("終了操作・詳細の JS に %q が残っている", banned)
		}
	}
	if !strings.Contains(terminateJS, "textContent") {
		t.Error("詳細・終了の表示に textContent を使っていない")
	}
}

// TestTerminalPageHasDetailsPanelAndTerminateButton は端末画面 (/session/<ID>)
// に詳細を開くボタンと詳細ダイアログ、終了ボタンと確認モーダルがあり、
// 詳細の項目がすべて揃っていることを運用者と自セッションの両方で確かめる。
func TestTerminalPageHasDetailsPanelAndTerminateButton(t *testing.T) {
	s := newTestServer()
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	if err := s.reg.add(sess); err != nil {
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
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	for _, tc := range []struct{ name, tok string }{{"運用者", opTok}, {"自セッション", sessTok}} {
		code, body, _ := getWithCookie(t, http.MethodGet, ts.URL+"/session/r1", tc.tok)
		if code != http.StatusOK {
			t.Fatalf("%sの端末画面 = %d: %s", tc.name, code, body)
		}
		for _, want := range []string{
			`data-screen="terminal"`, `data-session="r1"`, `class="hub-brand"`, `class="sub-nav"`,
			`id="session-details-open"`, `id="session-details-dialog"`,
			`id="detail-loading"`, `id="detail-error"`, `id="detail-retry"`,
			`id="detail-fields"`, `id="detail-name"`, `id="detail-state"`,
			`id="detail-repo"`, `id="detail-agent"`, `id="detail-started"`,
			`id="detail-run-id"`, `id="detail-version"`, `id="remote-fields"`,
			`href="/sessions/r1/startup"`, `id="session-details-close"`,
			`id="session-terminate"`, `data-terminate="r1"`, `data-name="alpha"`,
			`id="confirm-dialog"`, `id="confirm-dialog-message"`,
			`id="confirm-dialog-cancel"`, `id="confirm-dialog-confirm"`, `aria-haspopup="dialog"`,
			`id="terminal"`, `/assets/xterm.js`, `id="approvals"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%sの端末画面に %q が無い: %s", tc.name, want, body)
			}
		}
		if strings.Contains(body, `href="/session/r1/detail"`) || strings.Contains(body, ">詳細</a>") {
			t.Errorf("%sの端末画面に旧詳細画面へのリンクが残っている: %s", tc.name, body)
		}
	}
}

// TestSessionListLinksToTerminalAndUsesModal は一覧から「詳細」リンクを外し、
// 行リンクが端末画面 (remote agent は構造化された操作画面) を指し、終了の
// 確認モーダルを持つことを確かめる。
func TestSessionListLinksToTerminalAndUsesModal(t *testing.T) {
	s := newTestServer()
	for _, sess := range []*Session{
		mustTestSession(t, "r1", "alpha", "/repo/a", "opencode"),
		mustTestSession(t, "r2", "remote-one", "/repo/r", "none"),
	} {
		if err := s.reg.add(sess); err != nil {
			t.Fatal(err)
		}
	}
	opTok, err := s.newLoginToken()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	code, body, _ := getWithCookie(t, http.MethodGet, ts.URL+"/", opTok)
	if code != http.StatusOK {
		t.Fatalf("一覧 = %d: %s", code, body)
	}
	for _, want := range []string{
		`href="/session/r1"`, `href="/sessions/r2"`,
		`data-terminate="r1"`, `data-terminate="r2"`,
		`id="confirm-dialog"`, `id="confirm-dialog-cancel"`, `id="confirm-dialog-confirm"`,
		`id="launch-open"`, `id="launch-dialog"`, `id="launch-urls"`,
		`id="launch-agent"`, `id="launch-submit"`, `id="launch-cancel"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("一覧に %q が無い: %s", want, body)
		}
	}
	if strings.Contains(body, "/detail") || strings.Contains(body, ">詳細<") {
		t.Errorf("一覧に旧詳細画面へのリンクが残っている: %s", body)
	}
}

// TestLegacySessionDetailRedirects は旧 /session/<ID>/detail が認証を保ったまま
// 端末画面 (remote agent は構造化された操作画面) へ転送されることを確かめる。
func TestLegacySessionDetailRedirects(t *testing.T) {
	s := newTestServer()
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	remote := mustTestSession(t, "r2", "remote-one", "/repo/r", "none")
	remote.Remote = true
	other := mustTestSession(t, "r3", "beta", "/repo/b", "codex")
	for _, s0 := range []*Session{sess, remote, other} {
		if err := s.reg.add(s0); err != nil {
			t.Fatal(err)
		}
	}
	opTok, err := s.newLoginToken()
	if err != nil {
		t.Fatal(err)
	}
	sessTok, ok := sess.Exchange(sess.secret)
	if !ok {
		t.Fatal("交換に失敗した")
	}
	otherTok, ok := other.Exchange(other.secret)
	if !ok {
		t.Fatal("交換に失敗した")
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	get := func(path, tok string) (int, string) {
		req, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tok != "" {
			req.AddCookie(&http.Cookie{Name: cookieName, Value: tok})
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("Location")
	}
	if code, _ := get("/session/r1/detail", ""); code != http.StatusUnauthorized {
		t.Errorf("未認証の旧詳細 = %d, want 401", code)
	}
	if code, loc := get("/session/r1/detail", otherTok); code != http.StatusUnauthorized {
		t.Errorf("別セッション Cookie の旧詳細 = %d (Location=%q), want 401", code, loc)
	}
	for _, tc := range []struct{ path, tok, want string }{
		{"/session/r1/detail", opTok, "/session/r1"},
		{"/session/r1/detail", sessTok, "/session/r1"},
		{"/session/r2/detail", opTok, "/sessions/r2"},
	} {
		code, loc := get(tc.path, tc.tok)
		if code != http.StatusFound || loc != tc.want {
			t.Errorf("%s = %d Location=%q, want 302 %q", tc.path, code, loc, tc.want)
		}
	}
}
