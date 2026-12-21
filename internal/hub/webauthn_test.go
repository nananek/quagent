package hub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nananek/quagent/internal/paths"
)

const (
	testRPID   = "localhost"
	testOrigin = "http://localhost:9999"
)

// newPasskeyTestServer は base_url から WebAuthn の RP 設定を導出できる hub を作る。
// 認証情報はテストごとの一時ディレクトリに保存する。
func newPasskeyTestServer(t *testing.T, grants RegistrationGrantSource) *Server {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	return New(Config{
		Addr:               "127.0.0.1:0",
		BaseURL:            testOrigin,
		RegistrationGrants: grants,
		Logger:             func(string) {},
	})
}

func newJarClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func postJSON(t *testing.T, c *http.Client, url string, body []byte, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func challengeOf(t *testing.T, body []byte) string {
	t.Helper()
	var v struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("options を読めない: %v (%s)", err, body)
	}
	if v.PublicKey.Challenge == "" {
		t.Fatalf("options に challenge が無い: %s", body)
	}
	return v.PublicKey.Challenge
}

// TestResolveWebAuthnConfig は base_url からの導出と設定による上書きを確かめる。
func TestResolveWebAuthnConfig(t *testing.T) {
	rpid, origins, err := resolveWebAuthnConfig("https://hub.example.com:8443/prefix", WebAuthnConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if rpid != "hub.example.com" {
		t.Errorf("RP ID = %q, want hub.example.com", rpid)
	}
	if len(origins) != 1 || origins[0] != "https://hub.example.com:8443" {
		t.Errorf("Origins = %v, want [https://hub.example.com:8443]", origins)
	}

	// 上書きは base_url より優先される。
	rpid, origins, err = resolveWebAuthnConfig("http://100.64.0.1:8787", WebAuthnConfig{
		RPID:      "hub.example.com",
		RPOrigins: []string{"https://hub.example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rpid != "hub.example.com" || len(origins) != 1 || origins[0] != "https://hub.example.com" {
		t.Errorf("上書きが効いていない: rpid=%q origins=%v", rpid, origins)
	}

	// IP アドレスは RP ID にできないため、導出だけでは設定に失敗する。
	if _, err := newWebAuthn("http://100.64.0.1:8787", WebAuthnConfig{}); err == nil {
		t.Error("IP アドレスの base_url から RP ID を作れてしまった")
	}
	if _, err := newWebAuthn("", WebAuthnConfig{}); err == nil {
		t.Error("空の base_url から WebAuthn を作れてしまった")
	}
}

// TestPasskeyUnavailableWhenMisconfigured は RP 設定を作れない hub が
// パスキーの経路だけを断る (ワンタイム URL は残る) ことを確かめる。
func TestPasskeyUnavailableWhenMisconfigured(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	// newTestServer の base_url は 127.0.0.1 で、RP ID に IP アドレスは使えない。
	s := newTestServer()
	if s.passkey.err == nil {
		t.Fatal("IP アドレスの base_url で WebAuthn が設定できてしまった")
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	c := newJarClient(t)
	resp, _ := postJSON(t, c, ts.URL+"/api/webauthn/login/begin", nil, nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("設定できない hub の login/begin = %d, want 503", resp.StatusCode)
	}
	resp, _ = postJSON(t, c, ts.URL+"/api/webauthn/register/begin", nil, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("グラント無しの register/begin = %d, want 403", resp.StatusCode)
	}
}

// TestLoginBeginWithoutPasskey は認証情報がまだ無いときログインを始められないことを確かめる。
func TestLoginBeginWithoutPasskey(t *testing.T) {
	s := newPasskeyTestServer(t, nil)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	c := newJarClient(t)
	resp, _ := postJSON(t, c, ts.URL+"/api/webauthn/login/begin", nil, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("認証情報なしの login/begin = %d, want 409", resp.StatusCode)
	}
	// 手順を経ていない finish は拒否する。
	resp, _ = postJSON(t, c, ts.URL+"/api/webauthn/login/finish", []byte("{}"), nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("手順なしの login/finish = %d, want 400", resp.StatusCode)
	}
}

// TestRegisterRequiresGrant は登録グラントが無ければ登録を開始できないことを確かめる。
func TestRegisterRequiresGrant(t *testing.T) {
	// 1. 発行実装を差し込んでいない hub (本番の既定) では常に拒否。
	s := newPasskeyTestServer(t, nil)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	c := newJarClient(t)
	resp, _ := postJSON(t, c, ts.URL+"/api/webauthn/register/begin", nil, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("グラント無しの register/begin = %d, want 403", resp.StatusCode)
	}
	for _, ck := range resp.Cookies() {
		if ck.Name == ceremonyCookieName {
			t.Error("拒否したのに登録の一時 Cookie が付いた")
		}
	}

	// 2. 発行実装があっても、グラントを提示しなければ拒否。
	grants := newTestRegistrationGrants()
	s2 := newPasskeyTestServer(t, grants)
	ts2 := httptest.NewServer(s2.routes())
	defer ts2.Close()
	c2 := newJarClient(t)
	for _, header := range []map[string]string{nil, {registrationGrantHeader: "bogus"}} {
		resp, _ := postJSON(t, c2, ts2.URL+"/api/webauthn/register/begin", nil, header)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("無効なグラントの register/begin (header=%v) = %d, want 403", header, resp.StatusCode)
		}
	}

	// 3. 有効なグラントでも、手順を始めていなければ finish は拒否。
	resp, _ = postJSON(t, c2, ts2.URL+"/api/webauthn/register/finish", []byte("{}"), nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("手順なしの register/finish = %d, want 400", resp.StatusCode)
	}
}

// TestPasskeyRegisterAndLogin は登録グラント付きの登録から、パスキーでのログイン、
// ログイン後のセッション一覧・セッション画面・API までを通しで確かめる。
func TestPasskeyRegisterAndLogin(t *testing.T) {
	grants := newTestRegistrationGrants()
	s := newPasskeyTestServer(t, grants)
	sess, err := newSession("r1", "repo-one", "/repo/a", "opencode", "quagent-r1", "/tmp/c.sock")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	auth := newTestAuthenticator(t)
	rc := newJarClient(t)

	// --- 登録 ---
	grant, err := grants.IssueRegistrationGrant()
	if err != nil {
		t.Fatal(err)
	}
	resp, body := postJSON(t, rc, ts.URL+"/api/webauthn/register/begin", nil,
		map[string]string{registrationGrantHeader: grant})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register/begin = %d: %s", resp.StatusCode, body)
	}
	regChallenge := challengeOf(t, body)
	resp, body = postJSON(t, rc, ts.URL+"/api/webauthn/register/finish",
		auth.creationResponse(t, testRPID, testOrigin, regChallenge), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register/finish = %d: %s", resp.StatusCode, body)
	}
	// グラントは一度きり。
	resp, _ = postJSON(t, rc, ts.URL+"/api/webauthn/register/begin", nil,
		map[string]string{registrationGrantHeader: grant})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("使用済みグラントの register/begin = %d, want 403", resp.StatusCode)
	}
	// 認証情報がファイルに保存されている。
	store, err := openCredentialStore(paths.HubCredentials())
	if err != nil {
		t.Fatalf("保存した認証情報を開けない: %v", err)
	}
	saved := store.user().creds
	if len(saved) != 1 {
		t.Fatalf("保存された認証情報の数 = %d, want 1", len(saved))
	}
	if !bytes.Equal(saved[0].ID, auth.credID) || len(saved[0].PublicKey) == 0 {
		t.Errorf("保存された認証情報が認証器と一致しない: %+v", saved[0])
	}

	// --- ログイン (別のクライアント) ---
	lc := newJarClient(t)
	resp, body = postJSON(t, lc, ts.URL+"/api/webauthn/login/begin", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login/begin = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), b64url(auth.credID)) {
		t.Errorf("login/begin に登録済みの認証情報が含まれない: %s", body)
	}
	loginChallenge := challengeOf(t, body)
	resp, body = postJSON(t, lc, ts.URL+"/api/webauthn/login/finish",
		auth.assertionResponse(t, testRPID, testOrigin, loginChallenge), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login/finish = %d: %s", resp.StatusCode, body)
	}
	var hubCookie *http.Cookie
	for _, ck := range resp.Cookies() {
		if ck.Name == cookieName {
			hubCookie = ck
		}
	}
	if hubCookie == nil || hubCookie.Value == "" || !hubCookie.HttpOnly {
		t.Fatalf("ログイン Cookie が発行されていない: %+v", resp.Cookies())
	}

	// ログイン状態でセッション一覧とセッション画面、API に入れる。
	status, page := getBodyStatus(t, lc, ts.URL+"/")
	if status != http.StatusOK {
		t.Fatalf("ログイン後の / = %d: %s", status, page)
	}
	for _, want := range []string{"repo-one", `href="/session/r1"`} {
		if !strings.Contains(page, want) {
			t.Errorf("セッション一覧に %q が無い: %s", want, page)
		}
	}
	status, page = getBodyStatus(t, lc, ts.URL+"/session/r1")
	if status != http.StatusOK {
		t.Fatalf("ログイン後の /session/r1 = %d: %s", status, page)
	}
	for _, want := range []string{`data-session="r1"`, "repo-one"} {
		if !strings.Contains(page, want) {
			t.Errorf("セッション画面に %q が無い: %s", want, page)
		}
	}
	status, page = getBodyStatus(t, lc, ts.URL+"/api/session?session=r1")
	if status != http.StatusOK || !strings.Contains(page, `"name":"repo-one"`) {
		t.Errorf("ログイン後の /api/session = %d: %s", status, page)
	}

	// ログインで更新された sign count が保存されている。
	store, err = openCredentialStore(paths.HubCredentials())
	if err != nil {
		t.Fatal(err)
	}
	if n := store.user().creds[0].Authenticator.SignCount; n != auth.signCount {
		t.Errorf("保存された sign count = %d, want %d", n, auth.signCount)
	}

	// 署名が正しくない応答は拒否する。
	resp, body = postJSON(t, lc, ts.URL+"/api/webauthn/login/begin", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("2 回目の login/begin = %d: %s", resp.StatusCode, body)
	}
	bad := tamperAssertionSignature(t, auth.assertionResponse(t, testRPID, testOrigin, challengeOf(t, body)))
	resp, _ = postJSON(t, lc, ts.URL+"/api/webauthn/login/finish", bad, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("署名が不正な login/finish = %d, want 401", resp.StatusCode)
	}
}

