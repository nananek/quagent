package hub

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/paths"
)

// TestMCPTokenStoreRoundtrip は発行・認証・失効と保存ファイルの扱いを確かめる。
func TestMCPTokenStoreRoundtrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hub-mcp-tokens.json")
	store, err := openMCPTokenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if list := store.list(); len(list) != 0 {
		t.Fatalf("空のストアの一覧 = %+v, want 空", list)
	}

	token, info, err := store.issue("  開発用 PC\n")
	if err != nil {
		t.Fatalf("発行できない: %v", err)
	}
	if !strings.HasPrefix(token, mcpTokenPrefix) {
		t.Errorf("トークンの接頭辞が無い: %q", token)
	}
	if info.Name != "開発用 PC" {
		t.Errorf("名前 = %q, want 開発用 PC", info.Name)
	}
	if info.Prefix != tokenDisplayPrefix(token) || !strings.HasPrefix(token, info.Prefix) {
		t.Errorf("表示用接頭辞 = %q, token = %q", info.Prefix, token)
	}
	if info.CreatedAt.IsZero() || info.LastUsedAt != nil {
		t.Errorf("発行直後の日時: created=%v last_used=%v", info.CreatedAt, info.LastUsedAt)
	}
	if b, err := hex.DecodeString(info.ID); err != nil || len(b) != mcpTokenIDBytes {
		t.Errorf("ID が 16 バイトの 16 進でない: %q", info.ID)
	}

	// 保存ファイルの権限と内容: 平文は置かず、SHA-256 とメタデータだけ。
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Errorf("保存ファイルの権限 = %04o, want 0600", perm)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(token)) {
		t.Error("保存ファイルに平文トークンが含まれている")
	}
	secretPart := strings.TrimPrefix(token, mcpTokenPrefix)
	if bytes.Contains(raw, []byte(secretPart)) {
		t.Error("保存ファイルにトークンの乱数部分が含まれている")
	}
	if !bytes.Contains(raw, []byte(hashMCPToken(token))) {
		t.Error("保存ファイルにトークンの SHA-256 が無い")
	}

	// 正しいトークンで認証でき、最終使用日時が更新される。
	got, ok := store.authenticate(token)
	if !ok {
		t.Fatal("正しいトークンで認証できない")
	}
	if got.ID != info.ID || got.LastUsedAt == nil {
		t.Errorf("認証結果 = %+v", got)
	}
	if time.Since(*got.LastUsedAt) > time.Minute {
		t.Errorf("最終使用日時が現在時刻から離れている: %v", got.LastUsedAt)
	}
	for _, wrong := range []string{token + "x", "quagent-mcp-wrong", "", token[len(mcpTokenPrefix):]} {
		if _, ok := store.authenticate(wrong); ok {
			t.Errorf("誤ったトークン %q で認証できた", wrong)
		}
	}

	// 一覧はハッシュも平文も含まない。
	list := store.list()
	if len(list) != 1 {
		t.Fatalf("一覧の件数 = %d, want 1", len(list))
	}
	listJSON, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	for _, unwanted := range []string{"hash", token, secretPart, hashMCPToken(token)} {
		if bytes.Contains(listJSON, []byte(unwanted)) {
			t.Errorf("一覧の JSON に %q が含まれている: %s", unwanted, listJSON)
		}
	}

	// 開き直しても認証でき、最終使用日時が残っている。
	reopened, err := openMCPTokenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	got, ok = reopened.authenticate(token)
	if !ok {
		t.Fatal("開き直したストアで認証できない")
	}
	if got.ID != info.ID || got.LastUsedAt == nil {
		t.Errorf("開き直したストアの認証結果 = %+v", got)
	}

	// 失効すると認証できなくなり、一覧からも消える。
	if err := reopened.revoke(info.ID); err != nil {
		t.Fatalf("失効できない: %v", err)
	}
	if _, ok := reopened.authenticate(token); ok {
		t.Error("失効したトークンで認証できた")
	}
	if list := reopened.list(); len(list) != 0 {
		t.Errorf("失効後の一覧 = %+v, want 空", list)
	}
	if err := reopened.revoke(info.ID); !errors.Is(err, errMCPTokenAbsent) {
		t.Errorf("失効済みの ID の失効 = %v, want errMCPTokenAbsent", err)
	}
}

// TestMCPTokenNameValidation は名前の正規化と上限を確かめる。
func TestMCPTokenNameValidation(t *testing.T) {
	dir := t.TempDir()
	store, err := openMCPTokenStore(filepath.Join(dir, "hub-mcp-tokens.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		want error
	}{
		{"", errMCPTokenNameEmpty},
		{" \t\n", errMCPTokenNameEmpty},
		{strings.Repeat("あ", maxMCPTokenNameRunes+1), errMCPTokenNameLong},
	} {
		if _, _, err := store.issue(tc.name); !errors.Is(err, tc.want) {
			t.Errorf("issue(%q) = %v, want %v", tc.name, err, tc.want)
		}
	}
}

// TestMCPTokenStoreRejectsWidePermissions は保存ファイルの権限が広いと
// 読み込みを拒否することを確かめる。
func TestMCPTokenStoreRejectsWidePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub-mcp-tokens.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"tokens":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := openMCPTokenStore(path); err == nil {
		t.Fatal("権限 0644 の MCP トークンファイルを読み込めてしまった")
	}
}

