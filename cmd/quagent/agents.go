package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/nananek/quagent/internal/antigravity"
	"github.com/nananek/quagent/internal/authproxy"
	"github.com/nananek/quagent/internal/codex"
	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/guestcli"
	"github.com/nananek/quagent/internal/hostsvc"
	"github.com/nananek/quagent/internal/hub"
	"github.com/nananek/quagent/internal/mcpsrv"
	"github.com/nananek/quagent/internal/vm"
)

// agentSpec は VM 内で動かすエージェントの準備と起動のしかた。
// どのエージェントも「檻の中では確認なしで勝手に動く」設定で起動する。
type agentSpec struct {
	// description は hub の MCP (list_agents) で出す短い説明。
	description string
	// setup は VM 内に設定を書く。providers は認証プロキシに登録した provider ID、
	// token は窓口の合言葉 (LLM プロキシと MCP の両方に要る)。
	setup func(g vmGuest, cfg *config.Config, providers []string, token string) error
	// entrypoint は VM の /entrypoint.sh に書く内容 (/work でエージェントを起動する)。
	// シェルから何度でも呼び戻せるよう、ここでは exec せず、終わったら戻る。
	entrypoint string
}

// DefaultAgent は特に指定がないときのエージェント。
const DefaultAgent = "opencode"

var agents = map[string]agentSpec{
	"opencode": {
		description: "VM 内で opencode serve を起動し、ブラウザの Web UI で操作する",
		setup:       setupOpencode,
		entrypoint: `#!/bin/bash
# quagent: opencode serve を起動する (Web UI はホストのプロキシから開く)
cd /work
# opencode が作る state / log / DB を既定で 0600 / 0700 にする
umask 077
# 更新確認とモデル一覧の取得は外へ出られず DNS の拒否が並ぶだけなので止める
# プロジェクト設定 (.opencode/opencode.json) から shell や plugin を差し替えられないようにする
OPENCODE_DISABLE_AUTOUPDATE=1 OPENCODE_DISABLE_MODELS_FETCH=1 \
OPENCODE_DISABLE_PROJECT_CONFIG=1 OPENCODE_CONFIG_PROJECT_DISABLE=1 \
OPENCODE_SERVER_PASSWORD="$(cat "$HOME/` + opencodeServerPasswordRelPath + `")" \
SHELL=` + opencodeSubboxShell + ` opencode serve --hostname 127.0.0.1 --port ` + opencodeServerGuestPort + `
`,
	},
	"claude": {
		description: "VM 内で Claude Code を自動起動する",
		setup:       setupClaude,
		entrypoint: `#!/bin/bash
# quagent: エージェントを起動する (終了したあと ↑ で呼び戻せる)
cd /work
claude --dangerously-skip-permissions`,
	},
	"agy": {
		description: "VM 内で Antigravity CLI (agy) を自動起動する",
		setup:       setupAgy,
		entrypoint: `#!/bin/bash
# quagent: エージェントを起動する (終了したあと ↑ で呼び戻せる)
cd /work
if [ -f ~/.gemini/antigravity-cli/env.sh ]; then
  . ~/.gemini/antigravity-cli/env.sh
fi
agy --dangerously-skip-permissions ${AGY_FLAGS:-}`,
	},
	"codex": {
		description: "VM 内で Codex CLI を自動起動する",
		setup:       setupCodex,
		entrypoint: `#!/bin/bash
# quagent: エージェントを起動する (終了したあと ↑ で呼び戻せる)
cd /work
if [ -f ~/.codex/env.sh ]; then
  . ~/.codex/env.sh
fi
codex --dangerously-bypass-approvals-and-sandbox ${CODEX_FLAGS:-}`,
	},
	"none": {
		description: "VM 内ではエージェントを自動起動せず、API 中継も提供しない (remote login と組み合わせて使う)",
		setup:       setupNone,
		entrypoint: `#!/bin/bash
# quagent: エージェントを自動起動しない (API 中継なし)
cd /work
echo "エージェントは自動起動しません。必要なコマンドはこのシェルから実行してください。"
exec bash -i`,
	},
}

