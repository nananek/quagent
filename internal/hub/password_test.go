package hub

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nananek/quagent/internal/passhash"
)

const (
	testOperatorUsername = "operator"
	testOperatorPassword = "operator-secret-pass"
)

// testOperatorAuth はテスト用に軽いコストで作った Argon2id ハッシュの運用者を返す。
func testOperatorAuth(t *testing.T) OperatorAuth {
	t.Helper()
	hash, err := passhash.HashWithCost(testOperatorPassword, passhash.Cost{MemoryKiB: 8 * 1024, Time: 1, Threads: 1})
	if err != nil {
		t.Fatal(err)
	}
	return OperatorAuth{Username: testOperatorUsername, PasswordHash: hash}
}

// newOperatorTestServer は運用者認証を設定したテスト用 hub を作る。
func newOperatorTestServer(t *testing.T, op OperatorAuth) *Server {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	return New(Config{
		Addr:     "127.0.0.1:0",
		BaseURL:  testOrigin,
		Operator: op,
		Logger:   func(string) {},
	})
}

func passwordLoginBody(t *testing.T, username, password string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]string{"username": username, "password": password})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func loginWithPassword(t *testing.T, c *http.Client, baseURL, username, password string) (*http.Response, []byte) {
	t.Helper()
	return postJSON(t, c, baseURL+passwordLoginPath, passwordLoginBody(t, username, password), nil)
}

// TestPasswordLoginSuccess はパスワードログインが運用者セッションの Cookie を発行し、
// パスキーログインと同じ経路 (セッション一覧・API) に入れることを確かめる。
func TestPasswordLoginSuccess(t *testing.T) {
	s := newOperatorTestServer(t, testOperatorAuth(t))
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	c := newJarClient(t)
	resp, body := loginWithPassword(t, c, ts.URL, testOperatorUsername, testOperatorPassword)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, body)
	}
	var okResp map[string]bool
	if err := json.Unmarshal(body, &okResp); err != nil || !okResp["ok"] {
		t.Errorf("応答が ok ではない: %s", body)
	}
	var cookie *http.Cookie
	for _, ck := range resp.Cookies() {
		if ck.Name == cookieName {
			cookie = ck
		}
	}
	if cookie == nil || cookie.Value == "" || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("運用者セッションの Cookie が発行されていない: %+v", resp.Cookies())
	}
	status, page := getBodyStatus(t, c, ts.URL+"/")
	if status != http.StatusOK || !strings.Contains(page, "alpha") {
		t.Errorf("ログイン後の / = %d: %s", status, page)
	}
	// パスワードログイン直後のセッション一覧からもパスキーを登録できる。
	if !strings.Contains(page, `id="passkey-register"`) {
		t.Errorf("パスワードログイン後の一覧にパスキー登録ボタンが無い: %s", page)
	}
	status, page = getBodyStatus(t, c, ts.URL+"/api/session?session=r1")
	if status != http.StatusOK || !strings.Contains(page, `"name":"alpha"`) {
		t.Errorf("ログイン後の /api/session = %d: %s", status, page)
	}
}

// TestPasswordLoginFailureGeneric はユーザー名違い・パスワード違い・不正な本文で
// 応答が区別されないことを確かめる。
func TestPasswordLoginFailureGeneric(t *testing.T) {
	s := newOperatorTestServer(t, testOperatorAuth(t))
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	var bodies []string
	for _, tc := range []struct {
		name string
		user string
		pass string
		bad  bool
	}{
		{"パスワード違い", testOperatorUsername, "wrong-password", false},
		{"ユーザー名違い", "someone-else", testOperatorPassword, false},
		{"ユーザー名空", "", testOperatorPassword, false},
		{"不正な JSON", "", "", true},
	} {
		c := newJarClient(t)
		var resp *http.Response
		var body []byte
		if tc.bad {
			resp, body = postJSON(t, c, ts.URL+passwordLoginPath, []byte("{"), nil)
		} else {
			resp, body = loginWithPassword(t, c, ts.URL, tc.user, tc.pass)
		}
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401 (%s)", tc.name, resp.StatusCode, body)
		}
		for _, ck := range resp.Cookies() {
			if ck.Name == cookieName {
				t.Errorf("%s: 失敗したのに Cookie が付いた", tc.name)
			}
		}
		bodies = append(bodies, string(body))
	}
	for i := 1; i < len(bodies); i++ {
		if bodies[i] != bodies[0] {
			t.Errorf("失敗応答が区別できる: %q vs %q", bodies[0], bodies[i])
		}
	}
}

