package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/paths"
)

type passkeyListBody struct {
	Passkeys []passkeyInfo `json:"passkeys"`
}

func decodePasskeyList(t *testing.T, body []byte) []passkeyInfo {
	t.Helper()
	var v passkeyListBody
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("パスキー一覧を読めない: %v (%s)", err, body)
	}
	return v.Passkeys
}

// registerTestPasskey はパスワードログイン済みのクライアントからパスキーを登録する。
func registerTestPasskey(t *testing.T, baseURL string, c *http.Client, auth *testAuthenticator) {
	t.Helper()
	resp, body := postJSON(t, c, baseURL+"/api/webauthn/register/begin", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register/begin = %d: %s", resp.StatusCode, body)
	}
	resp, body = postJSON(t, c, baseURL+"/api/webauthn/register/finish",
		auth.creationResponse(t, testRPID, testOrigin, challengeOf(t, body)), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register/finish = %d: %s", resp.StatusCode, body)
	}
}

// TestPasskeyAPIAuthorization はパスキー管理 API が運用者セッションを必須にし、
// 未認証やワンタイム URL の端末セッションでは使えないことを確かめる。
func TestPasskeyAPIAuthorization(t *testing.T) {
	s := newPasskeyTestServer(t)
	sess := mustTestSession(t, "r1", "repo-one", "/repo/a", "opencode")
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	// 1. 未認証。
	c := newJarClient(t)
	if status, _ := getBodyStatus(t, c, ts.URL+"/api/passkeys"); status != http.StatusUnauthorized {
		t.Errorf("未認証の一覧 = %d, want 401", status)
	}
	resp, _ := postJSON(t, c, ts.URL+"/api/passkeys/delete", []byte(`{"id":"AQID"}`), nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("未認証の削除 = %d, want 401", resp.StatusCode)
	}
	resp, _ = postJSON(t, c, ts.URL+"/api/passkeys/rename", []byte(`{"id":"AQID","name":"x"}`), nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("未認証の名前変更 = %d, want 401", resp.StatusCode)
	}

	// 2. ワンタイム URL を交換した端末セッションは運用者ではない。
	lc := newJarClient(t)
	resp, err := lc.Get(ts.URL + "/s/" + sess.secret)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if status, _ := getBodyStatus(t, lc, ts.URL+"/api/passkeys"); status != http.StatusUnauthorized {
		t.Errorf("端末セッションの一覧 = %d, want 401", status)
	}
	resp, _ = postJSON(t, lc, ts.URL+"/api/passkeys/delete", []byte(`{"id":"AQID"}`), nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("端末セッションの削除 = %d, want 401", resp.StatusCode)
	}
	resp, _ = postJSON(t, lc, ts.URL+"/api/passkeys/rename", []byte(`{"id":"AQID","name":"x"}`), nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("端末セッションの名前変更 = %d, want 401", resp.StatusCode)
	}

	// 3. メソッド違いは 405。
	resp, _ = postJSON(t, c, ts.URL+"/api/passkeys", nil, nil)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST の一覧 = %d, want 405", resp.StatusCode)
	}
	if status, _ := getBodyStatus(t, c, ts.URL+"/api/passkeys/delete"); status != http.StatusMethodNotAllowed {
		t.Errorf("GET の削除 = %d, want 405", status)
	}
}