// NoneAgent は API 中継を提供しないことを表すエージェント名。エージェントを
// 自動起動しない代わりに、remote login (runOpts.Remote) で VM へ入る。
const NoneAgent = "none"

// RemoteAgent は廃止した旧エージェント名。カタログには無く、指定されたら
// 移行先を示すエラーを返すためにだけ残す。
const RemoteAgent = "remote"

// IsRemoteAgent はエージェントが廃止した remote agent モードかを返す。
func IsRemoteAgent(name string) bool { return name == RemoteAgent }

// validateAgentSelection はエージェント (API 中継) と remote login の
// 組み合わせを確かめる。廃止した remote は移行先を示して弾き、中継も
// remote login も無い VM は意味を持たないので弾く。
func validateAgentSelection(agent string, remote bool) error {
	if IsRemoteAgent(agent) {
		return fmt.Errorf("agent の %q は廃止した (エージェントを自動起動しない場合は %q を指定し、remote login は --remote で有効にする)", RemoteAgent, NoneAgent)
	}
	if agent == NoneAgent && !remote {
		return fmt.Errorf("agent が %q のときは --remote が必要 (API 中継も remote login も無い VM は起動できない)", NoneAgent)
	}
	return nil
}

// setupNone は何もしない (エージェント個別の設定を書かない)。
func setupNone(g vmGuest, cfg *config.Config, providers []string, token string) error {
	return nil
}

// setupRemoteAgent は remote login で入ってきた利用者向けに、CLI トークンと
// スキルを VM に置く。LLM プロキシやエージェント個別の設定は書かない。
// エージェントの選択とは独立に、remote login が有効なときに呼ぶ。
func setupRemoteAgent(g vmGuest, cfg *config.Config, providers []string, token string) error {
	if err := g.writeFile("~/.quagent/skills/remote-agent/SKILL.md", []byte(guestcli.Skill)); err != nil {
		return fmt.Errorf("remote agent のスキルを書けない: %w", err)
	}
	script := `umask 077 && mkdir -p ~/.quagent && cat > ~/.quagent/remote-token`
	if out, err := g.sh(script, strings.NewReader(token)); err != nil {
		return fmt.Errorf("remote agent のトークンを書けない: %v: %s", err, out)
	}
	return nil
}

// paneCommand はエージェントのペインで実行するコマンド。エージェントが終わったら
// シェルに落とし、↑ で /entrypoint.sh を呼び戻せるようにする (非ログインの対話
// シェルなので ~/.bashrc が確実に読まれる)。
const paneCommand = "/entrypoint.sh; exec bash -i"

// historyMarker は ~/.bashrc への追記が済んでいるかの目印。
const historyMarker = "quagent: エージェントを終了したあと"

// historySnippet は作業ユーザーの ~/.bashrc に追記する。対話シェルが始まるとき、
// 履歴を読んだあとの最初のプロンプトで /entrypoint.sh を履歴の先頭に入れるので、
// エージェントを終了したあと ↑ を押すだけで呼び戻せる。追記は 1 回だけで、
// 元の PROMPT_COMMAND があれば戻す。
const historySnippet = `# quagent: エージェントを終了したあと、↑ で /entrypoint.sh を呼び戻せるようにする
if [ -n "$PS1" ] && [ -z "$QUAGENT_HISTORY_SEEDED" ]; then
  QUAGENT_HISTORY_SEEDED=1
  __quagent_prompt_command="$PROMPT_COMMAND"
  quagent_seed_history() {
    history -s /entrypoint.sh
    PROMPT_COMMAND="$__quagent_prompt_command"
    unset __quagent_prompt_command
    unset -f quagent_seed_history
  }
  PROMPT_COMMAND=quagent_seed_history
fi`