// TestPasswordLoginRateLimit は同一送信元 + ユーザー名の連続失敗で拒否され、
// 成功すると連続失敗がリセットされることを確かめる。
func TestPasswordLoginRateLimit(t *testing.T) {
	s := newOperatorTestServer(t, testOperatorAuth(t))
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	c := newJarClient(t)
	for i := 0; i < passwordLoginMaxFails; i++ {
		resp, body := loginWithPassword(t, c, ts.URL, testOperatorUsername, "wrong-password")
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%d 回目の失敗 = %d, want 401: %s", i+1, resp.StatusCode, body)
		}
	}
	// 上限に達した後は正しいパスワードでも拒否する。
	resp, body := loginWithPassword(t, c, ts.URL, testOperatorUsername, testOperatorPassword)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("上限後のログイン = %d, want 429: %s", resp.StatusCode, body)
	}
	for _, ck := range resp.Cookies() {
		if ck.Name == cookieName {
			t.Error("レート制限中に Cookie が付いた")
		}
	}

	// 別の送信元・ユーザー名の鍵は影響を受けない。成功で連続失敗はリセットされる。
	s2 := newOperatorTestServer(t, testOperatorAuth(t))
	ts2 := httptest.NewServer(s2.routes())
	defer ts2.Close()
	c2 := newJarClient(t)
	for i := 0; i < passwordLoginMaxFails-1; i++ {
		resp, _ := loginWithPassword(t, c2, ts2.URL, testOperatorUsername, "wrong-password")
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("失敗の途中 = %d", resp.StatusCode)
		}
	}
	resp, body = loginWithPassword(t, c2, ts2.URL, testOperatorUsername, testOperatorPassword)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("リセット前の成功 = %d: %s", resp.StatusCode, body)
	}
	for i := 0; i < passwordLoginMaxFails-1; i++ {
		resp, _ := loginWithPassword(t, c2, ts2.URL, testOperatorUsername, "wrong-password")
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("成功後の失敗 = %d, want 401", resp.StatusCode)
		}
	}
	resp, body = loginWithPassword(t, c2, ts2.URL, testOperatorUsername, testOperatorPassword)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("成功で連続失敗がリセットされていない: %d: %s", resp.StatusCode, body)
	}
}

// TestPasswordLoginDisabledWithoutHash はハッシュ未設定 (または運用者未設定) では
// パスワードログインの経路自体が閉じていることを確かめる。
func TestPasswordLoginDisabledWithoutHash(t *testing.T) {
	for _, op := range []OperatorAuth{
		{},
		{Username: "alice"},
		{Username: "alice", PasswordHash: "   "},
	} {
		s := newOperatorTestServer(t, op)
		ts := httptest.NewServer(s.routes())
		resp, body := loginWithPassword(t, newJarClient(t), ts.URL, "alice", "whatever")
		ts.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("ハッシュなしのログイン (%+v) = %d, want 404: %s", op, resp.StatusCode, body)
		}
	}
}

// TestLoginPageAssets はログイン画面にユーザー名/パスワードのフォームと
// パスキーログインが併記され、インラインの script/style を使わないことを確かめる。
func TestLoginPageAssets(t *testing.T) {
	s := newOperatorTestServer(t, testOperatorAuth(t))
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	status, page := getBodyStatus(t, newJarClient(t), ts.URL+"/")
	if status != http.StatusUnauthorized {
		t.Fatalf("未ログインの / = %d, want 401", status)
	}
	for _, want := range []string{
		`<form id="password-login"`, `name="username"`, `type="password"`,
		`id="passkey-login"`, "パスキーでログイン", `/assets/login.js`, `/assets/app.css`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("ログイン画面に %q が無い: %s", want, page)
		}
	}
	if strings.Contains(page, "<style") || strings.Contains(page, "<script>") || strings.Contains(page, "<script type") {
		t.Error("ログイン画面にインラインの script/style がある (CSP に反する)")
	}

	js := readAsset(t, "assets/login.js")
	for _, want := range []string{"/api/password/login", "/api/webauthn/login/begin", "/api/webauthn/login/finish"} {
		if !strings.Contains(js, want) {
			t.Errorf("login.js に %s が無い", want)
		}
	}
	css := readAsset(t, "assets/app.css")
	for _, want := range []string{"main.login-main", ".login-panel", ".login-status"} {
		if !strings.Contains(css, want) {
			t.Errorf("app.css にログイン画面の指定 %q が無い", want)
		}
	}

	// ハッシュ未設定ではパスワードフォームを出さず、パスキーだけを案内する。
	s2 := newOperatorTestServer(t, OperatorAuth{})
	ts2 := httptest.NewServer(s2.routes())
	defer ts2.Close()
	_, page = getBodyStatus(t, newJarClient(t), ts2.URL+"/")
	if strings.Contains(page, `id="password-login"`) {
		t.Error("パスワードログイン無効なのにフォームが表示されている")
	}
	if !strings.Contains(page, `id="passkey-login"`) {
		t.Error("パスワードログイン無効の画面にパスキーログインが無い")
	}

	// 資産は許可リストどおり配信される。
	resp, err := http.Get(ts.URL + "/assets/login.js")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "javascript") || len(b) < 100 {
		t.Errorf("/assets/login.js = %d (%s, %d bytes)", resp.StatusCode, resp.Header.Get("Content-Type"), len(b))
	}
}