// TestPasskeyManagementFlow は一覧・名前変更・削除の正常系と異常系を確かめる。
func TestPasskeyManagementFlow(t *testing.T) {
	s := newPasskeyTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	auth := newTestAuthenticator(t)
	rc := newJarClient(t)
	if resp, body := loginWithPassword(t, rc, ts.URL, testOperatorUsername, testOperatorPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, body)
	}

	// 登録前は空の一覧。
	status, page := getBodyStatus(t, rc, ts.URL+"/api/passkeys")
	if status != http.StatusOK {
		t.Fatalf("一覧 = %d: %s", status, page)
	}
	if list := decodePasskeyList(t, []byte(page)); len(list) != 0 {
		t.Errorf("登録前の一覧 = %+v, want 空", list)
	}

	registerTestPasskey(t, ts.URL, rc, auth)

	status, page = getBodyStatus(t, rc, ts.URL+"/api/passkeys")
	if status != http.StatusOK {
		t.Fatalf("登録後の一覧 = %d: %s", status, page)
	}
	list := decodePasskeyList(t, []byte(page))
	if len(list) != 1 {
		t.Fatalf("登録後の一覧の件数 = %d, want 1", len(list))
	}
	item := list[0]
	if item.ID != b64url(auth.credID) {
		t.Errorf("一覧の ID = %q, want %q", item.ID, b64url(auth.credID))
	}
	if item.Name != "パスキー 1" {
		t.Errorf("一覧の名前 = %q, want パスキー 1", item.Name)
	}
	if item.CreatedAt == nil || item.LastUsedAt != nil {
		t.Errorf("登録直後の日時: created=%v last_used=%v", item.CreatedAt, item.LastUsedAt)
	}
	if len(item.Transports) != 1 || item.Transports[0] != "internal" {
		t.Errorf("transports = %v, want [internal]", item.Transports)
	}
	if item.AAGUID != "00000000-0000-0000-0000-000000000000" {
		t.Errorf("AAGUID = %q", item.AAGUID)
	}

	// 名前変更 (前後の空白と制御文字は落とす)。
	renameBody, _ := json.Marshal(map[string]string{"id": item.ID, "name": "  \tリビングの PC\n "})
	resp, body := postJSON(t, rc, ts.URL+"/api/passkeys/rename", renameBody, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("名前変更 = %d: %s", resp.StatusCode, body)
	}
	_, page = getBodyStatus(t, rc, ts.URL+"/api/passkeys")
	if got := decodePasskeyList(t, []byte(page))[0].Name; got != "リビングの PC" {
		t.Errorf("名前変更後の名前 = %q, want リビングの PC", got)
	}

	// 異常系: 空の名前・長すぎる名前・無い ID・不正な ID・壊れた本文。
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"空の名前", `{"id":"` + item.ID + `","name":"   "}`, http.StatusBadRequest},
		{"制御文字だけの名前", `{"id":"` + item.ID + `","name":"\t\n"}`, http.StatusBadRequest},
		{"長すぎる名前", `{"id":"` + item.ID + `","name":"` + strings.Repeat("あ", maxPasskeyNameRunes+1) + `"}`, http.StatusBadRequest},
		{"無い ID", `{"id":"` + b64url([]byte{9, 9, 9}) + `","name":"x"}`, http.StatusNotFound},
		{"不正な ID", `{"id":"!!!","name":"x"}`, http.StatusBadRequest},
		{"空の ID", `{"id":"","name":"x"}`, http.StatusBadRequest},
		{"壊れた本文", `{`, http.StatusBadRequest},
	} {
		resp, body := postJSON(t, rc, ts.URL+"/api/passkeys/rename", []byte(tc.body), nil)
		if resp.StatusCode != tc.want {
			t.Errorf("名前変更 (%s) = %d, want %d: %s", tc.name, resp.StatusCode, tc.want, body)
		}
	}

	// 削除の異常系。
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"無い ID", `{"id":"` + b64url([]byte{9, 9, 9}) + `"}`, http.StatusNotFound},
		{"不正な ID", `{"id":"!!!"}`, http.StatusBadRequest},
		{"壊れた本文", `{`, http.StatusBadRequest},
	} {
		resp, body := postJSON(t, rc, ts.URL+"/api/passkeys/delete", []byte(tc.body), nil)
		if resp.StatusCode != tc.want {
			t.Errorf("削除 (%s) = %d, want %d: %s", tc.name, resp.StatusCode, tc.want, body)
		}
	}

	// 最後の 1 件を削除できる。
	resp, body = postJSON(t, rc, ts.URL+"/api/passkeys/delete",
		[]byte(`{"id":"`+item.ID+`"}`), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("削除 = %d: %s", resp.StatusCode, body)
	}
	_, page = getBodyStatus(t, rc, ts.URL+"/api/passkeys")
	if list := decodePasskeyList(t, []byte(page)); len(list) != 0 {
		t.Errorf("削除後の一覧 = %+v, want 空", list)
	}
	// 削除済みの ID は 404。
	resp, _ = postJSON(t, rc, ts.URL+"/api/passkeys/delete",
		[]byte(`{"id":"`+item.ID+`"}`), nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("削除済み ID の削除 = %d, want 404", resp.StatusCode)
	}
}

// TestPasskeyLoginUpdatesLastUsed はパスキーでログインすると最終使用日時が
// 更新され、一覧 API と保存ファイルの両方に反映されることを確かめる。
func TestPasskeyLoginUpdatesLastUsed(t *testing.T) {
	s := newPasskeyTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	auth := newTestAuthenticator(t)
	rc := newJarClient(t)
	if resp, body := loginWithPassword(t, rc, ts.URL, testOperatorUsername, testOperatorPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, body)
	}
	registerTestPasskey(t, ts.URL, rc, auth)

	// 名前を付けておき、ログインで消えないことも見る。
	_, page := getBodyStatus(t, rc, ts.URL+"/api/passkeys")
	item := decodePasskeyList(t, []byte(page))[0]
	resp, body := postJSON(t, rc, ts.URL+"/api/passkeys/rename",
		[]byte(`{"id":"`+item.ID+`","name":"仕事の PC"}`), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("名前変更 = %d: %s", resp.StatusCode, body)
	}
	if item.LastUsedAt != nil {
		t.Fatalf("ログイン前から最終使用日時がある: %v", item.LastUsedAt)
	}

	// パスキーでログインする。
	lc := newJarClient(t)
	resp, body = postJSON(t, lc, ts.URL+"/api/webauthn/login/begin", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login/begin = %d: %s", resp.StatusCode, body)
	}
	resp, body = postJSON(t, lc, ts.URL+"/api/webauthn/login/finish",
		auth.assertionResponse(t, testRPID, testOrigin, challengeOf(t, body)), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login/finish = %d: %s", resp.StatusCode, body)
	}

	// 一覧 API に最終使用日時が出る。
	status, page := getBodyStatus(t, lc, ts.URL+"/api/passkeys")
	if status != http.StatusOK {
		t.Fatalf("ログイン後の一覧 = %d: %s", status, page)
	}
	got := decodePasskeyList(t, []byte(page))[0]
	if got.LastUsedAt == nil {
		t.Fatal("ログイン後に最終使用日時が入っていない")
	}
	if got.CreatedAt == nil || got.LastUsedAt.Before(*got.CreatedAt) {
		t.Errorf("最終使用日時が登録日時より前: created=%v last_used=%v", got.CreatedAt, got.LastUsedAt)
	}
	if got.Name != "仕事の PC" {
		t.Errorf("ログインで名前が変わった: %q", got.Name)
	}
	if time.Since(*got.LastUsedAt) > time.Minute {
		t.Errorf("最終使用日時が現在時刻から離れている: %v", got.LastUsedAt)
	}

	// 保存ファイルにも最終使用日時が残る。
	store, err := openCredentialStore(paths.HubCredentials())
	if err != nil {
		t.Fatal(err)
	}
	saved := store.listCredentials()[0]
	if saved.LastUsedAt == nil || saved.Name != "仕事の PC" {
		t.Errorf("保存されたメタデータがおかしい: %+v", saved)
	}
}
