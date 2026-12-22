package hub

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestSettingsPageAuthorization は /settings (と別名の /account) が運用者認証を
// 必須にし、未認証とワンタイム URL の端末セッションを拒否することを確かめる。
func TestSettingsPageAuthorization(t *testing.T) {
	s := newPasskeyTestServer(t)
	sess := mustTestSession(t, "r1", "repo-one", "/repo/a", "opencode")
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	// 1. 未認証はログイン画面を 401 で返す。
	for _, path := range []string{"/settings", "/account"} {
		status, page := getBodyStatus(t, newJarClient(t), ts.URL+path)
		if status != http.StatusUnauthorized {
			t.Errorf("未認証の %s = %d, want 401", path, status)
		}
		if !strings.Contains(page, `id="passkey-login"`) {
			t.Errorf("未認証の %s がログイン画面ではない: %s", path, page)
		}
	}

	// 2. ワンタイム URL を交換した端末セッションは運用者ではない。
	lc := newJarClient(t)
	resp, err := lc.Get(ts.URL + "/s/" + sess.secret)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	for _, path := range []string{"/settings", "/account"} {
		status, page := getBodyStatus(t, lc, ts.URL+path)
		if status != http.StatusUnauthorized {
			t.Errorf("端末セッションの %s = %d, want 401", path, status)
		}
		if strings.Contains(page, `data-screen="settings"`) {
			t.Errorf("端末セッションに %s の設定画面が返っている", path)
		}
	}

	// 3. 運用者には設定画面を 200 で返す。/account は同じ画面を返す別名。
	rc := newJarClient(t)
	if resp, body := loginWithPassword(t, rc, ts.URL, testOperatorUsername, testOperatorPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, body)
	}
	for _, path := range []string{"/settings", "/account"} {
		status, page := getBodyStatus(t, rc, ts.URL+path)
		if status != http.StatusOK {
			t.Fatalf("運用者の %s = %d: %s", path, status, page)
		}
		for _, want := range []string{
			`data-screen="settings"`,
			`<section id="passkey-panel"`,
			`<h2 id="passkey-title">パスキー</h2>`,
			`<dialog id="passkey-delete-dialog"`,
			`<section id="mcp-token-panel"`,
			`<h2 id="mcp-token-title">MCP トークン</h2>`,
			`<dialog id="mcp-token-revoke-dialog"`,
			`id="mcp-token-issue"`,
			`id="mcp-token-issued"`,
			`/assets/mcp-tokens.js`,
			`<code>` + testOperatorUsername + `</code>`,
		} {
			if !strings.Contains(page, want) {
				t.Errorf("運用者の %s に %s が無い: %s", path, want, page)
			}
		}
	}

	// 4. GET 以外は 405。
	if status, _ := getBodyStatus(t, rc, ts.URL+"/settings"); status != http.StatusOK {
		t.Errorf("GET /settings = %d, want 200", status)
	}
	resp, _ = postJSON(t, rc, ts.URL+"/settings", nil, nil)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /settings = %d, want 405", resp.StatusCode)
	}
}

// TestSettingsNavLinks は共通ヘッダのナビゲーションがログイン後の各画面から設定
// 画面へのリンクを持ち、旧アカウント画面へのリンクを残していないことを確かめる。
func TestSettingsNavLinks(t *testing.T) {
	for _, name := range []string{
		"assets/index.html",
		"assets/sessions.html",
		"assets/session_detail.html",
		"assets/settings.html",
	} {
		html := readAsset(t, name)
		if !strings.Contains(html, `href="/settings"`) {
			t.Errorf("%s に設定へのリンクが無い", name)
		}
		if !strings.Contains(html, ">設定</a>") {
			t.Errorf("%s に設定リンクの文言が無い", name)
		}
		if strings.Contains(html, `href="/account"`) {
			t.Errorf("%s に旧アカウント画面へのリンクが残っている", name)
		}
	}
	settings := readAsset(t, "assets/settings.html")
	if !strings.Contains(settings, `href="/settings" class="active" aria-current="page"`) {
		t.Error("settings.html の設定リンクが現在位置を示していない")
	}
}