// setupHistory は ~/.bashrc に上の仕掛けを 1 回だけ追記する (何度呼んでも増えない)。
func setupHistory(g vmGuest) error {
	script := `grep -qF ` + shellQuote(historyMarker) + ` ~/.bashrc 2>/dev/null || cat >> ~/.bashrc <<'QUAGENT_HISTORY'
` + historySnippet + `
QUAGENT_HISTORY`
	if out, err := g.sh(script, nil); err != nil {
		return fmt.Errorf("~/.bashrc に履歴の仕掛けを書けない: %v: %s", err, out)
	}
	return nil
}

// agentNames はエージェント名の一覧を返す。
func agentNames() []string {
	var names []string
	for n := range agents {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// AgentCatalog は hub の MCP (list_agents) へ渡すエージェントの一覧を、
// 名前順に返す。Default は DefaultAgent のものだけ立てる。
func AgentCatalog() []hub.AgentInfo {
	names := agentNames()
	out := make([]hub.AgentInfo, 0, len(names))
	for _, n := range names {
		out = append(out, hub.AgentInfo{
			Name: n, Description: agents[n].description, Default: n == DefaultAgent,
		})
	}
	return out
}

func guestMCPURL() string { return hostsvc.GuestOrigin() + mcpsrv.Path }

// opencodePluginDir は opencode に読ませるプラグインの置き場 (VM 内の絶対パス)。
const opencodePluginDir = "/home/" + vm.GuestUser + "/.config/opencode/plugins/quagent"

// opencodeSubboxShell は opencode の shell / terminal ツールが起動するシェルの入口。
// 子プロセスはここから subbox の名前空間・マスク・Landlock・seccomp を継承する。
const opencodeSubboxShell = "/usr/local/bin/quagent-subbox-shell"

// opencodeServerPasswordRelPath は VM の作業ユーザーのホーム配下に置く
// opencode serve のパスワードファイル。起動のたびにホストが生成して 0600 で書く。
const opencodeServerPasswordRelPath = ".quagent/opencode-server-password"

// opencodeServerGuestPort は VM 内で opencode serve が loopback に待ち受けるポート。
const opencodeServerGuestPort = "4096"

// opencodeProxyPlugin は provider の baseURL 差し替えと、opencode 本体の
// ファイル系ツール (read/edit/grep 等) から機密パスを守るツールフィルター。
// 保護パスの定義は internal/sandbox の ProtectedPathsSpec が単一の出所。

// buildOpencodeConfig は opencode.json の設定オブジェクトを組み立てる。
// OpenCode v2 の providers (<id>.settings) と v1 の provider (<id>.options) の
// 両方を出力し、新旧どちらのバージョンでもプロキシ経由で動くようにする。
func buildOpencodeConfig(cfg *config.Config, providers []string, token string) map[string]any {
	provV1 := map[string]any{}
	provV2 := map[string]any{}
	baseURLs := map[string]string{}
	for _, id := range providers {
		u := authproxy.GuestBaseURL(hostsvc.GuestOrigin(), id)
		baseURLs[id] = u
		provV1[id] = map[string]any{"options": map[string]any{
			"baseURL": u,
			"apiKey":  token,
		}}
		provV2[id] = map[string]any{"settings": map[string]any{
			"baseURL": u,
			"apiKey":  token,
		}}
	}
	conf := map[string]any{
		"$schema":    "https://opencode.ai/config.json",
		"autoupdate": false,
		"update":     "disable",
		"shell":      opencodeSubboxShell,
		// serve には --auto が無いため、TUI の --auto と同じく明示 deny 以外を
		// 自動許可する設定を入れる。
		"permission": "allow",
		"provider":   provV1,
		"providers":  provV2,
		"plugins": []any{map[string]any{
			"package": opencodePluginDir,
			"options": map[string]any{
				"baseURLs":    baseURLs,
				"eventsURL":   hostsvc.GuestOrigin() + opencodeEventsPath,
				"eventsToken": token,
			},
		}},
		// MCP ツールを Code Mode の execute 内ではなく直接ツールとして公開する
		// (codemode: false)。モデルが新しいセッションで execute を見失っても
		// create_pull_request などを確実に呼べるようにする。
		"mcp": map[string]any{
			"quagent": map[string]any{"type": "remote", "url": guestMCPURL(), "enabled": true, "codemode": false, "oauth": false,
				"headers": map[string]string{"Authorization": "Bearer " + token}},
		},
	}
	if cfg != nil && cfg.Opencode.Model != "" {
		conf["model"] = cfg.Opencode.Model
	}
	return conf
}

// setupOpencode は opencode が provider を認証プロキシ経由で使い、quagent の MCP を
// 使うよう設定する。apiKey は窓口の合言葉 (本物の鍵はプロキシが host 側で付け替える)。
func setupOpencode(g vmGuest, cfg *config.Config, providers []string, token string) error {
	if err := g.writeFile("~/.config/opencode/plugins/quagent/index.ts", []byte(opencodeProxyPlugin)); err != nil {
		return fmt.Errorf("opencode のプロキシプラグインを書けない: %w", err)
	}
	conf := buildOpencodeConfig(cfg, providers, token)
	return writeJSON(g, "~/.config/opencode/opencode.json", conf)
}

// claudeProvider は Claude Code に使わせる provider ID (Anthropic API)。
const claudeProvider = "anthropic"

// setupClaude は Claude Code が Anthropic API を認証プロキシ経由で使い、quagent の
// MCP を使うよう設定する。鍵の代わりに窓口の合言葉を、API キーなら apiKeyHelper で、
// サブスクリプションならトークン (CLAUDE_CODE_OAUTH_TOKEN) として渡す。初回の
// 案内・作業ディレクトリの信頼・権限確認の省略の確認は済ませておく。
func setupClaude(g vmGuest, cfg *config.Config, providers []string, token string) error {
	if !slices.Contains(providers, claudeProvider) {
		return fmt.Errorf("Claude Code を使うには config.json の providers に %q (Anthropic API) を設定する", claudeProvider)
	}
	env := map[string]string{
		"ANTHROPIC_BASE_URL":                       authproxy.GuestBaseURL(hostsvc.GuestOrigin(), claudeProvider),
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
		"DISABLE_AUTOUPDATER":                      "1",
	}
	settings := map[string]any{"env": env}
	if plan := cfg.Claude.Subscription; plan != "" {
		if !slices.Contains([]string{"pro", "max", "team", "enterprise"}, plan) {
			return fmt.Errorf("claude.subscription は pro / max / team / enterprise のどれか: %q", plan)
		}
		// Claude Code は Authorization: Bearer <合言葉> で送り、プロキシが本物のトークンに付け替える
		p := cfg.Providers[claudeProvider]
		if !strings.EqualFold(p.HeaderName(), "Authorization") || p.HeaderPrefix() != "Bearer " {
			return fmt.Errorf("claude.subscription では providers の %q に header / prefix を指定しない (既定の Authorization: Bearer で付ける)", claudeProvider)
		}
		env["CLAUDE_CODE_OAUTH_TOKEN"] = token
		// トークンを環境変数で渡すとプランを問い合わせないので、表示用に教える
		env["CLAUDE_CODE_SUBSCRIPTION_TYPE"] = plan
	} else {
		settings["apiKeyHelper"] = "echo " + token
	}
	if cfg.Claude.Model != "" {
		settings["model"] = cfg.Claude.Model
	}
	if theme := claudeTheme(cfg); theme != "" {
		settings["theme"] = theme
	}
	if err := writeJSON(g, "~/.claude/settings.json", settings); err != nil {
		return err
	}
	state := map[string]any{
		"hasCompletedOnboarding":        true,
		"bypassPermissionsModeAccepted": true,
		"projects": map[string]any{
			"/work": map[string]any{"hasTrustDialogAccepted": true},
		},
		"mcpServers": map[string]any{
			"quagent": map[string]any{"type": "http", "url": guestMCPURL(),
				"headers": map[string]string{"Authorization": "Bearer " + token}},
		},
	}
	return writeJSON(g, "~/.claude.json", state)
}

// claudeTheme は VM 内の Claude Code のカラーテーマを返す。config の claude.theme が
// あればそれ、無ければ host の Claude Code の設定のもの (読めなければ空)。
func claudeTheme(cfg *config.Config) string {
	if cfg.Claude.Theme != "" {
		return cfg.Claude.Theme
	}
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".claude")
	}
	b, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		return ""
	}
	var host struct {
		Theme string `json:"theme"`
	}
	if json.Unmarshal(b, &host) != nil {
		return ""
	}
	return host.Theme
}

