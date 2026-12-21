package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/nananek/quagent/internal/passhash"
)

// MaxOperatorUsernameLen は hub の運用者ユーザー名の最大長 (ルーン数)。
const MaxOperatorUsernameLen = 64

// HubOperatorPolicy は hub のパスワードログインに使う運用者認証の設定。
// パスワードは平文で置かず、Argon2id の PHC 文字列だけを保存する。
// password_hash が空ならパスワードログインの経路は開かない。
type HubOperatorPolicy struct {
	Username     string `json:"username,omitempty"`
	PasswordHash string `json:"password_hash,omitempty"`
}

// UsernameResolved は前後の空白を除いたユーザー名を返す。
func (p *HubOperatorPolicy) UsernameResolved() string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(p.Username)
}

// PasswordHashResolved は前後の空白を除いた PHC 文字列を返す。
func (p *HubOperatorPolicy) PasswordHashResolved() string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(p.PasswordHash)
}

// ValidateHubOperatorUsername はユーザー名として使えるかを返す。
func ValidateHubOperatorUsername(username string) error {
	u := strings.TrimSpace(username)
	if u == "" {
		return errors.New("ユーザー名が空")
	}
	if utf8.RuneCountInString(u) > MaxOperatorUsernameLen {
		return fmt.Errorf("ユーザー名が長すぎる (%d > %d)", utf8.RuneCountInString(u), MaxOperatorUsernameLen)
	}
	for _, r := range u {
		if r < 0x20 || r == 0x7f {
			return errors.New("ユーザー名に制御文字は使えない")
		}
	}
	return nil
}

func (p *HubOperatorPolicy) validate() error {
	if p == nil {
		return nil
	}
	u := p.UsernameResolved()
	h := p.PasswordHashResolved()
	if u == "" {
		if h != "" {
			return errors.New("hub.operator.password_hash を指定するなら hub.operator.username が必要")
		}
		return nil
	}
	if err := ValidateHubOperatorUsername(u); err != nil {
		return fmt.Errorf("hub.operator.username: %w", err)
	}
	if h == "" {
		return nil // パスワードログイン無効
	}
	if err := passhash.Validate(h); err != nil {
		return fmt.Errorf("hub.operator.password_hash: %w", err)
	}
	return nil
}

// OperatorUsername は hub のパスワードログイン用ユーザー名を返す。
func (p *HubPolicy) OperatorUsername() string {
	if p == nil {
		return ""
	}
	return p.Operator.UsernameResolved()
}

// OperatorPasswordHash は hub のパスワードログイン用 PHC 文字列を返す。
func (p *HubPolicy) OperatorPasswordHash() string {
	if p == nil {
		return ""
	}
	return p.Operator.PasswordHashResolved()
}

// SaveHubOperator は hub.operator の username と password_hash だけを更新し、
// 他の設定項目を保ったまま設定ファイルへ原子的に書く。
func SaveHubOperator(username, passwordHash string) error {
	op := HubOperatorPolicy{
		Username:     strings.TrimSpace(username),
		PasswordHash: strings.TrimSpace(passwordHash),
	}
	if err := op.validate(); err != nil {
		return err
	}
	path := Path()
	raw := []byte("{}")
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		if len(bytes.TrimSpace(b)) > 0 {
			raw = b
		}
	case errors.Is(err, os.ErrNotExist):
	default:
		return fmt.Errorf("設定ファイルを読めない (%s): %w", path, err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if root == nil {
		root = map[string]json.RawMessage{}
	}
	var hub map[string]json.RawMessage
	if h, ok := root["hub"]; ok && len(bytes.TrimSpace(h)) > 0 && string(bytes.TrimSpace(h)) != "null" {
		if err := json.Unmarshal(h, &hub); err != nil {
			return fmt.Errorf("%s の hub: %w", path, err)
		}
	}
	if hub == nil {
		hub = map[string]json.RawMessage{}
	}
	opRaw, err := json.Marshal(op)
	if err != nil {
		return fmt.Errorf("hub.operator を JSON にできない: %w", err)
	}
	hub["operator"] = opRaw
	hubRaw, err := json.Marshal(hub)
	if err != nil {
		return fmt.Errorf("hub を JSON にできない: %w", err)
	}
	root["hub"] = hubRaw
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return fmt.Errorf("設定を JSON にできない: %w", err)
	}
	out = append(out, '\n')
	if err := writeConfigFileAtomic(path, out); err != nil {
		return err
	}
	return nil
}

// writeConfigFileAtomic は設定を 0600 の一時ファイルへ書いてから置き換える。
// パスワードハッシュを含むため、他のユーザーに読ませない。
func writeConfigFileAtomic(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("設定ディレクトリを作れない (%s): %w", dir, err)
	}
	f, err := os.CreateTemp(dir, ".config-*.json")
	if err != nil {
		return fmt.Errorf("設定の一時ファイルを作れない: %w", err)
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
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("設定ファイルを置き換えられない (%s): %w", path, err)
	}
	return nil
}
