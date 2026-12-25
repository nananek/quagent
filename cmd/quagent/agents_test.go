package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/vm"
)

func TestClaudeTheme(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	cfg := &config.Config{}
	if got := claudeTheme(cfg); got != "" {
		t.Fatalf("host の設定が無いのに %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"theme": "light-daltonized", "model": "x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := claudeTheme(cfg); got != "light-daltonized" {
		t.Fatalf("host のテーマを使っていない: %q", got)
	}
	cfg.Claude.Theme = "dark"
	if got := claudeTheme(cfg); got != "dark" {
		t.Fatalf("config のテーマを優先していない: %q", got)
	}
}

func TestAgyColorScheme(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGY_CONFIG_DIR", dir)
	cfg := &config.Config{}
	if got := agyColorScheme(cfg); got != "" {
		t.Fatalf("host の設定が無いのに %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"colorScheme": "tokyo night", "trustedWorkspaces": ["/work"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := agyColorScheme(cfg); got != "tokyo night" {
		t.Fatalf("host のカラースキームを使っていない: %q", got)
	}
	cfg.Agy.ColorScheme = "solarized dark"
	if got := agyColorScheme(cfg); got != "solarized dark" {
		t.Fatalf("config のカラースキームを優先していない: %q", got)
	}
}

func TestAgentNames(t *testing.T) {
	names := agentNames()
	for _, want := range []string{"opencode", "claude", "agy", "codex", "none"} {
		found := false
		for _, n := range names {
			if n == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("agentNames() に %q が含まれていない: %v", want, names)
		}
	}
	for _, n := range names {
		if n == RemoteAgent {
			t.Errorf("agentNames() に廃止した %q が残っている: %v", RemoteAgent, names)
		}
	}
}

func TestValidateAgentSelection(t *testing.T) {
	for _, tc := range []struct {
		agent   string
		remote  bool
		wantErr bool
	}{
		{"opencode", false, false},
		{"opencode", true, false},
		{"claude", true, false},
		{"none", true, false},
		{"none", false, true},
		{"remote", true, true},
		{"remote", false, true},
	} {
		err := validateAgentSelection(tc.agent, tc.remote)
		if tc.wantErr && err == nil {
			t.Errorf("validateAgentSelection(%q, %v) が通った", tc.agent, tc.remote)
		}
		if !tc.wantErr && err != nil {
			t.Errorf("validateAgentSelection(%q, %v) = %v", tc.agent, tc.remote, err)
		}
	}
	// 廃止した remote のエラーは移行先を示す。
	err := validateAgentSelection(RemoteAgent, true)
	if err == nil || !strings.Contains(err.Error(), NoneAgent) || !strings.Contains(err.Error(), "--remote") {
		t.Errorf("remote のエラーに移行先が無い: %v", err)
	}
}

func TestSetupAgyRequiresGeminiProvider(t *testing.T) {
	cfg := &config.Config{}
	err := setupAgy(vmGuest{}, cfg, []string{"anthropic", "openai"}, "test-token")
	if err == nil {
		t.Fatal("providers に gemini が無いのを通した")
	}
}

func TestSetupCodexRequiresOpenAIProvider(t *testing.T) {
	cfg := &config.Config{}
	err := setupCodex(vmGuest{}, cfg, []string{"anthropic", "gemini"}, "test-token")
	if err == nil {
		t.Fatal("providers に openai が無いのを通した")
	}
}

func TestGuestMCPURL(t *testing.T) {
	if got := guestMCPURL(); got != "http://quagent.host:7070/mcp" {
		t.Errorf("guestMCPURL() = %q, want 'http://quagent.host:7070/mcp'", got)
	}
}

func TestSetupClaudeErrors(t *testing.T) {
	// 1. anthropic provider が無い
	cfg := &config.Config{}
	if err := setupClaude(vmGuest{}, cfg, []string{"openai"}, "token"); err == nil {
		t.Fatal("expected error when anthropic provider is missing")
	}

	// 2. 不正な subscription プラン
	cfgSub := &config.Config{
		Claude: config.Claude{Subscription: "ultra-premium"},
	}
	if err := setupClaude(vmGuest{}, cfgSub, []string{"anthropic"}, "token"); err == nil {
		t.Fatal("expected error for invalid subscription plan")
	}

	// 3. subscription なのに header / prefix が既定以外
	cfgHeader := &config.Config{
		Claude: config.Claude{Subscription: "pro"},
		Providers: map[string]config.Provider{
			"anthropic": {Header: "X-Api-Key"},
		},
	}
	if err := setupClaude(vmGuest{}, cfgHeader, []string{"anthropic"}, "token"); err == nil {
		t.Fatal("expected error when custom header is used with subscription")
	}
}

func TestCappedBuffer(t *testing.T) {
	b := &cappedBuffer{max: 10}
	n, err := b.Write([]byte("12345"))
	if err != nil || n != 5 {
		t.Fatalf("first write: n=%d, err=%v", n, err)
	}
	if b.String() != "12345" {
		t.Errorf("content = %q, want '12345'", b.String())
	}

	// 上限 (10) を超える書き込み
	n, err = b.Write([]byte("67890EXTRA"))
	if err != nil || n != 10 { // n は渡されたスライスの長さ (10バイト)
		t.Fatalf("second write: n=%d, err=%v", n, err)
	}
	if b.String() != "1234567890" {
		t.Errorf("content = %q, want '1234567890'", b.String())
	}

	// 既に上限に達しているときの書き込み
	n, err = b.Write([]byte("MORE"))
	if err != nil || n != 4 {
		t.Fatalf("third write: n=%d, err=%v", n, err)
	}
	if b.String() != "1234567890" {
		t.Errorf("content = %q, want '1234567890'", b.String())
	}
}

func TestBuildOpencodeConfig(t *testing.T) {
	cfg := &config.Config{
		Opencode: config.Opencode{Model: "opencode-go/deepseek-v4.1-flash"},
	}
	token := "test-token"
	conf := buildOpencodeConfig(cfg, []string{"opencode", "opencode-go"}, token)

	if conf["model"] != "opencode-go/deepseek-v4.1-flash" {
		t.Errorf("model = %v, want opencode-go/deepseek-v4.1-flash", conf["model"])
	}

	// v2 providers
	v2, ok := conf["providers"].(map[string]any)
	if !ok {
		t.Fatalf("providers (v2) is missing or not a map: %v", conf["providers"])
	}
	for _, id := range []string{"opencode", "opencode-go"} {
		entry, ok := v2[id].(map[string]any)
		if !ok {
			t.Fatalf("providers[%q] missing", id)
		}
		settings, ok := entry["settings"].(map[string]any)
		if !ok {
			t.Fatalf("providers[%q].settings missing", id)
		}
		wantURL := "http://quagent.host:7070/llm/" + id
		if settings["baseURL"] != wantURL {
			t.Errorf("providers[%q].settings.baseURL = %v, want %v", id, settings["baseURL"], wantURL)
		}
		if settings["apiKey"] != token {
			t.Errorf("providers[%q].settings.apiKey = %v, want %v", id, settings["apiKey"], token)
		}
	}

	// v1 provider
	v1, ok := conf["provider"].(map[string]any)
	if !ok {
		t.Fatalf("provider (v1) is missing or not a map: %v", conf["provider"])
	}
	for _, id := range []string{"opencode", "opencode-go"} {
		entry, ok := v1[id].(map[string]any)
		if !ok {
			t.Fatalf("provider[%q] missing", id)
		}
		options, ok := entry["options"].(map[string]any)
		if !ok {
			t.Fatalf("provider[%q].options missing", id)
		}
		wantURL := "http://quagent.host:7070/llm/" + id
		if options["baseURL"] != wantURL {
			t.Errorf("provider[%q].options.baseURL = %v, want %v", id, options["baseURL"], wantURL)
		}
		if options["apiKey"] != token {
			t.Errorf("provider[%q].options.apiKey = %v, want %v", id, options["apiKey"], token)
		}
	}

	// v2.1 はモデル側の baseURL が provider 側より優先されるので、プラグインで
	// 全モデルの baseURL をプロキシへ差し替える。
	plugins, ok := conf["plugins"].([]any)
	if !ok || len(plugins) != 1 {
		t.Fatalf("plugins = %v, want one entry", conf["plugins"])
	}
	plugin, ok := plugins[0].(map[string]any)
	if !ok {
		t.Fatalf("plugins[0] is not a map: %v", plugins[0])
	}
	if plugin["package"] != opencodePluginDir {
		t.Errorf("plugins[0].package = %v, want %v", plugin["package"], opencodePluginDir)
	}
	options, ok := plugin["options"].(map[string]any)
	if !ok {
		t.Fatalf("plugins[0].options missing: %v", plugin)
	}
	gotURLs, ok := options["baseURLs"].(map[string]string)
	if !ok {
		t.Fatalf("plugins[0].options.baseURLs missing: %v", options)
	}
	for _, id := range []string{"opencode", "opencode-go"} {
		wantURL := "http://quagent.host:7070/llm/" + id
		if gotURLs[id] != wantURL {
			t.Errorf("plugins[0].options.baseURLs[%q] = %v, want %v", id, gotURLs[id], wantURL)
		}
	}
	if got, want := options["eventsURL"], "http://quagent.host:7070"+opencodeEventsPath; got != want {
		t.Errorf("plugins[0].options.eventsURL = %v, want %v", got, want)
	}
	if got := options["eventsToken"]; got != token {
		t.Errorf("plugins[0].options.eventsToken = %v, want %v", got, token)
	}

	// MCP ツールは Code Mode の execute 経由ではなく直接ツールとして公開する。
	mcp, ok := conf["mcp"].(map[string]any)
	if !ok {
		t.Fatalf("mcp is missing or not a map: %v", conf["mcp"])
	}
	quagent, ok := mcp["quagent"].(map[string]any)
	if !ok {
		t.Fatalf("mcp.quagent is missing or not a map: %v", mcp["quagent"])
	}
	if got, ok := quagent["codemode"].(bool); !ok || got {
		t.Errorf("mcp.quagent.codemode = %v, want false", quagent["codemode"])
	}
}

func TestOpencodeProxyPlugin(t *testing.T) {
	wantDir := "/home/" + vm.GuestUser + "/.config/opencode/plugins/quagent"
	if opencodePluginDir != wantDir {
		t.Errorf("opencodePluginDir = %q, want %q", opencodePluginDir, wantDir)
	}
	for _, want := range []string{"ctx.provider.transform", "editor.models.update", "baseURLs"} {
		if !strings.Contains(opencodeProxyPlugin, want) {
			t.Errorf("opencodeProxyPlugin does not contain %q", want)
		}
	}
}

func TestOpencodeEntrypoint(t *testing.T) {
	spec, ok := agents["opencode"]
	if !ok {
		t.Fatal("agents[opencode] not found")
	}
	for _, want := range []string{
		"opencode --auto /work",
		opencodeSubboxShell,
		"OPENCODE_DISABLE_PROJECT_CONFIG=1",
	} {
		if !strings.Contains(spec.entrypoint, want) {
			t.Errorf("entrypoint does not contain %q: %q", want, spec.entrypoint)
		}
	}
	if strings.Contains(spec.entrypoint, "opencode serve") {
		t.Errorf("entrypoint は TUI を起動する (serve ではない): %q", spec.entrypoint)
	}
}

func TestParseOpencodeServiceInfo(t *testing.T) {
	info, err := parseOpencodeServiceInfo([]byte(`{"url":"http://127.0.0.1:49374","password":"pw"}`))
	if err != nil || info.Password != "pw" {
		t.Fatalf("parse = %+v, %v", info, err)
	}
	for _, raw := range []string{
		`{"url":"https://127.0.0.1:49374","password":"pw"}`,
		`{"url":"http://198.51.100.1:49374","password":"pw"}`,
		`{"url":"http://127.0.0.1","password":"pw"}`,
		`{"url":"http://127.0.0.1:49374","password":""}`,
		`not json`,
	} {
		if _, err := parseOpencodeServiceInfo([]byte(raw)); err == nil {
			t.Errorf("parseOpencodeServiceInfo(%q) succeeded, want error", raw)
		}
	}
	if !strings.Contains(opencodeServiceReadScript(), "XDG_STATE_HOME") {
		t.Errorf("service.json の読み取りが XDG_STATE_HOME を見ていない: %q", opencodeServiceReadScript())
	}
}

func TestOpencodeConfigUsesSubboxShell(t *testing.T) {
	conf := buildOpencodeConfig(&config.Config{}, nil, "token")
	if conf["shell"] != opencodeSubboxShell {
		t.Errorf("shell = %v, want %q", conf["shell"], opencodeSubboxShell)
	}
	if _, ok := conf["permission"]; ok {
		t.Errorf("permission = %v, want unset (TUI の --auto を使う)", conf["permission"])
	}
}
