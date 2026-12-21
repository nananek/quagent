package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nananek/quagent/internal/passhash"
)

func testOperatorHash(t *testing.T, password string) string {
	t.Helper()
	h, err := passhash.HashWithCost(password, passhash.Cost{MemoryKiB: 8 * 1024, Time: 1, Threads: 1})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestHubOperatorConfigRoundTrip(t *testing.T) {
	hash := testOperatorHash(t, "secret")
	doc := `{"hub":{"enabled":true,"operator":{"username":" alice ","password_hash":"` + hash + `"}}}`
	var c Config
	if err := json.Unmarshal([]byte(doc), &c); err != nil {
		t.Fatal(err)
	}
	if c.Hub == nil || c.Hub.Operator == nil {
		t.Fatal("operator が読み込まれていない")
	}
	if got := c.Hub.OperatorUsername(); got != "alice" {
		t.Errorf("OperatorUsername = %q, want alice", got)
	}
	if got := c.Hub.OperatorPasswordHash(); got != hash {
		t.Errorf("OperatorPasswordHash = %q, want %q", got, hash)
	}
	if err := c.validate(); err != nil {
		t.Errorf("正常な operator 設定が拒否された: %v", err)
	}
	// ハッシュが無ければログイン経路は閉じるが、設定としては有効。
	var noHash Config
	if err := json.Unmarshal([]byte(`{"hub":{"operator":{"username":"alice"}}}`), &noHash); err != nil {
		t.Fatal(err)
	}
	if err := noHash.validate(); err != nil {
		t.Errorf("ハッシュなしの operator が拒否された: %v", err)
	}
	if got := noHash.Hub.OperatorPasswordHash(); got != "" {
		t.Errorf("ハッシュなしなのに %q が返った", got)
	}
}

func TestHubOperatorValidateRejectsInvalid(t *testing.T) {
	good := testOperatorHash(t, "secret")
	cases := []*HubOperatorPolicy{
		{Username: "alice", PasswordHash: "plain-text"},
		{Username: "alice", PasswordHash: "$argon2i$v=19$m=65536,t=3,p=2$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},
		{PasswordHash: good},
		{Username: "bad\x1bname", PasswordHash: good},
		{Username: strings.Repeat("a", MaxOperatorUsernameLen+1), PasswordHash: good},
	}
	for _, op := range cases {
		c := &Config{Hub: &HubPolicy{Operator: op}}
		if err := c.validate(); err == nil {
			t.Errorf("不正な operator 設定が通った: %+v", op)
		}
	}
	if err := ValidateHubOperatorUsername(strings.Repeat("a", MaxOperatorUsernameLen)); err != nil {
		t.Errorf("上限長のユーザー名が拒否された: %v", err)
	}
	if err := ValidateHubOperatorUsername("  "); err == nil {
		t.Error("空白だけのユーザー名が通った")
	}
}

func TestSaveHubOperatorPreservesOtherFields(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := Path()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	existing := `{
  "providers": {"p": {"upstream": "https://example.com/v1", "secret_env": "P_KEY"}},
  "hub": {"enabled": true, "listen": "127.0.0.1:8787", "tsnet": {"enabled": true, "hostname": "my-hub"}}
}
`
	if err := os.WriteFile(path, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}
	hash := testOperatorHash(t, "new-pass")
	if err := SaveHubOperator(" alice ", hash); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "new-pass") {
		t.Fatal("設定ファイルに平文パスワードが含まれている")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("設定ファイルの権限 = %04o, want 0600", perm)
	}
	c, err := Load()
	if err != nil {
		t.Fatalf("保存後の設定を読み込めない: %v", err)
	}
	if c.Providers["p"].Upstream != "https://example.com/v1" || c.Providers["p"].SecretEnv != "P_KEY" {
		t.Errorf("providers が壊れている: %+v", c.Providers["p"])
	}
	if c.Hub == nil || !c.Hub.IsEnabled() || c.Hub.Listen != "127.0.0.1:8787" || !c.Hub.TSNetEnabled() ||
		c.Hub.TSNet.HostnameResolved() != "my-hub" {
		t.Errorf("hub の他の項目が壊れている: %+v", c.Hub)
	}
	if c.Hub.OperatorUsername() != "alice" || c.Hub.OperatorPasswordHash() != hash {
		t.Errorf("operator が保存されていない: %+v", c.Hub.Operator)
	}

	// 設定ファイルが無いときは新規に作る。
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	hash2 := testOperatorHash(t, "another")
	if err := SaveHubOperator("bob", hash2); err != nil {
		t.Fatal(err)
	}
	c2, err := Load()
	if err != nil {
		t.Fatalf("新規作成した設定を読み込めない: %v", err)
	}
	if c2.Hub.OperatorUsername() != "bob" || c2.Hub.OperatorPasswordHash() != hash2 {
		t.Errorf("新規作成の operator が違う: %+v", c2.Hub.Operator)
	}
	// 不正なハッシュは書かない。
	if err := SaveHubOperator("bob", "plain"); err == nil {
		t.Error("平文をハッシュとして保存できてしまう")
	}
}
