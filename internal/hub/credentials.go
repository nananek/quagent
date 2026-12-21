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
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-webauthn/webauthn/webauthn"
)

// credentialsVersion は認証情報ファイルの形式の版。
const credentialsVersion = 1

// 単一運用者のアカウント。表示用の名前で、認可の判断には使わない。
const (
	operatorName        = "operator"
	operatorDisplayName = "quagent 運用者"
)

// パスキーの既定の名前と、運用者が付けられる名前の長さの上限 (ルーン数)。
const (
	defaultPasskeyNamePrefix = "パスキー"
	maxPasskeyNameRunes      = 64
)

// 認証情報ストアのエラー。
var (
	errCredentialExists   = errors.New("同じ ID の認証情報がすでにある")
	errCredentialAbsent   = errors.New("指定した ID の認証情報が無い")
	errPasskeyNameEmpty   = errors.New("パスキーの名前が空")
	errPasskeyNameTooLong = errors.New("パスキーの名前が長すぎる")
)

// credentialMeta は認証情報 ID に紐づく表示用のメタデータ。保存ファイルでは
// 認証情報 ID (base64url) をキーにする。旧形式のファイルには無いので、
// 読み込み時は空として扱い、必要に応じて既定の名前を補う。
type credentialMeta struct {
	Name       string     `json:"name,omitempty"`
	CreatedAt  *time.Time `json:"created_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

// storedOperator は保存ファイルに書く単一運用者の情報。認証情報には公開鍵と
// 利用回数だけが入り、秘密鍵は持たない。
type storedOperator struct {
	ID          string                    `json:"id"` // base64url の user handle
	Name        string                    `json:"name"`
	DisplayName string                    `json:"display_name"`
	Credentials []webauthn.Credential     `json:"credentials"`
	Meta        map[string]credentialMeta `json:"meta,omitempty"` // 認証情報 ID (base64url) -> メタデータ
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
	metas   map[string]credentialMeta // 認証情報 ID (base64url) -> メタデータ
}

// openCredentialStore は認証情報ファイルを読む。ファイルが無ければ空の
// ストアを作る (最初の登録でファイルを作る)。
func openCredentialStore(path string) (*credentialStore, error) {
	s := &credentialStore{path: path, metas: map[string]credentialMeta{}}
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
	// 旧形式のファイルには meta が無い。その場合は空のままにし、一覧を返すときに
	// 既定の名前を補う (読み込みだけでファイルは書き換えない)。
	for k, m := range f.User.Meta {
		s.metas[k] = m
	}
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

// credentialKey は認証情報 ID を保存ファイルのメタデータのキー (base64url) にする。
func credentialKey(id []byte) string {
	return base64.RawURLEncoding.EncodeToString(id)
}

// metaLocked は認証情報 ID のメタデータを返す。メタデータが無い認証情報には
// 既定の名前を補う。旧形式のファイルを読んだだけでは保存しない。既定の名前は
// 認証情報の順番に空いている番号を割り当てるので、旧形式の複数件でも重複しない。
func (s *credentialStore) metaLocked(id []byte) credentialMeta {
	used := map[string]bool{}
	for _, m := range s.metas {
		if m.Name != "" {
			used[m.Name] = true
		}
	}
	for i, c := range s.creds {
		key := credentialKey(c.ID)
		m, ok := s.metas[key]
		if !ok {
			m = credentialMeta{}
		}
		if m.Name == "" {
			m.Name = nextDefaultPasskeyName(used, i+1)
		}
		if bytes.Equal(c.ID, id) {
			return m
		}
	}
	// まだ creds に無い ID (登録の追加時) には、既存の名前と重ならない名前を付ける。
	return credentialMeta{Name: nextDefaultPasskeyName(used, len(s.creds)+1)}
}

// nextDefaultPasskeyName は used に無い既定の名前を start 番から探して used に足す。
func nextDefaultPasskeyName(used map[string]bool, start int) string {
	for n := start; ; n++ {
		name := fmt.Sprintf("%s %d", defaultPasskeyNamePrefix, n)
		if !used[name] {
			used[name] = true
			return name
		}
	}
}

// addCredential は認証情報を追加して保存する。登録日時と既定の名前を記録する。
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
	now := time.Now().UTC()
	meta := s.metaLocked(c.ID)
	meta.CreatedAt = &now
	s.creds = append(s.creds, c)
	s.metas[credentialKey(c.ID)] = meta
	if err := s.saveLocked(); err != nil {
		s.creds = s.creds[:len(s.creds)-1]
		delete(s.metas, credentialKey(c.ID))
		return err
	}
	return nil
}

// updateCredential は同じ ID の認証情報を置き換えて保存する。ログインのたびに
// 更新される利用回数 (sign count) などを書き戻し、最終使用日時を記録する。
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
	key := credentialKey(c.ID)
	prevMeta, hadMeta := s.metas[key]
	meta := s.metaLocked(c.ID)
	now := time.Now().UTC()
	meta.LastUsedAt = &now
	s.creds[idx] = c
	s.metas[key] = meta
	if err := s.saveLocked(); err != nil {
		s.creds[idx] = prev
		if hadMeta {
			s.metas[key] = prevMeta
		} else {
			delete(s.metas, key)
		}
		return err
	}
	return nil
}

// deleteCredential は指定した ID の認証情報とメタデータを削除して保存する。
// 最後の 1 件も削除できる (パスワードログインの経路は残る)。
func (s *credentialStore) deleteCredential(id []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := -1
	for i, cur := range s.creds {
		if bytes.Equal(cur.ID, id) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return errCredentialAbsent
	}
	prev := s.creds[idx]
	key := credentialKey(id)
	prevMeta, hadMeta := s.metas[key]
	s.creds = append(s.creds[:idx], s.creds[idx+1:]...)
	delete(s.metas, key)
	if err := s.saveLocked(); err != nil {
		s.creds = append(s.creds[:idx], append([]webauthn.Credential{prev}, s.creds[idx:]...)...)
		if hadMeta {
			s.metas[key] = prevMeta
		}
		return err
	}
	return nil
}

// normalizePasskeyName は運用者が付けるパスキーの名前を整える。制御文字を除き、
// 前後の空白を落とし、空や長すぎる名前は断る。
func normalizePasskeyName(name string) (string, error) {
	var b strings.Builder
	for _, r := range name {
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	n := strings.TrimSpace(b.String())
	if n == "" {
		return "", errPasskeyNameEmpty
	}
	if utf8.RuneCountInString(n) > maxPasskeyNameRunes {
		return "", errPasskeyNameTooLong
	}
	return n, nil
}

// renameCredential は指定した ID のパスキーの名前を変えて保存する。
func (s *credentialStore) renameCredential(id []byte, name string) error {
	n, err := normalizePasskeyName(name)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := -1
	for i, cur := range s.creds {
		if bytes.Equal(cur.ID, id) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return errCredentialAbsent
	}
	key := credentialKey(id)
	prevMeta, hadMeta := s.metas[key]
	meta := s.metaLocked(id)
	meta.Name = n
	s.metas[key] = meta
	if err := s.saveLocked(); err != nil {
		if hadMeta {
			s.metas[key] = prevMeta
		} else {
			delete(s.metas, key)
		}
		return err
	}
	return nil
}

// passkeyInfo は一覧 API が返す 1 件分のパスキー。
type passkeyInfo struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	CreatedAt  *time.Time `json:"created_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	Transports []string   `json:"transports"`
	AAGUID     string     `json:"aaguid"`
}