func writeJSON(g vmGuest, path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := g.writeFile(path, b); err != nil {
		return err
	}
	// 窓口の合言葉が入っているので、作業ユーザー以外には読ませない
	if out, err := g.sh("chmod 600 "+path, nil); err != nil {
		return fmt.Errorf("%s の権限を変えられない: %v: %s", path, err, out)
	}
	return nil
}

// agyProvider は agy に使わせる provider ID (Gemini API)。
const agyProvider = "gemini"

// setupAgy は agy (Antigravity CLI) が Gemini API を認証プロキシ経由で使い、
// quagent の MCP を使うよう設定する。
func setupAgy(g vmGuest, cfg *config.Config, providers []string, token string) error {
	if cfg.Agy.Subscription {
		return setupAgySubscription(g, cfg, token)
	}
	if !slices.Contains(providers, agyProvider) {
		return fmt.Errorf("agy を使うには config.json の providers に %q (Gemini API) を設定する", agyProvider)
	}
	settings := map[string]any{
		"modelProvider":     "gemini",
		"trustedWorkspaces": []string{"/work"},
	}
	if cs := agyColorScheme(cfg); cs != "" {
		settings["colorScheme"] = cs
	}
	if err := writeJSON(g, "~/.gemini/antigravity-cli/settings.json", settings); err != nil {
		return err
	}
	mcpConf := agyMCPConf(token)
	if err := writeJSON(g, "~/.gemini/config/mcp_config.json", mcpConf); err != nil {
		return err
	}
	_ = writeJSON(g, "~/.gemini/antigravity-cli/mcp_config.json", mcpConf)

	envLines := []string{
		fmt.Sprintf("export GEMINI_API_KEY=%s", shellQuote(token)),
		fmt.Sprintf("export GOOGLE_GEMINI_BASE_URL=%s", shellQuote(authproxy.GuestBaseURL(hostsvc.GuestOrigin(), agyProvider))),
	}
	if cfg.Agy.Model != "" {
		envLines = append(envLines, fmt.Sprintf("export AGY_FLAGS=%s", shellQuote("--model "+cfg.Agy.Model)))
	}
	envPath := "~/.gemini/antigravity-cli/env.sh"
	if err := g.writeFile(envPath, []byte(strings.Join(envLines, "\n")+"\n")); err != nil {
		return err
	}
	if out, err := g.sh("chmod 600 "+envPath, nil); err != nil {
		return fmt.Errorf("%s の権限を変えられない: %v: %s", envPath, err, out)
	}

	marker := "quagent: agy env"
	script := `grep -qF ` + shellQuote(marker) + ` ~/.bashrc 2>/dev/null || cat >> ~/.bashrc <<'AGY_ENV'
# ` + marker + `
if [ -f ~/.gemini/antigravity-cli/env.sh ]; then
  . ~/.gemini/antigravity-cli/env.sh
fi
AGY_ENV`
	if out, err := g.sh(script, nil); err != nil {
		return fmt.Errorf("~/.bashrc に agy 環境変数を書けない: %v: %s", err, out)
	}
	return nil
}

