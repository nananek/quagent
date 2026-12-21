package hub

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/go-webauthn/webauthn/webauthn"
)

// credentialsVersion は認証情報ファイルの形式の版。
const credentialsVersion = 1

// 単一運用者のアカウント。表示用の名前で、認可の判断には使わない。
const (
	operatorName        = "operator"
	operatorDisplayName = "quagent 運用者"
)

// 認証情報ストアのエラー。
var (
	errCredentialExists = errors.New("同じ ID の認証情報がすでにある")
	errCredentialAbsent = errors.New("指定した ID の認証情報が無い")
)

// storedOperator は保存ファイルに書く単一運用者の情報。認証情報には公開鍵と
// 利用回数だけが入り、秘密鍵は持たない。
type storedOperator struct {
	ID          string                `json:"id"` // base64url の user handle
	Name        string                `json:"name"`
	DisplayName string                `json:"display_name"`
	Credentials []webauthn.Credential `json:"credentials"`
}

// credentialsFile は認証情報ファイルの全体。
type credentialsFile struct {
	Version int            `json:"version"`
	User    storedOperator `json:"user"`
}

// credentialStore は単一運用者の WebAuthn 認証情報を 1 つの JSON ファイルに
// 保存する。ファイルは 0600 で作り、書き換えは一時ファイルからの置き換えで行う。
type credentialStore struct {
	path string

	mu      sync.Mutex
	userID  []byte
	name    string
	display string
	creds   []webauthn.Credential
}

// openCredentialStore は認証情報ファイルを読む。ファイルが無ければ空の
// ストアを作る (最初の登録でファイルを作る)。
func openCredentialStore(path string) (*credentialStore, error) {
	s := &credentialStore{path: path}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		id, err := newUserHandle()
		if err != nil {
			return nil, err
		}
		s.userID = id
		s.name = operatorName
		s.display = operatorDisplayName
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("認証情報ファイルを読めない (%s): %w", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("認証情報ファイルを調べられない (%s): %w", path, err)
	}
	// 認証情報は公開鍵だけだが、登録済みの端末を特定できるため他人に読ませない。
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf("認証情報ファイルの権限が広すぎる (%04o): 0600 にしてください (%s)", perm, path)
	}
	var f credentialsFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("認証情報ファイルが壊れている (%s): %w", path, err)
	}
	if f.Version != credentialsVersion {
		return nil, fmt.Errorf("認証情報ファイルの版が対応していない (%d): %s", f.Version, path)
	}
	id, err := base64.RawURLEncoding.DecodeString(f.User.ID)
	if err != nil || len(id) == 0 {
		return nil, fmt.Errorf("認証情報ファイルの user handle が不正: %s", path)
	}
	s.userID = id
	s.name = f.User.Name
	if s.name == "" {
		s.name = operatorName
	}
	s.display = f.User.DisplayName
	if s.display == "" {
		s.display = operatorDisplayName
	}
	s.creds = f.User.Credentials
	return s, nil
}

// user は WebAuthn の ceremony に渡す運用者の写しを返す。ceremony の間に
// ストアの内容が変わっても競合しないよう、認証情報の一覧を複製する。
func (s *credentialStore) user() *operatorUser {
	s.mu.Lock()
	defer s.mu.Unlock()
	creds := make([]webauthn.Credential, len(s.creds))
	copy(creds, s.creds)
	id := make([]byte, len(s.userID))
	copy(id, s.userID)
	return &operatorUser{id: id, name: s.name, display: s.display, creds: creds}
}

// addCredential は認証情報を追加して保存する。
func (s *credentialStore) addCredential(c webauthn.Credential) error {
	if len(c.ID) == 0 || len(c.PublicKey) == 0 {
		return errors.New("認証情報に ID または公開鍵が無い")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, cur := range s.creds {
		if bytes.Equal(cur.ID, c.ID) {
			return errCredentialExists
		}
	}
	s.creds = append(s.creds, c)
	if err := s.saveLocked(); err != nil {
		s.creds = s.creds[:len(s.creds)-1]
		return err
	}
	return nil
}

// updateCredential は同じ ID の認証情報を置き換えて保存する。ログインのたびに
// 更新される利用回数 (sign count) などを書き戻すために使う。
func (s *credentialStore) updateCredential(c webauthn.Credential) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := -1
	for i, cur := range s.creds {
		if bytes.Equal(cur.ID, c.ID) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return errCredentialAbsent
	}
	prev := s.creds[idx]
	s.creds[idx] = c
	if err := s.saveLocked(); err != nil {
		s.creds[idx] = prev
		return err
	}
	return nil
}

// saveLocked は現在の内容を 0600 の一時ファイルに書いてから置き換える。
func (s *credentialStore) saveLocked() error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("認証情報の保存先を作れない (%s): %w", dir, err)
	}
	b, err := json.MarshalIndent(credentialsFile{
		Version: credentialsVersion,
		User: storedOperator{
			ID:          base64.RawURLEncoding.EncodeToString(s.userID),
			Name:        s.name,
			DisplayName: s.display,
			Credentials: s.creds,
		},
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("認証情報を JSON にできない: %w", err)
	}
	b = append(b, '\n')
	f, err := os.CreateTemp(dir, ".hub-credentials-*")
	if err != nil {
		return fmt.Errorf("認証情報の一時ファイルを作れない: %w", err)
	}
	tmp := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}
	if err := f.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := f.Write(b); err != nil {
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("認証情報ファイルを置き換えられない (%s): %w", s.path, err)
	}
	return nil
}

// newUserHandle は WebAuthn の user handle (最大 64 バイトの乱数) を作る。
func newUserHandle() ([]byte, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("user handle を作れない: %w", err)
	}
	return b, nil
}

// operatorUser は単一運用者を webauthn.User として見せる。
type operatorUser struct {
	id      []byte
	name    string
	display string
	creds   []webauthn.Credential
}

func (u *operatorUser) WebAuthnID() []byte                         { return u.id }
func (u *operatorUser) WebAuthnName() string                       { return u.name }
func (u *operatorUser) WebAuthnDisplayName() string                { return u.display }
func (u *operatorUser) WebAuthnCredentials() []webauthn.Credential { return u.creds }
