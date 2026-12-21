package hub

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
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
