package hub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

// TestCredentialStoreRoundTrip は認証情報の保存と読み戻し、ファイル権限を確かめる。
func TestCredentialStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub-credentials.json")

	// ファイルが無ければ空のストアになる (まだファイルは作らない)。
	st, err := openCredentialStore(path)
	if err != nil {
		t.Fatalf("空のストアを開けない: %v", err)
	}
	if got := st.user(); len(got.creds) != 0 || len(got.id) == 0 {
		t.Fatalf("空のストアの利用者がおかしい: creds=%d id=%d", len(got.creds), len(got.id))
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("保存前にファイルを作ってはいけない: %v", err)
	}

	cred := webauthn.Credential{
		ID:                []byte{1, 2, 3, 4},
		PublicKey:         []byte{5, 6, 7, 8},
		AttestationType:   "none",
		AttestationFormat: "none",
		Transport:         []protocol.AuthenticatorTransport{protocol.Internal},
		Flags:             webauthn.NewCredentialFlags(protocol.FlagUserPresent | protocol.FlagUserVerified),
		Authenticator:     webauthn.Authenticator{SignCount: 1},
	}
	if err := st.addCredential(cred); err != nil {
		t.Fatalf("認証情報を追加できない: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("認証情報ファイルの権限 = %04o, want 0600", perm)
	}

	// 読み直すと同じ内容が戻る。
	st2, err := openCredentialStore(path)
	if err != nil {
		t.Fatalf("読み直せない: %v", err)
	}
	u := st2.user()
	if len(u.creds) != 1 {
		t.Fatalf("読み戻した認証情報の数 = %d, want 1", len(u.creds))
	}
	got := u.creds[0]
	if !bytes.Equal(got.ID, cred.ID) || !bytes.Equal(got.PublicKey, cred.PublicKey) {
		t.Errorf("ID か公開鍵が変わった: %+v", got)
	}
	if got.Authenticator.SignCount != 1 {
		t.Errorf("sign count = %d, want 1", got.Authenticator.SignCount)
	}
	if !bytes.Equal(u.WebAuthnID(), st.user().WebAuthnID()) {
		t.Error("user handle が読み戻しで変わった")
	}

	// sign count の更新を書き戻せる。
	cred.Authenticator.SignCount = 7
	if err := st2.updateCredential(cred); err != nil {
		t.Fatalf("認証情報を更新できない: %v", err)
	}
	st3, err := openCredentialStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := st3.user().creds[0].Authenticator.SignCount; n != 7 {
		t.Errorf("更新後の sign count = %d, want 7", n)
	}

	// 同じ ID の二重登録は断る。
	if err := st3.addCredential(cred); !errors.Is(err, errCredentialExists) {
		t.Errorf("重複した認証情報の追加 = %v, want errCredentialExists", err)
	}
	// 無い ID の更新は断る。
	missing := cred
	missing.ID = []byte{9, 9}
	if err := st3.updateCredential(missing); !errors.Is(err, errCredentialAbsent) {
		t.Errorf("無い認証情報の更新 = %v, want errCredentialAbsent", err)
	}

	// 権限の広いファイルは読み込まない。
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := openCredentialStore(path); err == nil {
		t.Error("0644 の認証情報ファイルを読み込んでしまった")
	}
}

func testCredential(id byte) webauthn.Credential {
	return webauthn.Credential{
		ID:        []byte{id, 2, 3, 4},
		PublicKey: []byte{5, 6, 7, 8},
		Transport: []protocol.AuthenticatorTransport{protocol.Internal},
		Authenticator: webauthn.Authenticator{
			AAGUID:    []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10},
			SignCount: 1,
		},
	}
}

