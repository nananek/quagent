package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// foreignOrigins は許可した基点以外の Origin の例。同一ホストの別ポート
// (Cookie はポートに紐づかない) と、別ドメインを使う。
var foreignOrigins = []string{"http://localhost:31337", "https://evil.example.com"}

// TestPasskeyAPIRejectsForeignOrigin は、パスキーの名前変更と削除が
// 許可した基点以外の Origin からは 403 で拒否され、状態が変わらないことを
// 確かめる。正規の Origin と Origin 無しでは従来どおり処理する。
func TestPasskeyAPIRejectsForeignOrigin(t *testing.T) {
	s := newPasskeyTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	auth := newTestAuthenticator(t)
	rc := newJarClient(t)
	if resp, body := loginWithPassword(t, rc, ts.URL, testOperatorUsername, testOperatorPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, body)
	}
	registerTestPasskey(t, ts.URL, rc, auth)

	_, page := getBodyStatus(t, rc, ts.URL+"/api/passkeys")
	list := decodePasskeyList(t, []byte(page))
	if len(list) != 1 {
		t.Fatalf("登録後の一覧の件数 = %d, want 1", len(list))
	}
	id := list[0].ID
	origName := list[0].Name

	for _, origin := range foreignOrigins {
		hdr := map[string]string{"Origin": origin}
		renameBody, _ := json.Marshal(map[string]string{"id": id, "name": "書き換え"})
		resp, body := postJSON(t, rc, ts.URL+"/api/passkeys/rename", renameBody, hdr)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("Origin %q からの名前変更 = %d, want 403: %s", origin, resp.StatusCode, body)
		}
		resp, body = postJSON(t, rc, ts.URL+"/api/passkeys/delete", []byte(`{"id":"`+id+`"}`), hdr)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("Origin %q からの削除 = %d, want 403: %s", origin, resp.StatusCode, body)
		}
	}
	_, page = getBodyStatus(t, rc, ts.URL+"/api/passkeys")
	list = decodePasskeyList(t, []byte(page))
	if len(list) != 1 {
		t.Fatalf("拒否後の一覧の件数 = %d, want 1", len(list))
	}
	if list[0].Name != origName {
		t.Errorf("拒否後の名前 = %q, want %q", list[0].Name, origName)
	}

	// 正規の Origin では名前変更も削除もできる。
	hdr := map[string]string{"Origin": testOrigin}
	renameBody, _ := json.Marshal(map[string]string{"id": id, "name": "正規の名前"})
	resp, body := postJSON(t, rc, ts.URL+"/api/passkeys/rename", renameBody, hdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("正規 Origin の名前変更 = %d: %s", resp.StatusCode, body)
	}
	resp, body = postJSON(t, rc, ts.URL+"/api/passkeys/delete", []byte(`{"id":"`+id+`"}`), hdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("正規 Origin の削除 = %d: %s", resp.StatusCode, body)
	}
	_, page = getBodyStatus(t, rc, ts.URL+"/api/passkeys")
	if list := decodePasskeyList(t, []byte(page)); len(list) != 0 {
		t.Errorf("削除後の一覧 = %+v, want 空", list)
	}
}

// TestRegisterBeginRejectsForeignOrigin は、パスキー登録の開始が
// 許可した基点以外の Origin からは 403 で拒否され、ceremony Cookie が
// 付かないことを確かめる。正規の Origin では従来どおり開始できる。
func TestRegisterBeginRejectsForeignOrigin(t *testing.T) {
	s := newPasskeyTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	rc := newJarClient(t)
	if resp, body := loginWithPassword(t, rc, ts.URL, testOperatorUsername, testOperatorPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, body)
	}
	for _, origin := range foreignOrigins {
		resp, body := postJSON(t, rc, ts.URL+"/api/webauthn/register/begin", nil,
			map[string]string{"Origin": origin})
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("Origin %q からの register/begin = %d, want 403: %s", origin, resp.StatusCode, body)
		}
		for _, ck := range resp.Cookies() {
			if ck.Name == ceremonyCookieName && ck.Value != "" {
				t.Errorf("Origin %q からの register/begin で ceremony Cookie が付いた", origin)
			}
		}
	}
	resp, body := postJSON(t, rc, ts.URL+"/api/webauthn/register/begin", nil,
		map[string]string{"Origin": testOrigin})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("正規 Origin の register/begin = %d: %s", resp.StatusCode, body)
	}
}