// agyMCPConf は quagent の MCP を使うための agy の MCP 設定を返す。
func agyMCPConf(token string) map[string]any {
	return map[string]any{
		"mcpServers": map[string]any{
			"quagent": map[string]any{
				"disabled":  false,
				"serverUrl": guestMCPURL(),
				"headers": map[string]string{
					"Authorization": "Bearer " + token,
				},
			},
		},
	}
}

// agyColorScheme は VM 内の agy (Antigravity CLI) のカラースキームを返す。config の
// agy.color_scheme があればそれ、無ければ host の agy の設定のもの (読めなければ空)。
func agyColorScheme(cfg *config.Config) string {
	if cfg.Agy.ColorScheme != "" {
		return cfg.Agy.ColorScheme
	}
	dir := os.Getenv("AGY_CONFIG_DIR")
	if dir == "" {
		dir = os.Getenv("GEMINI_CONFIG_DIR")
	}
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".gemini", "antigravity-cli")
	}
	b, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		return ""
	}
	var host struct {
		ColorScheme string `json:"colorScheme"`
	}
	if json.Unmarshal(b, &host) != nil {
		return ""
	}
	return host.ColorScheme
}

// agyRefreshSource は host の agy のサブスクリプション用の長期 refresh_token の
// 取り出し方を config から作る。未指定ならトークンファイルを読む。
func agyRefreshSource(cfg *config.Config) antigravity.RefreshSource {
	return antigravity.RefreshSource{
		Env:     cfg.Agy.RefreshTokenEnv,
		File:    cfg.Agy.RefreshTokenFile,
		Command: cfg.Agy.RefreshTokenCommand,
	}
}