// TestCredentialStoreMetadata は登録日時・既定の名前・最終使用日時の保存と
// 読み戻し、名前変更・削除を確かめる。
func TestCredentialStoreMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub-credentials.json")
	st, err := openCredentialStore(path)
	if err != nil {
		t.Fatal(err)
	}
	cred := testCredential(1)
	if err := st.addCredential(cred); err != nil {
		t.Fatalf("認証情報を追加できない: %v", err)
	}
	list := st.listCredentials()
	if len(list) != 1 {
		t.Fatalf("一覧の件数 = %d, want 1", len(list))
	}
	item := list[0]
	if item.ID != credentialKey(cred.ID) {
		t.Errorf("ID = %q, want %q", item.ID, credentialKey(cred.ID))
	}
	if item.Name != "パスキー 1" {
		t.Errorf("既定の名前 = %q, want パスキー 1", item.Name)
	}
	if item.CreatedAt == nil || item.LastUsedAt != nil {
		t.Errorf("登録直後の日時がおかしい: created=%v last_used=%v", item.CreatedAt, item.LastUsedAt)
	}
	if len(item.Transports) != 1 || item.Transports[0] != "internal" {
		t.Errorf("transports = %v, want [internal]", item.Transports)
	}
	if item.AAGUID != "01020304-0506-0708-090a-0b0c0d0e0f10" {
		t.Errorf("AAGUID = %q", item.AAGUID)
	}

	// 読み直してもメタデータが残る。
	st2, err := openCredentialStore(path)
	if err != nil {
		t.Fatal(err)
	}
	got := st2.listCredentials()[0]
	if got.Name != item.Name || got.CreatedAt == nil || !got.CreatedAt.Equal(*item.CreatedAt) {
		t.Errorf("読み戻したメタデータが違う: %+v", got)
	}

	// 名前変更は制御文字を除き、前後の空白を落とす。
	if err := st2.renameCredential(cred.ID, "  \t自宅の PC\n "); err != nil {
		t.Fatalf("名前を変更できない: %v", err)
	}
	st3, err := openCredentialStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := st3.listCredentials()[0].Name; got != "自宅の PC" {
		t.Errorf("変更後の名前 = %q, want 自宅の PC", got)
	}
	// 空の名前と長すぎる名前は断る。
	if err := st3.renameCredential(cred.ID, "   "); !errors.Is(err, errPasskeyNameEmpty) {
		t.Errorf("空の名前 = %v, want errPasskeyNameEmpty", err)
	}
	long := strings.Repeat("あ", maxPasskeyNameRunes+1)
	if err := st3.renameCredential(cred.ID, long); !errors.Is(err, errPasskeyNameTooLong) {
		t.Errorf("長すぎる名前 = %v, want errPasskeyNameTooLong", err)
	}
	// 無い ID の名前変更は断る。
	if err := st3.renameCredential([]byte{9, 9}, "x"); !errors.Is(err, errCredentialAbsent) {
		t.Errorf("無い ID の名前変更 = %v, want errCredentialAbsent", err)
	}

	// ログイン成功相当の更新で最終使用日時が入り、名前と登録日時は保たれる。
	cred.Authenticator.SignCount = 5
	if err := st3.updateCredential(cred); err != nil {
		t.Fatalf("認証情報を更新できない: %v", err)
	}
	st4, err := openCredentialStore(path)
	if err != nil {
		t.Fatal(err)
	}
	got = st4.listCredentials()[0]
	if got.Name != "自宅の PC" {
		t.Errorf("更新で名前が変わった: %q", got.Name)
	}
	if got.LastUsedAt == nil {
		t.Error("更新で最終使用日時が記録されていない")
	}
	if got.CreatedAt == nil || !got.CreatedAt.Equal(*item.CreatedAt) {
		t.Errorf("更新で登録日時が変わった: %v", got.CreatedAt)
	}
	if n := st4.user().creds[0].Authenticator.SignCount; n != 5 {
		t.Errorf("sign count = %d, want 5", n)
	}

	// 2 件目には別の既定の名前が付く。
	if err := st4.addCredential(testCredential(2)); err != nil {
		t.Fatal(err)
	}
	list = st4.listCredentials()
	if len(list) != 2 || list[1].Name != "パスキー 2" {
		t.Errorf("2 件目の既定の名前がおかしい: %+v", list)
	}

	// 削除はメタデータも消し、最後の 1 件も削除できる。
	if err := st4.deleteCredential(cred.ID); err != nil {
		t.Fatalf("削除できない: %v", err)
	}
	if err := st4.deleteCredential(cred.ID); !errors.Is(err, errCredentialAbsent) {
		t.Errorf("削除済み ID の削除 = %v, want errCredentialAbsent", err)
	}
	st5, err := openCredentialStore(path)
	if err != nil {
		t.Fatal(err)
	}
	list = st5.listCredentials()
	if len(list) != 1 || list[0].ID != credentialKey(testCredential(2).ID) {
		t.Errorf("削除後の一覧がおかしい: %+v", list)
	}
	if err := st5.deleteCredential(testCredential(2).ID); err != nil {
		t.Fatalf("最後の 1 件を削除できない: %v", err)
	}
	if got := len(st5.listCredentials()); got != 0 {
		t.Errorf("最後の 1 件を削除した後の件数 = %d, want 0", got)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("認証情報ファイルの権限 = %04o, want 0600", perm)
	}
}

