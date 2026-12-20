package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDiscordPolicyDefaults は未設定なら無効で、接続先の既定が本物の Discord に
// なることを確かめる。noticord などは api_base_url を明示したときだけ使う。
func TestDiscordPolicyDefaults(t *testing.T) {
	var p *DiscordPolicy
	if p.Configured() {
		t.Fatal("nil は未設定のはず")
	}
	if got := p.BaseURLResolved(); got != DefaultDiscordAPIBaseURL {
		t.Errorf("BaseURLResolved() = %q, want %q", got, DefaultDiscordAPIBaseURL)
	}
	if got := p.ChannelIDResolved(); got != "" {
		t.Errorf("ChannelIDResolved() = %q, want empty", got)
	}

	p = &DiscordPolicy{}
	if p.Configured() {
		t.Fatal("空の設定は未設定のはず")
	}
	if got := p.BaseURLResolved(); got != "https://discord.com/api/v10" {
		t.Errorf("既定の接続先が本物の Discord でない: %q", got)
	}

	p = &DiscordPolicy{BotTokenEnv: "DISCORD_BOT_TOKEN", ChannelID: " 12345 "}
	if !p.Configured() {
		t.Fatal("トークンとチャンネルがあれば有効")
	}
	if got := p.ChannelIDResolved(); got != "12345" {
		t.Errorf("ChannelIDResolved() = %q, want 12345", got)
	}
	// 空の APIBaseURL は本物の Discord、指定すれば互換サービス。
	if got := p.BaseURLResolved(); got != DefaultDiscordAPIBaseURL {
		t.Errorf("既定の接続先: %q", got)
	}
	p.APIBaseURL = " http://127.0.0.1:8080/api/v10/ "
	if got := p.BaseURLResolved(); got != "http://127.0.0.1:8080/api/v10" {
		t.Errorf("互換サービスの接続先: %q", got)
	}
}

func TestDiscordPolicyValidate(t *testing.T) {
	valid := []*DiscordPolicy{
		nil,
		{},
		{BotTokenEnv: "DISCORD_BOT_TOKEN", ChannelID: "12345"},
		{BotTokenFile: "/tmp/token", ChannelID: "999", APIBaseURL: "http://127.0.0.1:8080/api/v10"},
		{BotTokenCommand: []string{"pass", "show", "quagent/discord-bot"}, ChannelID: "999", APIBaseURL: "https://example.com/api/v10"},
	}
	for i, p := range valid {
		if err := p.validate(); err != nil {
			t.Errorf("valid[%d] %+v: %v", i, p, err)
		}
	}

	invalid := []*DiscordPolicy{
		{ChannelID: "12345"},
		{BotTokenEnv: "DISCORD_BOT_TOKEN"},
		{BotTokenEnv: "DISCORD_BOT_TOKEN", ChannelID: "12 34"},
		{BotTokenEnv: "DISCORD_BOT_TOKEN", ChannelID: "12/34"},
		{BotTokenEnv: "DISCORD_BOT_TOKEN", ChannelID: "123\n4"},
		{BotTokenEnv: "DISCORD_BOT_TOKEN", ChannelID: "123", BotTokenCommand: []string{""}},
		{BotTokenEnv: "DISCORD_BOT_TOKEN", ChannelID: "123", APIBaseURL: "ftp://example.com"},
		{BotTokenEnv: "DISCORD_BOT_TOKEN", ChannelID: "123", APIBaseURL: "https://example.com/api/v10?x=1"},
		{BotTokenEnv: "DISCORD_BOT_TOKEN", ChannelID: "123", APIBaseURL: "https://user:pass@example.com/api/v10"},
	}
	for i, p := range invalid {
		if err := p.validate(); err == nil {
			t.Errorf("invalid[%d] %+v: error expected", i, p)
		}
	}
}

func TestDiscordPolicyBotToken(t *testing.T) {
	t.Setenv("TEST_QUAGENT_DISCORD_TOKEN", " env-token ")
	p := &DiscordPolicy{BotTokenEnv: "TEST_QUAGENT_DISCORD_TOKEN", ChannelID: "1"}
	tok, err := p.BotToken()
	if err != nil || tok != "env-token" {
		t.Fatalf("BotToken() = %q, %v; want env-token", tok, err)
	}

	file := filepath.Join(t.TempDir(), "bot-token")
	if err := os.WriteFile(file, []byte(" file-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p = &DiscordPolicy{BotTokenFile: file, ChannelID: "1"}
	if tok, err := p.BotToken(); err != nil || tok != "file-token" {
		t.Fatalf("file BotToken() = %q, %v", tok, err)
	}

	p = &DiscordPolicy{BotTokenCommand: []string{"echo", "cmd-token"}, ChannelID: "1"}
	if tok, err := p.BotToken(); err != nil || tok != "cmd-token" {
		t.Fatalf("command BotToken() = %q, %v", tok, err)
	}

	p = &DiscordPolicy{ChannelID: "1"}
	if _, err := p.BotToken(); err == nil {
		t.Fatal("取り出し方が無いのに成功した")
	}
}

// TestConfigDiscordJSON は設定ファイルの discord セクションが読み込まれ、
// 接続先を省略したときに本物の Discord のままになることを確かめる。
func TestConfigDiscordJSON(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	cfgFile := filepath.Join(tmp, "quagent", "config.json")
	if err := os.MkdirAll(filepath.Dir(cfgFile), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgFile, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write(map[string]any{
		"discord": map[string]any{
			"bot_token_env": "DISCORD_BOT_TOKEN",
			"channel_id":    "1234567890",
		},
	})
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Discord == nil || !cfg.Discord.Configured() {
		t.Fatalf("discord が読み込まれていない: %+v", cfg.Discord)
	}
	if got := cfg.Discord.BaseURLResolved(); got != DefaultDiscordAPIBaseURL {
		t.Errorf("既定の接続先: %q", got)
	}

	// api_base_url を指定したときだけ互換サービスへ向く。
	write(map[string]any{
		"discord": map[string]any{
			"bot_token_env": "DISCORD_BOT_TOKEN",
			"channel_id":    "1234567890",
			"api_base_url":  "http://127.0.0.1:8080/api/v10",
		},
	})
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Discord.BaseURLResolved(); got != "http://127.0.0.1:8080/api/v10" {
		t.Errorf("api_base_url が使われていない: %q", got)
	}

	// 片方だけの設定はエラー。
	write(map[string]any{"discord": map[string]any{"channel_id": "123"}})
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "discord") {
		t.Fatalf("片方だけの discord 設定が通った: %v", err)
	}

	// discord が無ければ従来どおり読み込める。
	if err := os.WriteFile(cfgFile, []byte(`{"providers":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load()
	if err != nil {
		t.Fatalf("discord 未設定で失敗した: %v", err)
	}
	if cfg.Discord != nil {
		t.Fatalf("discord が nil でない: %+v", cfg.Discord)
	}
}