// formatAAGUID は AAGUID を UUID 表記 (16 バイトのとき) にする。
func formatAAGUID(b []byte) string {
	if len(b) != 16 {
		if len(b) == 0 {
			return ""
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	const hexdigits = "0123456789abcdef"
	out := make([]byte, 0, 36)
	for i, v := range b {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			out = append(out, '-')
		}
		out = append(out, hexdigits[v>>4], hexdigits[v&0x0f])
	}
	return string(out)
}

// listCredentials は登録済みパスキーのメタデータを一覧にする。旧形式のファイルで
// メタデータが無い認証情報にも既定の名前を付けて返す。
func (s *credentialStore) listCredentials() []passkeyInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]passkeyInfo, 0, len(s.creds))
	for _, c := range s.creds {
		meta := s.metaLocked(c.ID)
		transports := make([]string, 0, len(c.Transport))
		for _, t := range c.Transport {
			transports = append(transports, string(t))
		}
		out = append(out, passkeyInfo{
			ID:         credentialKey(c.ID),
			Name:       meta.Name,
			CreatedAt:  meta.CreatedAt,
			LastUsedAt: meta.LastUsedAt,
			Transports: transports,
			AAGUID:     formatAAGUID(c.Authenticator.AAGUID),
		})
	}
	return out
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
			Meta:        s.metas,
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