// TestCredentialStoreLegacyMultipleDefaultNames はメタデータの無い旧形式の
// 認証情報が複数あっても、既定の名前が重複せず、追加登録とも重ならないことを
// 確かめる。
func TestCredentialStoreLegacyMultipleDefaultNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub-credentials.json")
	old := credentialsFile{
		Version: credentialsVersion,
		User: storedOperator{
			ID:          base64.RawURLEncoding.EncodeToString([]byte{1, 1, 1, 1}),
			Name:        operatorName,
			DisplayName: operatorDisplayName,
			Credentials: []webauthn.Credential{testCredential(1), testCredential(2)},
		},
	}
	b, err := json.MarshalIndent(old, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := openCredentialStore(path)
	if err != nil {
		t.Fatal(err)
	}
	list := st.listCredentials()
	if len(list) != 2 || list[0].Name != "パスキー 1" || list[1].Name != "パスキー 2" {
		t.Fatalf("旧形式の既定の名前 = %+v, want パスキー 1 / パスキー 2", list)
	}
	if err := st.addCredential(testCredential(3)); err != nil {
		t.Fatal(err)
	}
	list = st.listCredentials()
	if len(list) != 3 || list[2].Name != "パスキー 3" {
		t.Errorf("追加後の既定の名前 = %+v, want 3 件目が パスキー 3", list)
	}
}

// TestCredentialStoreLegacyFormat はメタデータの無い旧形式のファイルを
// そのまま読めて、既定の名前で一覧に出ることを確かめる。
func TestCredentialStoreLegacyFormat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub-credentials.json")
	userID := []byte{1, 1, 1, 1}
	cred := testCredential(7)
	// 旧形式: storedOperator に meta フィールドが無い形 (Meta は omitempty)。
	old := credentialsFile{
		Version: credentialsVersion,
		User: storedOperator{
			ID:          base64.RawURLEncoding.EncodeToString(userID),
			Name:        operatorName,
			DisplayName: operatorDisplayName,
			Credentials: []webauthn.Credential{cred},
		},
	}
	b, err := json.MarshalIndent(old, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"meta"`) {
		t.Fatalf("旧形式のテストデータに meta が含まれている: %s", b)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := openCredentialStore(path)
	if err != nil {
		t.Fatalf("旧形式のファイルを開けない: %v", err)
	}
	list := st.listCredentials()
	if len(list) != 1 {
		t.Fatalf("旧形式の一覧の件数 = %d, want 1", len(list))
	}
	if list[0].Name == "" {
		t.Error("旧形式の認証情報に既定の名前が付いていない")
	}
	if list[0].CreatedAt != nil || list[0].LastUsedAt != nil {
		t.Errorf("旧形式の日時 = %v / %v, want nil", list[0].CreatedAt, list[0].LastUsedAt)
	}
	// 開いただけでファイルを書き換えない。
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, append(b, '\n')) {
		t.Error("旧形式のファイルが開いただけで書き換わった")
	}
	// 名前を付ければ新形式で保存され、読み直しても残る。
	if err := st.renameCredential(cred.ID, "ノート PC"); err != nil {
		t.Fatal(err)
	}
	st2, err := openCredentialStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := st2.listCredentials()[0].Name; got != "ノート PC" {
		t.Errorf("変更後の名前 = %q, want ノート PC", got)
	}
}