func getBodyStatus(t *testing.T, c *http.Client, url string) (int, string) {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// tamperAssertionSignature は応答 JSON の署名だけを壊す。
func tamperAssertionSignature(t *testing.T, body []byte) []byte {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	resp, ok := v["response"].(map[string]any)
	if !ok {
		t.Fatal("response が無い")
	}
	sig, ok := resp["signature"].(string)
	if !ok || sig == "" {
		t.Fatal("signature が無い")
	}
	raw, err := decodeRawURL(sig)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 0xff
	resp["signature"] = b64url(raw)
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func decodeRawURL(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(s)
}

// TestSessionPageAssets はセッション画面が ID を埋め込み、app.js が WebSocket の
// 接続先にセッション ID を付けることを確かめる。
func TestSessionPageAssets(t *testing.T) {
	html := readAsset(t, "assets/index.html")
	if !strings.Contains(html, `data-session="{{.ID}}"`) {
		t.Error("index.html にセッション ID を埋め込む data-session が無い")
	}
	js := readAsset(t, "assets/app.js")
	for _, want := range []string{"SESSION_QUERY", `"/api/terminal" + SESSION_QUERY`, `"/api/console" + SESSION_QUERY`} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js に %s が無い", want)
		}
	}
	list := readAsset(t, "assets/sessions.html")
	for _, want := range []string{"session-list", "{{.Name}}", "{{.Href}}"} {
		if !strings.Contains(list, want) {
			t.Errorf("sessions.html に %s が無い", want)
		}
	}
	if strings.Contains(list, "<script") || strings.Contains(list, "<style") {
		t.Error("sessions.html にインラインの script/style がある (CSP に反する)")
	}
}