// TestMCPTokenAPIAuthorization は MCP トークン管理 API が運用者セッションを
// 必須にし、未認証やワンタイム URL の端末セッションでは使えないことを確かめる。
func TestMCPTokenAPIAuthorization(t *testing.T) {
	s := newPasskeyTestServer(t)
	sess := mustTestSession(t, "r1", "repo-one", "/repo/a", "opencode")
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	check := func(label string, c *http.Client) {
		t.Helper()
		if status, _ := getBodyStatus(t, c, ts.URL+"/api/mcp-tokens"); status != http.StatusUnauthorized {
			t.Errorf("%s の一覧 = %d, want 401", label, status)
		}
		resp, _ := postJSON(t, c, ts.URL+"/api/mcp-tokens", []byte(`{"name":"x"}`), nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s の発行 = %d, want 401", label, resp.StatusCode)
		}
		resp, _ = postJSON(t, c, ts.URL+"/api/mcp-tokens/revoke", []byte(`{"id":"x"}`), nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s の失効 = %d, want 401", label, resp.StatusCode)
		}
	}

	// 1. 未認証。
	check("未認証", newJarClient(t))

	// 2. ワンタイム URL を交換した端末セッションは運用者ではない。
	lc := newJarClient(t)
	resp, err := lc.Get(ts.URL + "/s/" + sess.secret)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	check("端末セッション", lc)

	// 3. メソッド違いは 405。
	if status, _ := getBodyStatus(t, newJarClient(t), ts.URL+"/api/mcp-tokens/revoke"); status != http.StatusMethodNotAllowed {
		t.Errorf("GET の失効 = %d, want 405", status)
	}
	req, err := http.NewRequest(http.MethodDelete, ts.URL+"/api/mcp-tokens", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = newJarClient(t).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("DELETE の一覧 = %d, want 405", resp.StatusCode)
	}
}

type mcpTokenListBody struct {
	Tokens []mcpTokenInfo `json:"tokens"`
}

func decodeMCPTokenList(t *testing.T, body []byte) []mcpTokenInfo {
	t.Helper()
	var v mcpTokenListBody
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("MCP トークン一覧を読めない: %v (%s)", err, body)
	}
	return v.Tokens
}