// setupAgySubscription は agy が host のサブスクリプション (OAuth ログイン) を
// 認証プロキシ経由で使うよう設定する。API キーは要らない。guest の agy は普段の
// OAuth 経路で動くが、向き先 (CLOUD_CODE_URL) だけプロキシに向け、送ってきた合言葉は
// host 側で作り直した短命トークンに付け替える。起動直後の 1 回 (ユーザー情報の確認)
// だけは guest から直接 Google に行くので、そのぶんの本物 (1 時間もの) を guest の
// トークンファイルに書く (0600。長期の refresh_token は host から出さない)。
func setupAgySubscription(g vmGuest, cfg *config.Config, token string) error {
	if cfg.Agy.Seed == "" {
		return fmt.Errorf("agy のサブスクリプションの種が無い (host で agy にログインしていない)")
	}
	seed := cfg.Agy.Seed
	settings := map[string]any{
		"trustedWorkspaces": []string{"/work"},
	}
	if cs := agyColorScheme(cfg); cs != "" {
		settings["colorScheme"] = cs
	}
	if err := writeJSON(g, "~/.gemini/antigravity-cli/settings.json", settings); err != nil {
		return err
	}
	onboarding := map[string]any{
		"consumerOnboardingComplete":   true,
		"enterpriseOnboardingComplete": false,
		"onboardingComplete":           true,
	}
	if err := writeJSON(g, "~/.gemini/antigravity-cli/cache/onboarding.json", onboarding); err != nil {
		return err
	}
	tok := map[string]any{
		"token": map[string]any{
			"access_token":  seed,
			"token_type":    "Bearer",
			"refresh_token": "quagent",
			// guest 側の更新を起こさないよう遠い未来にしておく (中身は 1 時間もの。
			// 推論はすべてプロキシ経由で新しいものを使うので問題ない)。
			"expiry": time.Now().Add(10 * 365 * 24 * time.Hour).Format(time.RFC3339),
		},
		"auth_method": "consumer",
		"id_token":    "quagent",
	}
	if err := writeJSON(g, "~/.gemini/antigravity-cli/antigravity-oauth-token", tok); err != nil {
		return err
	}
	mcpConf := agyMCPConf(token)
	if err := writeJSON(g, "~/.gemini/config/mcp_config.json", mcpConf); err != nil {
		return err
	}
	_ = writeJSON(g, "~/.gemini/antigravity-cli/mcp_config.json", mcpConf)

	envLines := []string{
		fmt.Sprintf("export CLOUD_CODE_URL=%s", shellQuote(authproxy.GuestBaseURL(hostsvc.GuestOrigin(), antigravity.ProviderID))),
		"export DISABLE_AUTOUPDATER=1",
	}
	if cfg.Agy.Model != "" {
		envLines = append(envLines, fmt.Sprintf("export AGY_FLAGS=%s", shellQuote("--model "+cfg.Agy.Model)))
	}
	envPath := "~/.gemini/antigravity-cli/env.sh"
	if err := g.writeFile(envPath, []byte(strings.Join(envLines, "\n")+"\n")); err != nil {
		return err
	}
	if out, err := g.sh("chmod 600 "+envPath, nil); err != nil {
		return fmt.Errorf("%s の権限を変えられない: %v: %s", envPath, err, out)
	}

	marker := "quagent: agy env"
	script := `grep -qF ` + shellQuote(marker) + ` ~/.bashrc 2>/dev/null || cat >> ~/.bashrc <<'AGY_ENV'
# ` + marker + `
if [ -f ~/.gemini/antigravity-cli/env.sh ]; then
  . ~/.gemini/antigravity-cli/env.sh
fi
AGY_ENV`
	if out, err := g.sh(script, nil); err != nil {
		return fmt.Errorf("~/.bashrc に agy 環境変数を書けない: %v: %s", err, out)
	}
	return nil
}

