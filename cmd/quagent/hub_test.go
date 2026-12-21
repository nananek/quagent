package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/passhash"
)

func TestHubSetPasswordWritesHashOnly(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfgPath := config.Path()
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	existing := `{"providers":{"p":{"upstream":"https://example.com/v1"}},"hub":{"enabled":true,"port":9999}}`
	if err := os.WriteFile(cfgPath, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}
	const password = "s3cret! pass"
	inputs := []string{password, password}
	calls := 0
	err := hubSetPassword([]string{"alice"}, func(string) (string, error) {
		if calls >= len(inputs) {
			t.Fatal("パスワード入力が余分に呼ばれた")
		}
		v := inputs[calls]
		calls++
		return v, nil
	})
	if err != nil {
		t.Fatalf("hubSetPassword: %v", err)
	}
	if calls != 2 {
		t.Errorf("パスワード入力の回数 = %d, want 2", calls)
	}
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte(password)) {
		t.Fatal("設定ファイルに平文パスワードが含まれている")
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(b, &root); err != nil {
		t.Fatalf("設定ファイルが JSON として読めない: %v", err)
	}
	c, err := config.Load()
	if err != nil {
		t.Fatalf("保存後の設定を読み込めない: %v", err)
	}
	if c.Providers["p"].Upstream != "https://example.com/v1" {
		t.Errorf("既存の providers が壊れている: %+v", c.Providers)
	}
	if c.Hub == nil || !c.Hub.IsEnabled() || c.Hub.PortResolved() != 9999 {
		t.Errorf("既存の hub 設定が壊れている: %+v", c.Hub)
	}
	if c.Hub.OperatorUsername() != "alice" {
		t.Errorf("username = %q, want alice", c.Hub.OperatorUsername())
	}
	hash := c.Hub.OperatorPasswordHash()
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=65536,t=3,p=2$") {
		t.Errorf("PHC ハッシュの形が違う: %q", hash)
	}
	if strings.Contains(hash, password) {
		t.Error("ハッシュに平文が含まれている")
	}
	if !passhash.Verify(hash, password) {
		t.Error("保存したハッシュでパスワードを検証できない")
	}
	if passhash.Verify(hash, "wrong") {
		t.Error("違うパスワードで検証できてしまう")
	}
	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("設定ファイルの権限 = %04o, want 0600", perm)
	}
}

func TestHubSetPasswordRejectsMismatchAndBadArgs(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfgPath := config.Path()
	// 確認が一致しないと書かない。
	inputs := []string{"first", "second"}
	calls := 0
	err := hubSetPassword([]string{"alice"}, func(string) (string, error) {
		v := inputs[calls]
		calls++
		return v, nil
	})
	if err == nil {
		t.Fatal("確認が一致しないのに成功した")
	}
	if _, statErr := os.Stat(cfgPath); !os.IsNotExist(statErr) {
		t.Errorf("失敗したのに設定ファイルが作られた: %v", statErr)
	}
	// 空のパスワードは拒否。
	if err := hubSetPassword([]string{"alice"}, func(string) (string, error) { return "", nil }); err == nil {
		t.Error("空のパスワードが通った")
	}
	// ユーザー名が無い・フラグ風・不正。
	for _, args := range [][]string{nil, {}, {"--foo"}, {"a", "b"}, {"bad\x1bname"}} {
		called := false
		err := hubSetPassword(args, func(string) (string, error) {
			called = true
			return "pw", nil
		})
		if err == nil {
			t.Errorf("引数 %v が通った", args)
		}
		if called {
			t.Errorf("引数 %v でパスワードを聞く前に失敗していない", args)
		}
	}
}