// TestMCPTokenManagementFlow は発行・一覧・失効の正常系と異常系を確かめる。
func TestMCPTokenManagementFlow(t *testing.T) {
	s := newPasskeyTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	rc := newJarClient(t)
	if resp, body := loginWithPassword(t, rc, ts.URL, testOperatorUsername, testOperatorPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, body)
	}

	// 発行前は空の一覧。
	status, page := getBodyStatus(t, rc, ts.URL+"/api/mcp-tokens")
	if status != http.StatusOK {
		t.Fatalf("一覧 = %d: %s", status, page)
	}
	if list := decodeMCPTokenList(t, []byte(page)); len(list) != 0 {
		t.Errorf("発行前の一覧 = %+v, want 空", list)
	}

	// 発行: 平文はこの応答にだけ含まれる。
	resp, body := postJSON(t, rc, ts.URL+"/api/mcp-tokens",
		[]byte(`{"name":"  開発用 PC  "}`), map[string]string{"Origin": testOrigin})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("発行 = %d: %s", resp.StatusCode, body)
	}
	var issued struct {
		Token     string    `json:"token"`
		ID        string    `json:"id"`
		Name      string    `json:"name"`
		Prefix    string    `json:"prefix"`
		CreatedAt time.Time `json:"created_at"`
	}
	if err := json.Unmarshal(body, &issued); err != nil {
		t.Fatalf("発行の応答を読めない: %v (%s)", err, body)
	}
	if !strings.HasPrefix(issued.Token, mcpTokenPrefix) || issued.ID == "" || issued.Prefix == "" {
		t.Fatalf("発行の応答が不正: %+v", issued)
	}
	if issued.Name != "開発用 PC" {
		t.Errorf("発行した名前 = %q, want 開発用 PC", issued.Name)
	}
	if issued.CreatedAt.IsZero() {
		t.Error("発行日時が空")
	}

	// 保存ファイルに平文は無い。
	savedPath := paths.HubMCPTokens()
	raw, err := os.ReadFile(savedPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(issued.Token)) {
		t.Error("保存ファイルに平文トークンが含まれている")
	}
	secretPart := strings.TrimPrefix(issued.Token, mcpTokenPrefix)
	if bytes.Contains(raw, []byte(secretPart)) {
		t.Error("保存ファイルにトークンの乱数部分が含まれている")
	}

	// 一覧には平文もハッシュも含まれない。
	status, page = getBodyStatus(t, rc, ts.URL+"/api/mcp-tokens")
	if status != http.StatusOK {
		t.Fatalf("発行後の一覧 = %d: %s", status, page)
	}
	for _, unwanted := range []string{issued.Token, secretPart, "hash", hashMCPToken(issued.Token)} {
		if strings.Contains(page, unwanted) {
			t.Errorf("一覧に %q が含まれている: %s", unwanted, page)
		}
	}
	list := decodeMCPTokenList(t, []byte(page))
	if len(list) != 1 {
		t.Fatalf("発行後の一覧の件数 = %d, want 1", len(list))
	}
	if list[0].ID != issued.ID || list[0].Name != issued.Name || list[0].Prefix != issued.Prefix {
		t.Errorf("一覧のメタデータ = %+v, want id=%q name=%q prefix=%q", list[0], issued.ID, issued.Name, issued.Prefix)
	}
	if list[0].LastUsedAt != nil {
		t.Errorf("未使用なのに最終使用日時がある: %v", list[0].LastUsedAt)
	}

	// 別の Origin からの発行・失効は 403 で、状態は変わらない。
	for _, origin := range foreignOrigins {
		hdr := map[string]string{"Origin": origin}
		resp, body := postJSON(t, rc, ts.URL+"/api/mcp-tokens", []byte(`{"name":"別 Origin"}`), hdr)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("Origin %q からの発行 = %d, want 403: %s", origin, resp.StatusCode, body)
		}
		resp, body = postJSON(t, rc, ts.URL+"/api/mcp-tokens/revoke",
			[]byte(`{"id":"`+issued.ID+`"}`), hdr)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("Origin %q からの失効 = %d, want 403: %s", origin, resp.StatusCode, body)
		}
	}
	_, page = getBodyStatus(t, rc, ts.URL+"/api/mcp-tokens")
	if got := decodeMCPTokenList(t, []byte(page)); len(got) != 1 {
		t.Errorf("拒否後の一覧の件数 = %d, want 1", len(got))
	}

	// 異常系: 空の名前・長すぎる名前・壊れた本文・未知の項目。
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"空の名前", `{"name":"   "}`, http.StatusBadRequest},
		{"長すぎる名前", `{"name":"` + strings.Repeat("あ", maxMCPTokenNameRunes+1) + `"}`, http.StatusBadRequest},
		{"壊れた本文", `{`, http.StatusBadRequest},
		{"未知の項目", `{"name":"x","extra":1}`, http.StatusBadRequest},
	} {
		resp, body := postJSON(t, rc, ts.URL+"/api/mcp-tokens", []byte(tc.body), nil)
		if resp.StatusCode != tc.want {
			t.Errorf("発行 (%s) = %d, want %d: %s", tc.name, resp.StatusCode, tc.want, body)
		}
	}

	// 保存ファイルのストアでは発行したトークンで認証できる。
	store, err := openMCPTokenStore(savedPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := store.authenticate(issued.Token); !ok {
		t.Fatal("発行したトークンで認証できない")
	}

	// 失効の異常系。
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"無い ID", `{"id":"` + strings.Repeat("0", 32) + `"}`, http.StatusNotFound},
		{"空の ID", `{"id":"   "}`, http.StatusBadRequest},
		{"壊れた本文", `{`, http.StatusBadRequest},
		{"未知の項目", `{"id":"x","extra":1}`, http.StatusBadRequest},
	} {
		resp, body := postJSON(t, rc, ts.URL+"/api/mcp-tokens/revoke", []byte(tc.body), nil)
		if resp.StatusCode != tc.want {
			t.Errorf("失効 (%s) = %d, want %d: %s", tc.name, resp.StatusCode, tc.want, body)
		}
	}

	// 失効すると認証できなくなり、一覧からも消える。
	resp, body = postJSON(t, rc, ts.URL+"/api/mcp-tokens/revoke",
		[]byte(`{"id":"`+issued.ID+`"}`), map[string]string{"Origin": testOrigin})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("失効 = %d: %s", resp.StatusCode, body)
	}
	if strings.TrimSpace(string(body)) != `{"ok":true}` {
		t.Errorf("失効の応答 = %s", body)
	}
	store, err = openMCPTokenStore(savedPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := store.authenticate(issued.Token); ok {
		t.Error("失効したトークンで認証できた")
	}
	_, page = getBodyStatus(t, rc, ts.URL+"/api/mcp-tokens")
	if got := decodeMCPTokenList(t, []byte(page)); len(got) != 0 {
		t.Errorf("失効後の一覧 = %+v, want 空", got)
	}
	resp, _ = postJSON(t, rc, ts.URL+"/api/mcp-tokens/revoke",
		[]byte(`{"id":"`+issued.ID+`"}`), nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("失効済み ID の失効 = %d, want 404", resp.StatusCode)
	}
}