// codexProvider は codex (API キー利用時) に使わせる provider ID (OpenAI API)。
const codexProvider = "openai"

// codexRefreshSource は host の codex のサブスクリプション用の長期 refresh_token の
// 取り出し方を config から作る。未指定ならトークンファイルを読む。
func codexRefreshSource(cfg *config.Config) codex.RefreshSource {
	return codex.RefreshSource{
		Env:     cfg.Codex.RefreshTokenEnv,
		File:    cfg.Codex.RefreshTokenFile,
		Command: cfg.Codex.RefreshTokenCommand,
	}
}

// codexConfigTOML は codex の ~/.codex/config.toml の内容を作る。
func codexConfigTOML(model, mcpURL string) string {
	var b strings.Builder
	if model != "" {
		b.WriteString(fmt.Sprintf("model = %q\n\n", model))
	}
	b.WriteString("[mcp_servers.quagent]\n")
	b.WriteString(fmt.Sprintf("url = %q\n", mcpURL))
	b.WriteString("bearer_token_env_var = \"QUAGENT_TOKEN\"\n")
	return b.String()
}

// setupCodex は codex (OpenAI Codex CLI) が OpenAI API または ChatGPT サブスクリプションを
// 認証プロキシ経由で使い、quagent の MCP を使うよう設定する。
func setupCodex(g vmGuest, cfg *config.Config, providers []string, token string) error {
	if cfg.Codex.Subscription {
		return setupCodexSubscription(g, cfg, token)
	}
	if !slices.Contains(providers, codexProvider) {
		return fmt.Errorf("codex を使うには config.json の providers に %q (OpenAI API) を設定する", codexProvider)
	}
	return setupCodexAPIKey(g, cfg, token)
}

