package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPath(t *testing.T) {
	p := Path()
	if !strings.HasSuffix(p, filepath.Join("quagent", "config.json")) {
		t.Errorf("Path() = %q, expected to end with quagent/config.json", p)
	}
}

func TestLoad(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)

	// 1. ファイルが存在しない場合は空の Config を返す
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load non-existent file: unexpected error: %v", err)
	}
	if cfg == nil || len(cfg.Providers) != 0 {
		t.Fatalf("expected empty Config, got %+v", cfg)
	}

	// 2. 正常な JSON
	cfgFile := filepath.Join(tmp, "quagent", "config.json")
	if err := os.MkdirAll(filepath.Dir(cfgFile), 0o755); err != nil {
		t.Fatal(err)
	}
	validJSON := `{
		"providers": {
			"anthropic": {
				"upstream": "https://api.anthropic.com",
				"secret_env": "ANTHROPIC_API_KEY"
			}
		},
		"opencode": {
			"model": "anthropic/claude-sonnet-5.5"
		},
		"claude": {
			"model": "claude-sonnet-5.5",
			"subscription": "pro"
		},
		"agy": {
			"model": "gemini-3.8-flash-high",
			"subscription": true
		},
		"codex": {
			"model": "gpt-5.2-codex-medium",
			"subscription": true
		},
		"clipboard": {
			"method": "tmux"
		},
		"qemu_sandbox": {
			"enabled": false
		}
	}`
	if err := os.WriteFile(cfgFile, []byte(validJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load valid file failed: %v", err)
	}
	if p, ok := cfg.Providers["anthropic"]; !ok || p.SecretEnv != "ANTHROPIC_API_KEY" {
		t.Errorf("expected provider anthropic, got %+v", cfg.Providers)
	}
	if cfg.Claude.Subscription != "pro" {
		t.Errorf("expected subscription pro, got %q", cfg.Claude.Subscription)
	}
	if !cfg.Agy.Subscription {
		t.Errorf("expected agy subscription true")
	}
	if !cfg.Codex.Subscription || cfg.Codex.Model != "gpt-5.2-codex-medium" {
		t.Errorf("expected codex subscription true and model gpt-5.2-codex-medium, got %+v", cfg.Codex)
	}
	if cfg.QemuSandbox == nil || cfg.QemuSandbox.Enabled == nil || *cfg.QemuSandbox.Enabled != false {
		t.Errorf("expected qemu_sandbox.enabled false, got %+v", cfg.QemuSandbox)
	}

	// 3. 不正な JSON
	if err := os.WriteFile(cfgFile, []byte("{invalid json"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = Load()
	if err == nil {
		t.Fatal("expected error on invalid json, got nil")
	}
}

func TestLoadRemoteRepos(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	cfgFile := filepath.Join(tmp, "quagent", "config.json")
	if err := os.MkdirAll(filepath.Dir(cfgFile), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{
		"remote_repos": {
			"allowed_hosts": ["github.com", "gitea.example.com:8443", "github.com/org/repo"],
			"urls": ["https://github.com/org/main.git", "git@gitea.example.com:8443/team/tools.git"]
		}
	}`
	if err := os.WriteFile(cfgFile, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RemoteRepos == nil {
		t.Fatal("remote_repos が読み込まれていない")
	}
	if len(cfg.RemoteRepos.AllowedHosts) != 3 || cfg.RemoteRepos.AllowedHosts[2] != "github.com/org/repo" {
		t.Errorf("allowed_hosts = %v", cfg.RemoteRepos.AllowedHosts)
	}
	if len(cfg.RemoteRepos.URLs) != 2 || cfg.RemoteRepos.URLs[1] != "git@gitea.example.com:8443/team/tools.git" {
		t.Errorf("urls = %v", cfg.RemoteRepos.URLs)
	}
}

func TestLoadNotifyCommand(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	cfgFile := filepath.Join(tmp, "quagent", "config.json")
	if err := os.MkdirAll(filepath.Dir(cfgFile), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(cfgFile, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 正常: 引数配列のまま読み込める。
	write(`{"notify_command":["notify-send","quagent","承認待ちのリクエストがあります"]}`)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("正常な notify_command が失敗した: %v", err)
	}
	want := []string{"notify-send", "quagent", "承認待ちのリクエストがあります"}
	if len(cfg.NotifyCommand) != len(want) {
		t.Fatalf("NotifyCommand = %v, want %v", cfg.NotifyCommand, want)
	}
	for i := range want {
		if cfg.NotifyCommand[i] != want[i] {
			t.Fatalf("NotifyCommand = %v, want %v", cfg.NotifyCommand, want)
		}
	}

	// 先頭要素が空ならエラー。
	write(`{"notify_command":["","arg"]}`)
	if _, err := Load(); err == nil {
		t.Fatal("先頭要素が空なのにエラーにならない")
	} else if !strings.Contains(err.Error(), "notify_command") {
		t.Errorf("エラーに notify_command が無い: %v", err)
	}

	// 要素に NUL が含まれていたらエラー。
	write(`{"notify_command":["notify-send","a\u0000b"]}`)
	if _, err := Load(); err == nil {
		t.Fatal("NUL を含むのにエラーにならない")
	} else if !strings.Contains(err.Error(), "notify_command") {
		t.Errorf("エラーに notify_command が無い: %v", err)
	}
}

func TestProviderHeaderNameAndPrefix(t *testing.T) {
	// デフォルト: HeaderName="Authorization", HeaderPrefix="Bearer "
	p1 := Provider{}
	if got := p1.HeaderName(); got != "Authorization" {
		t.Errorf("HeaderName() = %q, want Authorization", got)
	}
	if got := p1.HeaderPrefix(); got != "Bearer " {
		t.Errorf("HeaderPrefix() = %q, want 'Bearer '", got)
	}

	// 小文字 authorization
	p2 := Provider{Header: "authorization"}
	if got := p2.HeaderPrefix(); got != "Bearer " {
		t.Errorf("HeaderPrefix() for 'authorization' = %q, want 'Bearer '", got)
	}

	// 独自ヘッダ名
	p3 := Provider{Header: "X-Api-Key"}
	if got := p3.HeaderName(); got != "X-Api-Key" {
		t.Errorf("HeaderName() = %q, want X-Api-Key", got)
	}
	if got := p3.HeaderPrefix(); got != "" {
		t.Errorf("HeaderPrefix() = %q, want ''", got)
	}

	// 明示的な Prefix 指定
	customPrefix := "Token "
	p4 := Provider{Header: "Authorization", Prefix: &customPrefix}
	if got := p4.HeaderPrefix(); got != "Token " {
		t.Errorf("HeaderPrefix() = %q, want 'Token '", got)
	}

	emptyPrefix := ""
	p5 := Provider{Header: "Authorization", Prefix: &emptyPrefix}
	if got := p5.HeaderPrefix(); got != "" {
		t.Errorf("HeaderPrefix() = %q, want ''", got)
	}
}

func TestProviderSecret(t *testing.T) {
	// 1. 何も指定しない場合
	pEmpty := Provider{}
	if _, err := pEmpty.Secret(); err == nil {
		t.Error("expected error for empty secret config")
	}

	// 2. SecretEnv
	t.Setenv("TEST_QUAGENT_SECRET", "my-env-secret")
	pEnv := Provider{SecretEnv: "TEST_QUAGENT_SECRET"}
	sec, err := pEnv.Secret()
	if err != nil || sec != "my-env-secret" {
		t.Errorf("Secret() = %q, %v; want my-env-secret", sec, err)
	}

	// SecretEnv 未設定
	pEnvMissing := Provider{SecretEnv: "TEST_QUAGENT_MISSING_NONEXISTENT"}
	if _, err := pEnvMissing.Secret(); err == nil {
		t.Error("expected error for missing env var")
	}

	// SecretEnv 空
	t.Setenv("TEST_QUAGENT_EMPTY", "   ")
	pEnvEmpty := Provider{SecretEnv: "TEST_QUAGENT_EMPTY"}
	if _, err := pEnvEmpty.Secret(); err == nil {
		t.Error("expected error for whitespace env var")
	}

	// 3. SecretFile
	tmp := t.TempDir()
	secFile := filepath.Join(tmp, "secret.txt")
	if err := os.WriteFile(secFile, []byte("  my-file-secret \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pFile := Provider{SecretFile: secFile}
	sec, err = pFile.Secret()
	if err != nil || sec != "my-file-secret" {
		t.Errorf("Secret() = %q, %v; want my-file-secret", sec, err)
	}

	// SecretFile 存在しない
	pMissingFile := Provider{SecretFile: filepath.Join(tmp, "no-such-file")}
	if _, err := pMissingFile.Secret(); err == nil {
		t.Error("expected error for non-existent secret file")
	}

	// SecretFile 空
	emptySecFile := filepath.Join(tmp, "empty.txt")
	if err := os.WriteFile(emptySecFile, []byte(" \n\t"), 0o600); err != nil {
		t.Fatal(err)
	}
	pEmptyFile := Provider{SecretFile: emptySecFile}
	if _, err := pEmptyFile.Secret(); err == nil {
		t.Error("expected error for empty secret file")
	}

	// 4. SecretCommand
	pCmd := Provider{SecretCommand: []string{"echo", "my-cmd-secret"}}
	sec, err = pCmd.Secret()
	if err != nil || sec != "my-cmd-secret" {
		t.Errorf("Secret() = %q, %v; want my-cmd-secret", sec, err)
	}

	// SecretCommand 失敗
	pCmdFail := Provider{SecretCommand: []string{"false"}}
	if _, err := pCmdFail.Secret(); err == nil {
		t.Error("expected error for failing command")
	}

	// SecretCommand 出力空
	pCmdEmpty := Provider{SecretCommand: []string{"echo", "   "}}
	if _, err := pCmdEmpty.Secret(); err == nil {
		t.Error("expected error for empty output command")
	}
}

func TestToolServer(t *testing.T) {
	// 認証なし
	tsNoAuth := ToolServer{URL: "http://localhost:8080"}
	if tsNoAuth.NeedsAuth() {
		t.Error("expected NeedsAuth() == false")
	}
	authVal, err := tsNoAuth.AuthValue()
	if err != nil || authVal != "" {
		t.Errorf("AuthValue() = %q, %v; want ''", authVal, err)
	}
	if tsNoAuth.HeaderName() != "Authorization" {
		t.Errorf("HeaderName() = %q, want Authorization", tsNoAuth.HeaderName())
	}

	// 認証あり (SecretEnv)
	t.Setenv("TEST_TS_SECRET", "ts-token")
	tsAuth := ToolServer{
		URL:       "http://localhost:8080",
		Header:    "Authorization",
		SecretEnv: "TEST_TS_SECRET",
	}
	if !tsAuth.NeedsAuth() {
		t.Error("expected NeedsAuth() == true")
	}
	authVal, err = tsAuth.AuthValue()
	if err != nil || authVal != "Bearer ts-token" {
		t.Errorf("AuthValue() = %q, %v; want 'Bearer ts-token'", authVal, err)
	}

	// 認証失敗
	tsAuthFail := ToolServer{
		URL:       "http://localhost:8080",
		SecretEnv: "TEST_TS_MISSING_VAR",
	}
	if _, err := tsAuthFail.AuthValue(); err == nil {
		t.Error("expected error from AuthValue() with missing env")
	}
}

func TestExpandHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}

	if got := expandHome("~/sub/file.txt"); got != filepath.Join(home, "sub/file.txt") {
		t.Errorf("expandHome(~/...) = %q, want %q", got, filepath.Join(home, "sub/file.txt"))
	}
	if got := expandHome("/absolute/path"); got != "/absolute/path" {
		t.Errorf("expandHome(/...) = %q, want /absolute/path", got)
	}
	if got := expandHome("relative/path"); got != "relative/path" {
		t.Errorf("expandHome(relative) = %q, want relative/path", got)
	}
}

func TestResourcePolicy(t *testing.T) {
	// 1. デフォルト値の検証
	def := DefaultResourcePolicy()
	if def.Enabled == nil || !*def.Enabled {
		t.Errorf("expected Enabled true, got %v", def.Enabled)
	}
	if def.MinFreeDiskGiB != 10 {
		t.Errorf("expected MinFreeDiskGiB 10, got %d", def.MinFreeDiskGiB)
	}
	if def.HostSafetyFreeGiB != 2 {
		t.Errorf("expected HostSafetyFreeGiB 2, got %d", def.HostSafetyFreeGiB)
	}
	if def.DiskWarnPercent != 80 {
		t.Errorf("expected DiskWarnPercent 80, got %d", def.DiskWarnPercent)
	}
	if def.DiskStopPercent != 95 {
		t.Errorf("expected DiskStopPercent 95, got %d", def.DiskStopPercent)
	}
	if def.Nice != 10 {
		t.Errorf("expected Nice 10, got %d", def.Nice)
	}
	if def.OOMScoreAdj != 500 {
		t.Errorf("expected OOMScoreAdj 500, got %d", def.OOMScoreAdj)
	}
	if def.MaxLogSizeMiB != 50 {
		t.Errorf("expected MaxLogSizeMiB 50, got %d", def.MaxLogSizeMiB)
	}

	// 2. nil Config での補完
	var nilCfg *Config
	resNil := nilCfg.ResourcePolicyOrDefault()
	if resNil.MinFreeDiskGiB != 10 {
		t.Errorf("expected 10 from nil config, got %d", resNil.MinFreeDiskGiB)
	}

	// 3. 一部指定時の補完
	f := false
	customCfg := &Config{
		Resources: &ResourcePolicy{
			Enabled:        &f,
			MinFreeDiskGiB: 20,
			Nice:           15,
		},
	}
	resCustom := customCfg.ResourcePolicyOrDefault()
	if resCustom.Enabled == nil || *resCustom.Enabled != false {
		t.Errorf("expected Enabled false, got %v", resCustom.Enabled)
	}
	if resCustom.MinFreeDiskGiB != 20 {
		t.Errorf("expected MinFreeDiskGiB 20, got %d", resCustom.MinFreeDiskGiB)
	}
	if resCustom.HostSafetyFreeGiB != 2 {
		t.Errorf("expected HostSafetyFreeGiB default 2, got %d", resCustom.HostSafetyFreeGiB)
	}
	if resCustom.Nice != 15 {
		t.Errorf("expected Nice 15, got %d", resCustom.Nice)
	}
	if resCustom.OOMScoreAdj != 500 {
		t.Errorf("expected OOMScoreAdj default 500, got %d", resCustom.OOMScoreAdj)
	}
}

func TestContentGuardPolicy(t *testing.T) {
	var nilPolicy *ContentGuardPolicy
	if !nilPolicy.IsEnabled() {
		t.Error("nil policy should be enabled by default")
	}

	emptyPolicy := &ContentGuardPolicy{}
	if !emptyPolicy.IsEnabled() {
		t.Error("empty policy should be enabled by default")
	}

	f := false
	disabledPolicy := &ContentGuardPolicy{Enabled: &f}
	if disabledPolicy.IsEnabled() {
		t.Error("disabled policy should not be enabled")
	}

	tr := true
	enabledPolicy := &ContentGuardPolicy{Enabled: &tr}
	if !enabledPolicy.IsEnabled() {
		t.Error("explicitly enabled policy should be enabled")
	}
}

func TestSkillsDirResolved(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)

	var nilCfg *Config
	wantDefault := filepath.Join(tmp, "quagent", "skills")
	if got := nilCfg.SkillsDirResolved(); got != wantDefault {
		t.Errorf("nilCfg.SkillsDirResolved() = %q, want %q", got, wantDefault)
	}

	emptyCfg := &Config{}
	if got := emptyCfg.SkillsDirResolved(); got != wantDefault {
		t.Errorf("emptyCfg.SkillsDirResolved() = %q, want %q", got, wantDefault)
	}

	customDir := filepath.Join(tmp, "custom-skills")
	customCfg := &Config{SkillsDir: customDir}
	if got := customCfg.SkillsDirResolved(); got != customDir {
		t.Errorf("customCfg.SkillsDirResolved() = %q, want %q", got, customDir)
	}

	home, err := os.UserHomeDir()
	if err == nil {
		tildeCfg := &Config{SkillsDir: "~/my-skills"}
		wantTilde := filepath.Join(home, "my-skills")
		if got := tildeCfg.SkillsDirResolved(); got != wantTilde {
			t.Errorf("tildeCfg.SkillsDirResolved() = %q, want %q", got, wantTilde)
		}
	}
}

func TestEffectiveProviders(t *testing.T) {
	// 1. opencode-go のみ定義されている場合 -> opencode (Zen) が自動補完される
	cfg := &Config{
		Providers: map[string]Provider{
			OpencodeGoProviderID: {
				Upstream:  "https://opencode.ai/zen/go/v1",
				SecretEnv: "OPENCODE_API_KEY",
			},
		},
	}
	eff := cfg.EffectiveProviders()
	if len(eff) != 2 {
		t.Fatalf("expected 2 providers, got %d", len(eff))
	}
	goProv, ok := eff[OpencodeGoProviderID]
	if !ok || goProv.Upstream != "https://opencode.ai/zen/go/v1" || goProv.SecretEnv != "OPENCODE_API_KEY" {
		t.Errorf("unexpected opencode-go: %+v", goProv)
	}
	zenProv, ok := eff[OpencodeZenProviderID]
	if !ok || zenProv.Upstream != "https://opencode.ai/zen/v1" || zenProv.SecretEnv != "OPENCODE_API_KEY" {
		t.Errorf("unexpected opencode: %+v", zenProv)
	}

	// 2. opencode のみ定義されている場合 -> opencode-go が自動補完される
	cfg2 := &Config{
		Providers: map[string]Provider{
			OpencodeZenProviderID: {
				Upstream:  "https://opencode.ai/zen/v1",
				SecretEnv: "OPENCODE_API_KEY",
			},
		},
	}
	eff2 := cfg2.EffectiveProviders()
	if len(eff2) != 2 {
		t.Fatalf("expected 2 providers, got %d", len(eff2))
	}
	if p, ok := eff2[OpencodeGoProviderID]; !ok || p.Upstream != "https://opencode.ai/zen/go/v1" {
		t.Errorf("unexpected opencode-go: %+v", p)
	}

	// 3. 両方明示的に定義されている場合 -> 上書きしない
	cfg3 := &Config{
		Providers: map[string]Provider{
			OpencodeGoProviderID: {
				Upstream:  "https://opencode.ai/zen/go/v1",
				SecretEnv: "CUSTOM_GO_KEY",
			},
			OpencodeZenProviderID: {
				Upstream:  "https://custom-zen.example/v1",
				SecretEnv: "CUSTOM_ZEN_KEY",
			},
		},
	}
	eff3 := cfg3.EffectiveProviders()
	if len(eff3) != 2 {
		t.Fatalf("expected 2 providers, got %d", len(eff3))
	}
	if eff3[OpencodeGoProviderID].SecretEnv != "CUSTOM_GO_KEY" || eff3[OpencodeZenProviderID].SecretEnv != "CUSTOM_ZEN_KEY" {
		t.Errorf("explicit providers should be preserved: %+v", eff3)
	}

	// 4. OpenCode 以外のプロバイダのみの場合 -> 何も足さない
	cfg4 := &Config{
		Providers: map[string]Provider{
			"anthropic": {Upstream: "https://api.anthropic.com", SecretEnv: "ANTHROPIC_API_KEY"},
		},
	}
	eff4 := cfg4.EffectiveProviders()
	if len(eff4) != 1 || eff4["anthropic"].Upstream != "https://api.anthropic.com" {
		t.Errorf("unexpected effective providers for anthropic only: %+v", eff4)
	}

	// 5. nil / 空の場合
	var cfgNil *Config
	if effNil := cfgNil.EffectiveProviders(); effNil != nil {
		t.Errorf("expected nil for nil config, got %+v", effNil)
	}
}

func TestCachePolicyResolved(t *testing.T) {
	// nil は既定値
	var nilPolicy *CachePolicy
	if !nilPolicy.IsEnabled() {
		t.Error("nil は有効であるべき")
	}
	if nilPolicy.MaxSizeGiBResolved() != 10 {
		t.Errorf("MaxSizeGiBResolved(nil) = %d, want 10", nilPolicy.MaxSizeGiBResolved())
	}
	if nilPolicy.DirResolved() == "" {
		t.Error("DirResolved(nil) が空")
	}

	// 明示設定
	off := false
	p := &CachePolicy{Enabled: &off, MaxSizeGiB: 3, Dir: "/tmp/cache"}
	if p.IsEnabled() {
		t.Error("Enabled=false が反映されない")
	}
	if p.MaxSizeGiBResolved() != 3 {
		t.Errorf("MaxSizeGiBResolved = %d, want 3", p.MaxSizeGiBResolved())
	}
	if p.DirResolved() != "/tmp/cache" {
		t.Errorf("DirResolved = %q, want /tmp/cache", p.DirResolved())
	}

	// ~/ の展開
	home := t.TempDir()
	t.Setenv("HOME", home)
	p2 := &CachePolicy{Dir: "~/cachedir"}
	if got, want := p2.DirResolved(), filepath.Join(home, "cachedir"); got != want {
		t.Errorf("DirResolved = %q, want %q", got, want)
	}

	// 0 以下なら既定 10
	if got := (&CachePolicy{MaxSizeGiB: 0}).MaxSizeGiBResolved(); got != 10 {
		t.Errorf("MaxSizeGiBResolved(0) = %d, want 10", got)
	}
}

func TestHubPolicy(t *testing.T) {
	// 未設定なら無効。
	var nilPol *HubPolicy
	if nilPol.IsEnabled() {
		t.Error("nil は無効のはず")
	}
	if (&Config{}).Hub.IsEnabled() {
		t.Error("hub セクション未指定は無効のはず")
	}
	if nilPol.PortResolved() != DefaultHubPort {
		t.Errorf("PortResolved(nil) = %d, want %d", nilPol.PortResolved(), DefaultHubPort)
	}
	if nilPol.ListenResolved() != "tailscale" {
		t.Errorf("ListenResolved(nil) = %q", nilPol.ListenResolved())
	}

	// 明示設定。
	on := true
	p := &HubPolicy{Enabled: &on, Port: 9999, Listen: "127.0.0.1:1"}
	if !p.IsEnabled() {
		t.Error("Enabled=true が反映されない")
	}
	if p.PortResolved() != 9999 {
		t.Errorf("PortResolved = %d, want 9999", p.PortResolved())
	}
	if p.ListenResolved() != "127.0.0.1:1" {
		t.Errorf("ListenResolved = %q", p.ListenResolved())
	}
}

func TestForgeResolved(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", "github"},
		{"   ", "github"},
		{" Gitea ", "gitea"},
		{"GITHUB", "github"},
		{"forgejo", "forgejo"},
	}
	for _, c := range cases {
		if got := (PR{Forge: c.in}).ForgeResolved(); got != c.want {
			t.Errorf("ForgeResolved(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestGiteaToken(t *testing.T) {
	var nilGitea *Gitea
	if _, err := nilGitea.Token(); err == nil {
		t.Error("nil の Gitea が通った")
	}
	if _, err := (&Gitea{}).Token(); err == nil {
		t.Error("取り出し方の無い Gitea が通った")
	} else if !strings.Contains(err.Error(), "token_env") {
		t.Errorf("エラーに取り出し方の説明が無い: %v", err)
	}

	t.Setenv("QUAGENT_TEST_GITEA_TOKEN", "env-token")
	if got, err := (&Gitea{TokenEnv: "QUAGENT_TEST_GITEA_TOKEN"}).Token(); err != nil || got != "env-token" {
		t.Errorf("env: %q, %v", got, err)
	}

	dir := t.TempDir()
	file := filepath.Join(dir, "token")
	if err := os.WriteFile(file, []byte(" file-token \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := (&Gitea{TokenFile: file}).Token(); err != nil || got != "file-token" {
		t.Errorf("file: %q, %v", got, err)
	}

	if got, err := (&Gitea{TokenCommand: []string{"echo", "cmd-token"}}).Token(); err != nil || got != "cmd-token" {
		t.Errorf("command: %q, %v", got, err)
	}

	// 取り出しに失敗したら Gitea のトークンだと分かるエラーにする
	_, err := (&Gitea{TokenEnv: "QUAGENT_TEST_GITEA_MISSING"}).Token()
	if err == nil {
		t.Fatal("未設定の環境変数が通った")
	}
	if !strings.Contains(err.Error(), "Gitea のトークンを取得できない") {
		t.Errorf("エラーの文脈が無い: %v", err)
	}
}

func TestGiteaConfigJSON(t *testing.T) {
	doc := `{"pr":{"forge":"gitea","gitea":{
		"url":"https://git.example.com","owner":"org","repo":"repo","token_env":"QUAGENT_TEST_GITEA_JSON"}}}`
	var c Config
	if err := json.Unmarshal([]byte(doc), &c); err != nil {
		t.Fatal(err)
	}
	if got := c.PR.ForgeResolved(); got != "gitea" {
		t.Errorf("forge = %q", got)
	}
	g := c.PR.Gitea
	if g == nil || g.URL != "https://git.example.com" || g.Owner != "org" || g.Repo != "repo" ||
		g.TokenEnv != "QUAGENT_TEST_GITEA_JSON" {
		t.Fatalf("読み込み: %+v", g)
	}
	t.Setenv("QUAGENT_TEST_GITEA_JSON", "json-token")
	if got, err := g.Token(); err != nil || got != "json-token" {
		t.Errorf("Token() = %q, %v", got, err)
	}
}

func TestHubSectionRoundTrip(t *testing.T) {
	// JSON から読み込めること。
	doc := `{"hub":{"enabled":true,"listen":"tailscale","port":1234}}`
	var c Config
	if err := json.Unmarshal([]byte(doc), &c); err != nil {
		t.Fatal(err)
	}
	if !c.Hub.IsEnabled() || c.Hub.PortResolved() != 1234 {
		t.Errorf("読み込み: %+v", c.Hub)
	}
	if c.Hub.BaseURL != "" {
		t.Error("BaseURL が不正")
	}
}

func TestHubTSNetPolicy(t *testing.T) {
	var nilTS *HubTSNetPolicy
	if nilTS.IsEnabled() {
		t.Error("nil は無効のはず")
	}
	if got := nilTS.HostnameResolved(); got != DefaultHubTSNetHostname {
		t.Errorf("HostnameResolved(nil) = %q, want %q", got, DefaultHubTSNetHostname)
	}
	if got := nilTS.PortResolved(); got != DefaultHubTSNetPort {
		t.Errorf("PortResolved(nil) = %d, want %d", got, DefaultHubTSNetPort)
	}
	if (&HubPolicy{}).TSNetEnabled() {
		t.Error("tsnet 未指定は無効のはず")
	}

	// JSON から読み込めること。省略したホスト名とポートは既定値。
	doc := `{"hub":{"enabled":true,"tsnet":{"enabled":true}}}`
	var c Config
	if err := json.Unmarshal([]byte(doc), &c); err != nil {
		t.Fatal(err)
	}
	if !c.Hub.TSNetEnabled() {
		t.Error("tsnet が有効にならない")
	}
	if got := c.Hub.TSNet.HostnameResolved(); got != DefaultHubTSNetHostname {
		t.Errorf("既定のホスト名 = %q, want %q", got, DefaultHubTSNetHostname)
	}
	if got := c.Hub.TSNet.PortResolved(); got != DefaultHubTSNetPort {
		t.Errorf("既定のポート = %d, want %d", got, DefaultHubTSNetPort)
	}

	// 明示設定と前後の空白。
	doc = `{"hub":{"tsnet":{"enabled":true,"hostname":" my-hub ","port":8443}}}`
	var explicit Config
	if err := json.Unmarshal([]byte(doc), &explicit); err != nil {
		t.Fatal(err)
	}
	if got := explicit.Hub.TSNet.HostnameResolved(); got != "my-hub" {
		t.Errorf("HostnameResolved = %q", got)
	}
	if got := explicit.Hub.TSNet.PortResolved(); got != 8443 {
		t.Errorf("PortResolved = %d", got)
	}
	// enabled の既定は false。
	doc = `{"hub":{"tsnet":{"hostname":"my-hub"}}}`
	var defaultOff Config
	if err := json.Unmarshal([]byte(doc), &defaultOff); err != nil {
		t.Fatal(err)
	}
	if defaultOff.Hub.TSNetEnabled() {
		t.Error("tsnet.enabled 省略は無効のはず")
	}
}

func TestHubTSNetValidate(t *testing.T) {
	valid := &Config{Hub: &HubPolicy{TSNet: &HubTSNetPolicy{Hostname: "quagent-hub-1", Port: 443}}}
	if err := valid.validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	for _, p := range []*HubTSNetPolicy{
		{Port: -1},
		{Port: 70000},
		{Hostname: "bad host"},
		{Hostname: "bad/host"},
		{Hostname: "-bad"},
		{Hostname: "bad-"},
		{Hostname: strings.Repeat("a", 64)},
	} {
		c := &Config{Hub: &HubPolicy{TSNet: p}}
		if err := c.validate(); err == nil {
			t.Errorf("invalid tsnet policy passed: %+v", p)
		}
	}
}

func TestRemotePolicyAuthKey(t *testing.T) {
	t.Setenv("TS_AUTHKEY", "tskey-auth-default")
	var nilPolicy *RemotePolicy
	got, err := nilPolicy.AuthKey()
	if err != nil || got != "tskey-auth-default" {
		t.Fatalf("nil policy AuthKey = %q, %v; want TS_AUTHKEY", got, err)
	}

	t.Setenv("MY_TS_KEY", "  tskey-auth-env  ")
	p := &RemotePolicy{AuthKeyEnv: "MY_TS_KEY"}
	got, err = p.AuthKey()
	if err != nil || got != "tskey-auth-env" {
		t.Fatalf("AuthKey = %q, %v", got, err)
	}

	f := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(f, []byte("tskey-auth-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p = &RemotePolicy{AuthKeyFile: f}
	got, err = p.AuthKey()
	if err != nil || got != "tskey-auth-file" {
		t.Fatalf("AuthKey file = %q, %v", got, err)
	}

	p = &RemotePolicy{AuthKeyCommand: []string{"sh", "-c", "printf 'tskey-auth-cmd'"}}
	got, err = p.AuthKey()
	if err != nil || got != "tskey-auth-cmd" {
		t.Fatalf("AuthKey command = %q, %v", got, err)
	}

	p = &RemotePolicy{AuthKeyEnv: "UNSET_QUAGENT_TS_KEY"}
	if _, err := p.AuthKey(); err == nil {
		t.Fatal("unset env should fail")
	}
}

func TestRemotePolicyAuthorizedKeys(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "authorized_keys"), []byte("# comment\nssh-ed25519 AAAA one\n\nssh-ed25519 BBBB two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var nilPolicy *RemotePolicy
	keys, err := nilPolicy.AuthorizedKeysResolved()
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || keys[0] != "ssh-ed25519 AAAA one" || keys[1] != "ssh-ed25519 BBBB two" {
		t.Fatalf("keys = %#v", keys)
	}

	p := &RemotePolicy{AuthorizedKeys: []string{"ssh-ed25519 CCCC three\nssh-ed25519 DDDD four", " # ignore "}}
	keys, err = p.AuthorizedKeysResolved()
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || keys[0] != "ssh-ed25519 CCCC three" || keys[1] != "ssh-ed25519 DDDD four" {
		t.Fatalf("inline keys = %#v", keys)
	}

	f := filepath.Join(t.TempDir(), "keys")
	if err := os.WriteFile(f, []byte("ssh-ed25519 EEEE five\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p = &RemotePolicy{AuthorizedKeysFile: f}
	keys, err = p.AuthorizedKeysResolved()
	if err != nil || len(keys) != 1 || keys[0] != "ssh-ed25519 EEEE five" {
		t.Fatalf("file keys = %#v, %v", keys, err)
	}

	p = &RemotePolicy{AuthorizedKeysFile: filepath.Join(t.TempDir(), "missing")}
	if _, err := p.AuthorizedKeysResolved(); err == nil {
		t.Fatal("missing file should fail")
	}
	p = &RemotePolicy{AuthorizedKeys: []string{"# only comment"}}
	if _, err := p.AuthorizedKeysResolved(); err == nil {
		t.Fatal("empty keys should fail")
	}
	if got := (&RemotePolicy{}).HostnamePrefixResolved(); got != "quagent" {
		t.Fatalf("default hostname prefix = %q", got)
	}
	if got := (&RemotePolicy{}).SSHPortResolved(); got != 22 {
		t.Fatalf("default ssh port = %d", got)
	}
}

func TestMCPServerAndExternalTools(t *testing.T) {
	off := false
	cfg := &Config{
		ToolServers: map[string]ToolServer{
			"oa": {URL: "http://localhost:8000", Enabled: &off},
		},
		MCPServers: map[string]MCPServer{
			"mc": {URL: "https://example.com/mcp", SecretEnv: "MC_KEY"},
		},
	}
	tools, err := cfg.ExternalTools()
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 2 || tools[0].Name != "mc" || tools[0].Kind != ExternalToolMCP || !tools[0].Enabled ||
		tools[1].Name != "oa" || tools[1].Kind != ExternalToolOpenAPI || tools[1].Enabled {
		t.Fatalf("tools = %+v", tools)
	}
	t.Setenv("MC_KEY", "secret")
	srv := cfg.MCPServers["mc"]
	if !srv.NeedsAuth() || srv.HeaderName() != "Authorization" {
		t.Fatalf("auth = %v %q", srv.NeedsAuth(), srv.HeaderName())
	}
	if v, err := srv.AuthValue(); err != nil || v != "Bearer secret" {
		t.Fatalf("AuthValue = %q, %v", v, err)
	}
	// JSON のキー名も確かめる。
	var decoded Config
	if err := json.Unmarshal([]byte(`{
		"tool_servers":{"oa":{"socket":"~/run/api.sock","path":"/api"}},
		"mcp_servers":{
			"x":{"command":["srv"],"enabled":false},
			"y":{"socket":"/run/user/1000/mcp.sock","path":"/custom"}
		}
	}`), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.MCPServers["x"].IsEnabled() || len(decoded.MCPServers["x"].Command) != 1 {
		t.Fatalf("decoded = %+v", decoded.MCPServers)
	}
	if !decoded.ToolServers["oa"].UsesSocket() || decoded.ToolServers["oa"].Path != "/api" ||
		!decoded.MCPServers["y"].UsesSocket() || decoded.MCPServers["y"].Path != "/custom" ||
		decoded.MCPServers["y"].SocketPath() != "/run/user/1000/mcp.sock" {
		t.Fatalf("socket decoded = %+v / %+v", decoded.ToolServers, decoded.MCPServers)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got := decoded.ToolServers["oa"].SocketPath(); got != filepath.Join(home, "run/api.sock") {
		t.Fatalf("SocketPath = %q", got)
	}
}

func TestRemotePolicyTailscaleBins(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	cfgFile := filepath.Join(tmp, "quagent", "config.json")
	if err := os.MkdirAll(filepath.Dir(cfgFile), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"remote":{"tailscale_bin":"/usr/local/bin/tailscale","tailscaled_bin":"/opt/tailscale/tailscaled"}}`
	if err := os.WriteFile(cfgFile, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Remote == nil {
		t.Fatal("remote が読み込まれていない")
	}
	if got := cfg.Remote.TailscaleBinResolved(); got != "/usr/local/bin/tailscale" {
		t.Errorf("TailscaleBinResolved = %q", got)
	}
	if got := cfg.Remote.TailscaledBinResolved(); got != "/opt/tailscale/tailscaled" {
		t.Errorf("TailscaledBinResolved = %q", got)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	p := &RemotePolicy{TailscaleBin: "~/bin/tailscale", TailscaledBin: "~/bin/tailscaled"}
	if got, want := p.TailscaleBinResolved(), filepath.Join(home, "bin", "tailscale"); got != want {
		t.Errorf("TailscaleBinResolved = %q, want %q", got, want)
	}
	if got, want := p.TailscaledBinResolved(), filepath.Join(home, "bin", "tailscaled"); got != want {
		t.Errorf("TailscaledBinResolved = %q, want %q", got, want)
	}
	var nilPolicy *RemotePolicy
	if got := nilPolicy.TailscaleBinResolved(); got != "" {
		t.Errorf("nil TailscaleBinResolved = %q", got)
	}
	if got := nilPolicy.TailscaledBinResolved(); got != "" {
		t.Errorf("nil TailscaledBinResolved = %q", got)
	}
}