func setupCodexAPIKey(g vmGuest, cfg *config.Config, token string) error {
	tomlContent := codexConfigTOML(cfg.Codex.Model, guestMCPURL())
	if err := g.writeFile("~/.codex/config.toml", []byte(tomlContent)); err != nil {
		return err
	}
	if out, err := g.sh("chmod 600 ~/.codex/config.toml", nil); err != nil {
		return fmt.Errorf("~/.codex/config.toml の権限を変えられない: %v: %s", err, out)
	}

	auth := map[string]any{
		"auth_mode":      "apikey",
		"openai_api_key": token,
	}
	if err := writeJSON(g, "~/.codex/auth.json", auth); err != nil {
		return err
	}

	envLines := []string{
		fmt.Sprintf("export QUAGENT_TOKEN=%s", shellQuote(token)),
		fmt.Sprintf("export OPENAI_BASE_URL=%s", shellQuote(authproxy.GuestBaseURL(hostsvc.GuestOrigin(), codexProvider))),
		fmt.Sprintf("export OPENAI_API_KEY=%s", shellQuote(token)),
	}
	if cfg.Codex.Model != "" {
		envLines = append(envLines, fmt.Sprintf("export CODEX_FLAGS=%s", shellQuote("--model "+cfg.Codex.Model)))
	}
	envPath := "~/.codex/env.sh"
	if err := g.writeFile(envPath, []byte(strings.Join(envLines, "\n")+"\n")); err != nil {
		return err
	}
	if out, err := g.sh("chmod 600 "+envPath, nil); err != nil {
		return fmt.Errorf("%s の権限を変えられない: %v: %s", envPath, err, out)
	}

	marker := "quagent: codex env"
	script := `grep -qF ` + shellQuote(marker) + ` ~/.bashrc 2>/dev/null || cat >> ~/.bashrc <<'CODEX_ENV'
# ` + marker + `
if [ -f ~/.codex/env.sh ]; then
  . ~/.codex/env.sh
fi
CODEX_ENV`
	if out, err := g.sh(script, nil); err != nil {
		return fmt.Errorf("~/.bashrc に codex 環境変数を書けない: %v: %s", err, out)
	}
	return nil
}

func setupCodexSubscription(g vmGuest, cfg *config.Config, token string) error {
	tomlContent := codexConfigTOML(cfg.Codex.Model, guestMCPURL())
	if err := g.writeFile("~/.codex/config.toml", []byte(tomlContent)); err != nil {
		return err
	}
	if out, err := g.sh("chmod 600 ~/.codex/config.toml", nil); err != nil {
		return fmt.Errorf("~/.codex/config.toml の権限を変えられない: %v: %s", err, out)
	}

	auth := map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token":  token,
			"refresh_token": "quagent",
			"id_token":      "quagent",
			"account_id":    cfg.Codex.AccountID,
		},
	}
	if err := writeJSON(g, "~/.codex/auth.json", auth); err != nil {
		return err
	}

	envLines := []string{
		fmt.Sprintf("export QUAGENT_TOKEN=%s", shellQuote(token)),
		fmt.Sprintf("export CHATGPT_BASE_URL=%s", shellQuote(authproxy.GuestBaseURL(hostsvc.GuestOrigin(), codex.ProviderID))),
		fmt.Sprintf("export OPENAI_BASE_URL=%s", shellQuote(authproxy.GuestBaseURL(hostsvc.GuestOrigin(), codex.ProviderID))),
		fmt.Sprintf("export OPENAI_API_KEY=%s", shellQuote(token)),
		"export DISABLE_AUTOUPDATER=1",
	}
	if cfg.Codex.Model != "" {
		envLines = append(envLines, fmt.Sprintf("export CODEX_FLAGS=%s", shellQuote("--model "+cfg.Codex.Model)))
	}
	envPath := "~/.codex/env.sh"
	if err := g.writeFile(envPath, []byte(strings.Join(envLines, "\n")+"\n")); err != nil {
		return err
	}
	if out, err := g.sh("chmod 600 "+envPath, nil); err != nil {
		return fmt.Errorf("%s の権限を変えられない: %v: %s", envPath, err, out)
	}

	marker := "quagent: codex env"
	script := `grep -qF ` + shellQuote(marker) + ` ~/.bashrc 2>/dev/null || cat >> ~/.bashrc <<'CODEX_ENV'
# ` + marker + `
if [ -f ~/.codex/env.sh ]; then
  . ~/.codex/env.sh
fi
CODEX_ENV`
	if out, err := g.sh(script, nil); err != nil {
		return fmt.Errorf("~/.bashrc に codex 環境変数を書けない: %v: %s", err, out)
	}
	return nil
}
