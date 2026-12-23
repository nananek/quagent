// Package config はユーザー設定 (~/.config/quagent/config.json) を読む。
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/nananek/quagent/internal/headerpolicy"
	"github.com/nananek/quagent/internal/homepath"
	"github.com/nananek/quagent/internal/paths"
	"github.com/nananek/quagent/internal/sandbox"
)

// Config はユーザー設定全体。
type Config struct {
	// Providers は認証プロキシ経由で guest に使わせる LLM API。キーは provider ID
	// (opencode の provider ID と揃える)。
	Providers map[string]Provider `json:"providers"`
	// ToolServers は OpenAPI で公開された外部のツールサーバー (Open WebUI のツール
	// サーバーなど)。host が OpenAPI 仕様を読んで MCP のツールに変換し、guest の
	// エージェントに使わせる。キーはツール名の前置きになる名前。
	ToolServers map[string]ToolServer `json:"tool_servers,omitempty"`
	// MCPServers は外部の MCP サーバー。host が MCP クライアントとして接続し、
	// そのツールを組み込み MCP と remote agent 用 CLI の両方へ中継する。
	// キーはツール名の前置きになる名前で、tool_servers と重ねられない。
	MCPServers map[string]MCPServer `json:"mcp_servers,omitempty"`
	// Opencode は VM 内の opencode の設定。
	Opencode Opencode `json:"opencode"`
	// Claude は VM 内の Claude Code の設定。
	Claude Claude `json:"claude"`
	// Agy は VM 内の agy (Antigravity CLI) の設定。
	Agy Agy `json:"agy"`
	// Codex は VM 内の codex (OpenAI Codex CLI) の設定。
	Codex Codex `json:"codex"`
	// PR は PR 作成の設定。
	PR PR `json:"pr"`
	// Clipboard は VM が OSC 52 で書き込もうとした中身 (承認したもの) の入れ方。
	Clipboard Clipboard `json:"clipboard"`
	// HeaderPolicy は VM から外へ出るリクエストのヘッダや本文を絞り、User-Agent を固定する
	// 設定 (LLM 認証プロキシは対象外。プロバイダごとに必要なヘッダがあるため)。
	// 有効にすると HTTPS を終端して平文に戻す (使い捨て CA を使う)。未指定なら何もしない。
	HeaderPolicy *headerpolicy.Policy `json:"header_policy,omitempty"`
	// Approval は承認待ちのタイムアウトと、拒否・タイムアウト後の再申請禁止期間の設定。
	// 未指定なら既定 (どちらも 10 分)。
	Approval *ApprovalPolicy `json:"approval,omitempty"`
	// ContentGuard は秘密情報・認証情報の漏洩防止 (DLP) 検査の設定。
	// 未指定なら既定で有効。
	ContentGuard *ContentGuardPolicy `json:"content_guard,omitempty"`
	// Sandbox は VM の中のコマンドにかける seccomp / Landlock の設定。
	// 未指定なら既定 (compat で有効)。
	Sandbox *sandbox.Policy `json:"sandbox,omitempty"`
	// QemuSandbox はホスト側 QEMU プロセスにかけるサンドボックスの設定。
	// 未指定なら既定で有効。
	QemuSandbox *QemuSandboxPolicy `json:"qemu_sandbox,omitempty"`
	// Resources はホスト側の計算資源 (ストレージ、CPU、メモリ、I/O) の保護設定。
	Resources *ResourcePolicy `json:"resources,omitempty"`
	// Cache は Docker および言語パッケージ向けの Pull-through キャッシュ設定。
	// 未指定なら既定で有効。
	Cache *CachePolicy `json:"cache,omitempty"`
	// Hub は Web 遠隔操作 (hub) の設定。未指定なら無効。
	Hub *HubPolicy `json:"hub,omitempty"`
	// Remote は remote agent モード (Tailscale 経由の SSH で外部エージェントに
	// VM を提供する) の設定。未指定なら環境変数 TS_AUTHKEY と
	// ~/.ssh/authorized_keys を使う。
	Remote *RemotePolicy `json:"remote,omitempty"`
	// RemoteRepos はリモートリポジトリから VM をスポーンするときの許可ホストと
	// 既定のリモート一覧。allowed_hosts が空ならリモートスポーン自体を許可しない。
	RemoteRepos *RemoteReposPolicy `json:"remote_repos,omitempty"`
	// Discord は Discord Bot による承認操作の設定。未指定なら承認コンソールだけで動く。
	// 既定の接続先は本物の Discord API で、noticord などの Discord 互換サービスは
	// api_base_url を設定したときだけ使う。
	Discord *DiscordPolicy `json:"discord,omitempty"`
	// NotifyCommand は承認待ちが発生したときにホスト側で実行するコマンド (引数の
	// 配列)。シェルを介さず直接実行する。未指定なら通知しない。
	NotifyCommand []string `json:"notify_command,omitempty"`
	// NftBin は nft コマンドの場所。空なら PATH から探す。Debian では
	// /usr/sbin/nft にあり、一般ユーザーの PATH に /usr/sbin が
	// 入っていないことがあるため、その場合はここで指定する。
	NftBin string `json:"nft_bin,omitempty"`
	// SkillsDir はユーザー共通スキルの置き場 (ホスト側)。未指定なら paths.SkillsDir()。
	SkillsDir string `json:"skills_dir,omitempty"`
	// SkillsMaxMiB は VM へ渡す共通スキルの合計サイズ上限 (MiB, 既定: 16)。
	// スキルは起動時にまるごと VM へコピーするため、ここで上限を決める。
	SkillsMaxMiB int `json:"skills_max_mib,omitempty"`
}

// DefaultSkillsMaxMiB は共通スキルの合計サイズ上限の既定値 (MiB)。
const DefaultSkillsMaxMiB = 16

// SkillsMaxBytes は VM へ渡す共通スキルの合計サイズ上限をバイトで返す
// (未指定なら DefaultSkillsMaxMiB)。
func (c *Config) SkillsMaxBytes() int64 {
	if c != nil && c.SkillsMaxMiB > 0 {
		return int64(c.SkillsMaxMiB) << 20
	}
	return DefaultSkillsMaxMiB << 20
}

// NftBinResolved は nft コマンドの場所を返す (未指定なら空)。
// チルダ (~/) で始まるパスはホームディレクトリに展開する。
func (c *Config) NftBinResolved() string {
	if c == nil {
		return ""
	}
	return expandHome(strings.TrimSpace(c.NftBin))
}

// SkillsDirResolved は共通スキルのホスト側パスを返す (未指定なら paths.SkillsDir())。
// チルダ (~/) で始まるパスはホームディレクトリに展開する。
func (c *Config) SkillsDirResolved() string {
	if c != nil && c.SkillsDir != "" {
		if strings.HasPrefix(c.SkillsDir, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				return filepath.Join(home, c.SkillsDir[2:])
			}
		}
		return c.SkillsDir
	}
	return paths.SkillsDir()
}

// ContentGuardPolicy は秘密情報・認証情報の漏洩防止 (DLP) 検査の設定。
type ContentGuardPolicy struct {
	// Enabled を false にすると Content Guard / DLP 検査を無効化する (既定: true)。
	Enabled *bool `json:"enabled,omitempty"`
}

// IsEnabled は Content Guard が有効かどうかを返す (既定: true)。
func (p *ContentGuardPolicy) IsEnabled() bool {
	if p == nil || p.Enabled == nil {
		return true
	}
	return *p.Enabled
}

// QemuSandboxPolicy はホスト側 QEMU プロセスのサンドボックス設定。
type QemuSandboxPolicy struct {
	// Enabled を false にするとホスト側 QEMU サンドボックスを無効化する (既定: true)。
	Enabled *bool `json:"enabled,omitempty"`
}

// ResourcePolicy はホスト側の計算資源 (ストレージ、CPU、メモリ、I/O) の保護設定。
type ResourcePolicy struct {
	// Enabled を false にするとホスト側リソース保護を無効化する (既定: true)。
	Enabled *bool `json:"enabled,omitempty"`
	// MinFreeDiskGiB は VM 起動に必要なホスト作業ディレクトリの最小空き容量 (GiB, 既定: 10)。
	// これを下回る場合は起動を拒否する。
	MinFreeDiskGiB int `json:"min_free_disk_gib,omitempty"`
	// HostSafetyFreeGiB は実行中のホスト安全下限空き容量 (GiB, 既定: 2)。
	// 実行中にホストの空き容量がこれを下回った場合は即時安全停止する。
	HostSafetyFreeGiB int `json:"host_safety_free_gib,omitempty"`
	// DiskWarnPercent はゲスト仮想ディスク (40 GiB) に対する警告使用率 (既定: 80%)。
	DiskWarnPercent int `json:"disk_warn_percent,omitempty"`
	// DiskStopPercent はゲスト仮想ディスクに対する安全停止使用率 (既定: 95%)。
	DiskStopPercent int `json:"disk_stop_percent,omitempty"`
	// CPUQuotaPercent はホスト側 CPU 占有上限率 (例: 200 = 2コア分, 0 = 無制限/自動, 既定: 0)。
	CPUQuotaPercent int `json:"cpu_quota_percent,omitempty"`
	// MemoryOverheadMiB は QEMU のメモリ割当 (-m) に対するホスト側許容マージン (MiB, 既定: 512)。
	MemoryOverheadMiB int `json:"memory_overhead_mib,omitempty"`
	// IOReadBPS はディスク読込上限 (バイト/秒, 0 = 無制限, 既定: 0)。
	IOReadBPS int64 `json:"io_read_bps,omitempty"`
	// IOWriteBPS はディスク書込上限 (バイト/秒, 0 = 無制限, 既定: 0)。
	IOWriteBPS int64 `json:"io_write_bps,omitempty"`
	// Nice は QEMU プロセスのスケジューリング優先度 (既定: 10)。
	Nice int `json:"nice,omitempty"`
	// OOMScoreAdj は OOM 発生時の優先身代わりスコア (既定: 500)。
	OOMScoreAdj int `json:"oom_score_adj,omitempty"`
	// MaxLogSizeMiB は console.log の最大保持サイズ (MiB, 既定: 50)。
	MaxLogSizeMiB int `json:"max_log_size_mib,omitempty"`
}

// DefaultResourcePolicy は既定のリソース保護設定を返す。
func DefaultResourcePolicy() ResourcePolicy {
	tr := true
	return ResourcePolicy{
		Enabled:           &tr,
		MinFreeDiskGiB:    10,
		HostSafetyFreeGiB: 2,
		DiskWarnPercent:   80,
		DiskStopPercent:   95,
		CPUQuotaPercent:   0,
		MemoryOverheadMiB: 512,
		Nice:              10,
		OOMScoreAdj:       500,
		MaxLogSizeMiB:     50,
	}
}

// CachePolicy は Docker および言語パッケージ向けの Pull-through キャッシュ設定。
type CachePolicy struct {
	// Enabled を false にするとキャッシュを無効化する (既定: true)。
	Enabled *bool `json:"enabled,omitempty"`
	// MaxSizeGiB はキャッシュの最大サイズ (GiB, 既定: 10)。超過時は古いファイルから LRU で削除する。
	MaxSizeGiB int `json:"max_size_gib,omitempty"`
	// Dir はキャッシュの保存先ディレクトリ。未指定なら paths.ProxyCacheDir()。
	Dir string `json:"dir,omitempty"`
}

// IsEnabled はキャッシュが有効かどうかを返す (既定: true)。
func (p *CachePolicy) IsEnabled() bool {
	if p == nil || p.Enabled == nil {
		return true
	}
	return *p.Enabled
}

// MaxSizeGiBResolved はキャッシュの最大サイズ (GiB) を返す (既定: 10)。
func (p *CachePolicy) MaxSizeGiBResolved() int {
	if p == nil || p.MaxSizeGiB <= 0 {
		return 10
	}
	return p.MaxSizeGiB
}

// DirResolved はキャッシュディレクトリのホスト側パスを返す。
func (p *CachePolicy) DirResolved() string {
	if p != nil && p.Dir != "" {
		if strings.HasPrefix(p.Dir, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				return filepath.Join(home, p.Dir[2:])
			}
		}
		return p.Dir
	}
	return paths.ProxyCacheDir()
}

// DefaultHubPort は hub の待ち受けポート (listen が "tailscale" のとき)。
const DefaultHubPort = 8787

// HubPolicy は Web 遠隔操作 (hub) の設定。
type HubPolicy struct {
	// Enabled が true のときだけ hub を起動する (既定: 無効)。
	Enabled *bool `json:"enabled,omitempty"`
	// Listen は待ち受けるアドレス。"tailscale" (既定) なら Tailscale の IPv4 アドレスに
	// だけバインドする。"127.0.0.1:8787" のような明示アドレスも指定できる。
	Listen string `json:"listen,omitempty"`
	// Port は Listen が "tailscale" のときのポート (既定: DefaultHubPort)。
	Port int `json:"port,omitempty"`
	// BaseURL は外部から見た基点 (URL 生成と Host 検査に使う)。未指定なら
	// "http://<bind host>:<port>"。tailscale serve 等で HTTPS を前置する場合は指定する。
	// tsnet 有効時は未指定ならノードの DNS 名から https://<DNS名> を導出する。
	BaseURL string `json:"base_url,omitempty"`
	// TSNet はホストの Tailscale とは別のノードとして待ち受ける内蔵 Tailscale
	// (tsnet) の設定。未指定なら無効で、従来どおり listen / port で待ち受ける。
	TSNet *HubTSNetPolicy `json:"tsnet,omitempty"`
	// WebAuthn はパスキー (WebAuthn) の RP 設定の上書き。未指定なら BaseURL の
	// ホスト名を RP ID、scheme://host[:port] を Origin として使う。
	WebAuthn *HubWebAuthnPolicy `json:"webauthn,omitempty"`
	// Operator はパスワードログインに使う運用者の認証情報。password_hash が
	// 空ならパスワードログインの経路は開かない。
	Operator *HubOperatorPolicy `json:"operator,omitempty"`
}

// DefaultHubTSNetHostname は内蔵 Tailscale ノードのホスト名の既定値。
const DefaultHubTSNetHostname = "quagent-hub"

// DefaultHubTSNetPort は内蔵 Tailscale で HTTPS を待ち受けるポートの既定値。
const DefaultHubTSNetPort = 443

// HubTSNetPolicy は hub の内蔵 Tailscale (tsnet) の設定。
type HubTSNetPolicy struct {
	// Enabled が true のときだけ内蔵 Tailscale で HTTPS を待ち受ける (既定: 無効)。
	Enabled *bool `json:"enabled,omitempty"`
	// Hostname は tailnet 上のノード名 (既定: DefaultHubTSNetHostname)。
	Hostname string `json:"hostname,omitempty"`
	// Port は tailnet 内で HTTPS を待ち受けるポート (既定: DefaultHubTSNetPort)。
	Port int `json:"port,omitempty"`
}

// IsEnabled は内蔵 Tailscale が有効かを返す (既定: false)。
func (p *HubTSNetPolicy) IsEnabled() bool { return p != nil && boolDefault(p.Enabled, false) }

// TSNetEnabled は hub の内蔵 Tailscale が有効かを返す。
func (p *HubPolicy) TSNetEnabled() bool { return p != nil && p.TSNet.IsEnabled() }

// HostnameResolved はノード名を返す (未指定なら DefaultHubTSNetHostname)。
func (p *HubTSNetPolicy) HostnameResolved() string {
	if p != nil {
		if h := strings.TrimSpace(p.Hostname); h != "" {
			return h
		}
	}
	return DefaultHubTSNetHostname
}

// PortResolved は待ち受けポートを返す (未指定なら DefaultHubTSNetPort)。
func (p *HubTSNetPolicy) PortResolved() int {
	if p == nil || p.Port <= 0 {
		return DefaultHubTSNetPort
	}
	return p.Port
}

func (p *HubPolicy) validate() error {
	if p == nil {
		return nil
	}
	if err := p.Operator.validate(); err != nil {
		return err
	}
	if p.TSNet == nil {
		return nil
	}
	if p.TSNet.Port < 0 || p.TSNet.Port > 65535 {
		return fmt.Errorf("hub.tsnet.port が不正: %d", p.TSNet.Port)
	}
	h := p.TSNet.HostnameResolved()
	if len(h) > 63 {
		return fmt.Errorf("hub.tsnet.hostname が長すぎる: %q", h)
	}
	if strings.HasPrefix(h, "-") || strings.HasSuffix(h, "-") {
		return fmt.Errorf("hub.tsnet.hostname はハイフンで始めたり終えたりできない: %q", h)
	}
	for _, r := range h {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			continue
		}
		return fmt.Errorf("hub.tsnet.hostname に使えない文字がある: %q", h)
	}
	return nil
}

// HubWebAuthnPolicy は hub の WebAuthn (パスキー) 設定。base_url から導出した
// 既定値で足りない場合 (IP アドレスを base_url にしている場合など) に上書きする。
type HubWebAuthnPolicy struct {
	// RPID は Relying Party ID (ドメイン名。ポートや IP アドレスは書かない)。
	RPID string `json:"rpid,omitempty"`
	// Origins はブラウザが名乗る Origin (scheme://host[:port]) の許可リスト。
	Origins []string `json:"origins,omitempty"`
}

// WebAuthnRPID は RP ID の上書きを返す (未指定なら空)。
func (p *HubPolicy) WebAuthnRPID() string {
	if p == nil || p.WebAuthn == nil {
		return ""
	}
	return strings.TrimSpace(p.WebAuthn.RPID)
}

// WebAuthnOrigins は Origin の上書きを返す (未指定なら空)。
func (p *HubPolicy) WebAuthnOrigins() []string {
	if p == nil || p.WebAuthn == nil {
		return nil
	}
	out := make([]string, 0, len(p.WebAuthn.Origins))
	for _, o := range p.WebAuthn.Origins {
		if o = strings.TrimSpace(o); o != "" {
			out = append(out, o)
		}
	}
	return out
}

// IsEnabled は hub を起動するかどうかを返す (既定: false)。
func (p *HubPolicy) IsEnabled() bool { return p != nil && boolDefault(p.Enabled, false) }

// PortResolved は待ち受けポートを返す (既定: DefaultHubPort)。
func (p *HubPolicy) PortResolved() int {
	if p == nil || p.Port <= 0 {
		return DefaultHubPort
	}
	return p.Port
}

// ListenResolved は待ち受けアドレスの指定を返す (既定: "tailscale")。
func (p *HubPolicy) ListenResolved() string {
	if p == nil || p.Listen == "" {
		return "tailscale"
	}
	return p.Listen
}

// DefaultDiscordAPIBaseURL は本物の Discord API v10 の基点。
const DefaultDiscordAPIBaseURL = "https://discord.com/api/v10"

// DiscordPolicy は Discord Bot で承認依頼を投稿し、ボタン・モーダルで判断を
// 受け取る設定。Bot トークンはホスト側だけで使い、VM には渡さない。
// 既定の接続先は本物の Discord API。noticord のような Discord 互換サービスを
// 使うときだけ api_base_url を明示する。
type DiscordPolicy struct {
	// Bot トークンの取り出し方 (providers の秘密と同じ書式)。どれか 1 つを指定する。
	BotTokenEnv     string   `json:"bot_token_env,omitempty"`
	BotTokenFile    string   `json:"bot_token_file,omitempty"`
	BotTokenCommand []string `json:"bot_token_command,omitempty"`
	// ChannelID は承認依頼を投稿するテキストチャンネルの ID。
	ChannelID string `json:"channel_id,omitempty"`
	// APIBaseURL は Discord API v10 の基点。空なら DefaultDiscordAPIBaseURL。
	// 例: noticord は "http://127.0.0.1:8080/api/v10"。
	APIBaseURL string `json:"api_base_url,omitempty"`
	// SplitLongCards は承認カードの本文が 1 通に収まらないとき、省略せずに
	// 続きのメッセージへ分割して投稿する。既定 (false) は分割せず、省略
	// 記号と閉じフェンスで省略したことを明示する。本家 Discord のように
	// 1 通の上限が硬い相手向けに選べる。
	SplitLongCards bool `json:"split_long_cards,omitempty"`
}

// Configured は Discord Bot 連携を設定しているかを返す。
func (p *DiscordPolicy) Configured() bool {
	if p == nil {
		return false
	}
	return p.hasTokenSource() || p.ChannelIDResolved() != ""
}

func (p *DiscordPolicy) hasTokenSource() bool {
	return p != nil && (p.BotTokenEnv != "" || p.BotTokenFile != "" || len(p.BotTokenCommand) > 0)
}

// ChannelIDResolved は投稿先チャンネル ID を返す (前後の空白を除く)。
func (p *DiscordPolicy) ChannelIDResolved() string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(p.ChannelID)
}

// BaseURLResolved は Discord API の基点 URL を返す (未指定なら本物の Discord)。
func (p *DiscordPolicy) BaseURLResolved() string {
	if p != nil {
		if u := strings.TrimRight(strings.TrimSpace(p.APIBaseURL), "/"); u != "" {
			return u
		}
	}
	return DefaultDiscordAPIBaseURL
}

// BotToken は Bot トークンをホスト側で取り出す。
func (p *DiscordPolicy) BotToken() (string, error) {
	if !p.hasTokenSource() {
		return "", fmt.Errorf("bot_token_env / bot_token_file / bot_token_command のどれかが必要")
	}
	prov := Provider{SecretEnv: p.BotTokenEnv, SecretFile: p.BotTokenFile, SecretCommand: p.BotTokenCommand}
	s, err := prov.Secret()
	if err != nil {
		return "", fmt.Errorf("Discord の Bot トークンを取得できない: %w", err)
	}
	return s, nil
}

func (p *DiscordPolicy) validate() error {
	if p == nil {
		return nil
	}
	if !p.hasTokenSource() && p.ChannelIDResolved() == "" {
		return nil
	}
	if !p.hasTokenSource() {
		return fmt.Errorf("discord: channel_id を指定するなら bot_token_env / bot_token_file / bot_token_command のどれかが必要")
	}
	if p.ChannelIDResolved() == "" {
		return fmt.Errorf("discord: bot トークンの取り出し方を指定するなら channel_id が必要")
	}
	if strings.ContainsAny(p.ChannelIDResolved(), " /\\?&=#") {
		return fmt.Errorf("discord: channel_id が不正: %q", p.ChannelID)
	}
	for _, r := range p.ChannelIDResolved() {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("discord: channel_id に制御文字は使えない")
		}
	}
	if len(p.BotTokenCommand) > 0 && p.BotTokenCommand[0] == "" {
		return fmt.Errorf("discord: bot_token_command の先頭要素が空")
	}
	if p.APIBaseURL != "" {
		u, err := url.Parse(strings.TrimSpace(p.APIBaseURL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("discord: api_base_url が不正: %q", p.APIBaseURL)
		}
		if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("discord: api_base_url に userinfo / query / fragment は使えない")
		}
	}
	return nil
}

func boolDefault(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

// ResourcePolicyOrDefault は設定が存在すれば既定値を補完して返し、
// 未設定ならデフォルトを返す。
func (c *Config) ResourcePolicyOrDefault() ResourcePolicy {
	def := DefaultResourcePolicy()
	if c == nil || c.Resources == nil {
		return def
	}
	res := *c.Resources
	if res.Enabled == nil {
		res.Enabled = def.Enabled
	}
	if res.MinFreeDiskGiB <= 0 {
		res.MinFreeDiskGiB = def.MinFreeDiskGiB
	}
	if res.HostSafetyFreeGiB <= 0 {
		res.HostSafetyFreeGiB = def.HostSafetyFreeGiB
	}
	if res.DiskWarnPercent <= 0 {
		res.DiskWarnPercent = def.DiskWarnPercent
	}
	if res.DiskStopPercent <= 0 {
		res.DiskStopPercent = def.DiskStopPercent
	}
	if res.MemoryOverheadMiB <= 0 {
		res.MemoryOverheadMiB = def.MemoryOverheadMiB
	}
	if res.Nice <= 0 {
		res.Nice = def.Nice
	}
	if res.OOMScoreAdj <= 0 {
		res.OOMScoreAdj = def.OOMScoreAdj
	}
	if res.MaxLogSizeMiB <= 0 {
		res.MaxLogSizeMiB = def.MaxLogSizeMiB
	}
	return res
}

// Clipboard はクリップボードへの入れ方。
type Clipboard struct {
	// Method は "tmux" (既定。tmux load-buffer -w)、"osc52" (quagent を起動した端末に
	// OSC 52 を送り直す。Kitty など)、"command" (Command に標準入力で渡す) のどれか。
	Method  string   `json:"method,omitempty"`
	Command []string `json:"command,omitempty"`
}

// Claude は VM 内の Claude Code の設定。
type Claude struct {
	// Model は既定のモデル (Claude Code の model 設定。空なら Claude Code の既定)。
	Model string `json:"model,omitempty"`
	// Theme はカラーテーマ (Claude Code の theme 設定)。空なら host の Claude Code の
	// 設定 (~/.claude/settings.json) のものを使う。
	Theme string `json:"theme,omitempty"`
	// Subscription はサブスクリプションのプラン ("pro" / "max" / "team" / "enterprise")。
	// 指定すると providers の anthropic の秘密は `claude setup-token` で作ったトークンに
	// し、プロキシが Authorization: Bearer で付ける (header は既定のまま)。空なら API キー。
	Subscription string `json:"subscription,omitempty"`
}

// PR は PR 作成の設定。
type PR struct {
	// ProtectedBranches はエージェントに push させないブランチ。
	// 未指定なら main / master / develop。
	ProtectedBranches []string `json:"protected_branches,omitempty"`
	// Forge は PR を扱うサービス ("github" / "gitea" / "auto")。空なら "github"。
	// "auto" は origin のホストが pr.gitea.url と同じなら Gitea、それ以外は
	// GitHub にする (GitHub と Gitea のリポジトリを 1 つの設定で併用する)。
	Forge string `json:"forge,omitempty"`
	// Gitea は forge が "gitea" または "auto" のときの接続設定。
	Gitea *Gitea `json:"gitea,omitempty"`
}

// PR を扱うサービス。
const (
	ForgeGitHub = "github"
	ForgeGitea  = "gitea"
	ForgeAuto   = "auto"
)

// ForgeResolved は PR を扱うサービスの指定を返す (既定: "github")。
func (p PR) ForgeResolved() string {
	f := strings.ToLower(strings.TrimSpace(p.Forge))
	if f == "" {
		return ForgeGitHub
	}
	return f
}

// Gitea は Gitea / Forgejo の接続設定。
type Gitea struct {
	// URL は Gitea の base URL (例: https://git.example.com)。API は <url>/api/v1。
	URL string `json:"url,omitempty"`
	// Owner / Repo は origin から解釈できない場合の明示指定。
	Owner string `json:"owner,omitempty"`
	Repo  string `json:"repo,omitempty"`
	// トークンの取り出し方。どれか 1 つを指定する (providers の secret と同じ書式)。
	TokenEnv     string   `json:"token_env,omitempty"`
	TokenFile    string   `json:"token_file,omitempty"`
	TokenCommand []string `json:"token_command,omitempty"`
}

// Host は pr.gitea.url のホスト名を小文字で返す (ポートは含めない)。
// pr.forge が "auto" のとき、origin のホストと比べるのに使う。
func (g *Gitea) Host() (string, error) {
	if g == nil || strings.TrimSpace(g.URL) == "" {
		return "", fmt.Errorf("pr.gitea.url が必要")
	}
	u, err := url.Parse(g.URL)
	if err != nil {
		return "", fmt.Errorf("pr.gitea.url が不正: %w", err)
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("pr.gitea.url にホストが無い: %q", g.URL)
	}
	return strings.ToLower(u.Hostname()), nil
}

// Token は Gitea のトークンを取り出す。トークンは host のプロセス内だけで使い、
// guest には渡さない。
func (g *Gitea) Token() (string, error) {
	if g == nil {
		return "", fmt.Errorf("pr.gitea が無い")
	}
	if g.TokenEnv == "" && g.TokenFile == "" && len(g.TokenCommand) == 0 {
		return "", fmt.Errorf("pr.gitea.token_env / token_file / token_command のどれかが必要")
	}
	p := Provider{SecretEnv: g.TokenEnv, SecretFile: g.TokenFile, SecretCommand: g.TokenCommand}
	s, err := p.Secret()
	if err != nil {
		return "", fmt.Errorf("Gitea のトークンを取得できない: %w", err)
	}
	return s, nil
}

// Agy は VM 内の agy (Antigravity CLI) の設定。
type Agy struct {
	// Model は既定のモデル (agy の --model 設定。空なら agy の既定)。
	Model string `json:"model,omitempty"`
	// ColorScheme はカラースキーム (agy の colorScheme 設定)。空なら host の agy の
	// 設定 (~/.gemini/antigravity-cli/settings.json) のものを使う。
	ColorScheme string `json:"color_scheme,omitempty"`
	// Subscription が true なら、host の agy のサブスクリプション (OAuth ログイン)
	// を認証プロキシ経由で使う。providers の gemini (Gemini API キー) は要らない。
	// false なら Gemini API キーで使う (providers に gemini が要る)。
	Subscription bool `json:"subscription,omitempty"`
	// RefreshTokenEnv / RefreshTokenFile / RefreshTokenCommand はサブスクリプション用の
	// 長期 refresh_token の取り出し方 (どれか 1 つ。providers の secret_env 等と同じ)。
	// agy がトークンを secret-service (キーリング) に書く環境や、pass 等で別管理して
	// いる場合に指定する。出力はトークンファイルと同じ JSON でも素の refresh_token
	// でもよい。3 つとも空ならトークンファイル
	// (~/.gemini/antigravity-cli/antigravity-oauth-token) を読む。
	RefreshTokenEnv     string   `json:"refresh_token_env,omitempty"`
	RefreshTokenFile    string   `json:"refresh_token_file,omitempty"`
	RefreshTokenCommand []string `json:"refresh_token_command,omitempty"`
	// Seed はサブスクリプション用に host が run 開始時に作った短命トークン。
	// guest のトークンファイルと窓口の追加の合言葉に使う。設定ファイルには書かない。
	Seed string `json:"-"`
	// Egress はサブスクリプション用に一時的に開ける egress の宛先
	// (ユーザー情報確認とプロフィール画像)。初回の推論が通ったら閉じる。
	Egress []string `json:"-"`
}

// Codex は VM 内の codex (OpenAI Codex CLI) の設定。
type Codex struct {
	// Model は既定のモデル (codex の model 設定。空なら codex の既定)。
	Model string `json:"model,omitempty"`
	// Subscription が true なら、host の codex のサブスクリプション (OAuth ログイン)
	// を認証プロキシ経由で使う。providers の openai は要らない。
	// false なら OpenAI API キーで使う (providers に openai が要る)。
	Subscription bool `json:"subscription,omitempty"`
	// RefreshTokenEnv / RefreshTokenFile / RefreshTokenCommand はサブスクリプション用の
	// 長期 refresh_token の取り出し方 (どれか 1 つ。providers の secret_env 等と同じ)。
	// codex がトークンを secret-service (キーリング) に書く環境や、pass 等で別管理して
	// いる場合に指定する。出力はトークンファイルと同じ JSON でも素の refresh_token
	// でもよい。3 つとも空ならトークンファイル (~/.codex/auth.json) を読む。
	RefreshTokenEnv     string   `json:"refresh_token_env,omitempty"`
	RefreshTokenFile    string   `json:"refresh_token_file,omitempty"`
	RefreshTokenCommand []string `json:"refresh_token_command,omitempty"`
	// Seed はサブスクリプション用に host が run 開始時に作った短命トークン。
	// guest のトークンファイルと窓口の追加の合言葉に使う。設定ファイルには書かない。
	Seed string `json:"-"`
	// AccountID は ChatGPT アカウント ID (あればリクエストヘッダーに付与する)。設定ファイルには書かない。
	AccountID string `json:"-"`
	// Egress はサブスクリプション用に一時的に開ける egress の宛先 (起動時の通信用)。初回の推論が通ったら閉じる。
	Egress []string `json:"-"`
}

// Opencode は VM 内の opencode の設定。
type Opencode struct {
	// Model は既定のモデル ("<provider>/<model>")。providers に挙げた provider の
	// モデルを指定する (それ以外はプロキシを通らないので使えない)。
	Model string `json:"model,omitempty"`
}

// Provider は 1 つの LLM API の転送設定。
type Provider struct {
	// Upstream は本来の API の base URL (例: https://opencode.ai/zen/go/v1)。
	Upstream string `json:"upstream"`
	// Header は秘密を載せるヘッダ名 (既定 Authorization)。
	Header string `json:"header,omitempty"`
	// Prefix はヘッダ値の前置き (Header が Authorization なら既定 "Bearer ")。
	Prefix *string `json:"prefix,omitempty"`
	// 秘密の取り出し方。どれか 1 つを指定する。
	SecretEnv     string   `json:"secret_env,omitempty"`
	SecretFile    string   `json:"secret_file,omitempty"`
	SecretCommand []string `json:"secret_command,omitempty"`
	// Allow は転送してよい操作 ("POST /messages" のようなメソッドと upstream からの
	// 相対パス。末尾の "*" は前方一致)。空なら推論とモデル一覧だけ (authproxy.DefaultAllow)。
	Allow []string `json:"allow,omitempty"`
}

// Path は設定ファイルのパス。
func Path() string { return paths.ConfigFile() }

// Load は設定を読む。ファイルが無ければ空の設定を返す。
func Load() (*Config, error) {
	b, err := os.ReadFile(Path())
	if errors.Is(err, os.ErrNotExist) {
		return &Config{}, nil
	}
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", Path(), err)
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", Path(), err)
	}
	return &c, nil
}

// validate は設定の値を検証する。
func (c *Config) validate() error {
	if len(c.NotifyCommand) > 0 && c.NotifyCommand[0] == "" {
		return fmt.Errorf("notify_command の先頭要素が空です")
	}
	for _, arg := range c.NotifyCommand {
		if strings.ContainsRune(arg, '\x00') {
			return fmt.Errorf("notify_command に NUL 文字は使えません")
		}
	}
	if err := c.Hub.validate(); err != nil {
		return err
	}
	if err := c.Discord.validate(); err != nil {
		return err
	}
	if err := c.Approval.validate(); err != nil {
		return err
	}
	return nil
}

// OpencodeZenProviderID は OpenCode Zen (Free モデル等を含む) の provider ID。
const OpencodeZenProviderID = "opencode"

// OpencodeGoProviderID は OpenCode Go サブスクリプションの provider ID。
const OpencodeGoProviderID = "opencode-go"

const (
	OpencodeZenDefaultUpstream = "https://opencode.ai/zen/v1"
	OpencodeGoDefaultUpstream  = "https://opencode.ai/zen/go/v1"
)

// EffectiveProviders は実際にプロキシへ登録する LLM provider 一覧を返す。
// OpenCode の API キーは Zen と Go で共通のため、片方のみ定義されている場合は
// もう片方のエンドポイントを同じ認証情報で自動補完し、VM 内から Go と Zen (Free モデル等)
// をシームレスに使い分けられるようにする。
func (c *Config) EffectiveProviders() map[string]Provider {
	if c == nil || len(c.Providers) == 0 {
		return nil
	}
	res := make(map[string]Provider, len(c.Providers)+1)
	for k, v := range c.Providers {
		res[k] = v
	}
	goProv, hasGo := res[OpencodeGoProviderID]
	zenProv, hasZen := res[OpencodeZenProviderID]
	if hasGo && !hasZen {
		sister := goProv
		if strings.Contains(sister.Upstream, "/zen/go") {
			sister.Upstream = strings.Replace(sister.Upstream, "/zen/go", "/zen", 1)
		} else {
			sister.Upstream = OpencodeZenDefaultUpstream
		}
		res[OpencodeZenProviderID] = sister
	} else if hasZen && !hasGo {
		sister := zenProv
		if strings.Contains(sister.Upstream, "/zen") && !strings.Contains(sister.Upstream, "/zen/go") {
			sister.Upstream = strings.Replace(sister.Upstream, "/zen", "/zen/go", 1)
		} else {
			sister.Upstream = OpencodeGoDefaultUpstream
		}
		res[OpencodeGoProviderID] = sister
	}
	return res
}

// HeaderName は秘密を載せるヘッダ名を返す。
func (p Provider) HeaderName() string {
	if p.Header == "" {
		return "Authorization"
	}
	return p.Header
}

// HeaderPrefix はヘッダ値の前置きを返す。
func (p Provider) HeaderPrefix() string {
	if p.Prefix != nil {
		return *p.Prefix
	}
	if strings.EqualFold(p.HeaderName(), "Authorization") {
		return "Bearer "
	}
	return ""
}

// Secret は秘密を取り出す。秘密は host のプロセス内だけで使い、guest には渡さない。
func (p Provider) Secret() (string, error) {
	var raw []byte
	var err error
	switch {
	case p.SecretEnv != "":
		v, ok := os.LookupEnv(p.SecretEnv)
		if !ok {
			return "", fmt.Errorf("環境変数 %s が未設定", p.SecretEnv)
		}
		raw = []byte(v)
	case p.SecretFile != "":
		raw, err = os.ReadFile(expandHome(p.SecretFile))
	case len(p.SecretCommand) > 0:
		cmd := exec.Command(p.SecretCommand[0], p.SecretCommand[1:]...)
		cmd.Stderr = os.Stderr
		raw, err = cmd.Output()
	default:
		return "", fmt.Errorf("secret_env / secret_file / secret_command のどれかが必要")
	}
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return "", fmt.Errorf("秘密が空")
	}
	return s, nil
}

// ToolServer は OpenAPI で公開された 1 つの外部ツールサーバーの設定。
type ToolServer struct {
	// Enabled はセッション開始時に既定で渡すかどうか (既定: true)。
	// 起動時の選択 (TUI / --tools / --with-tool / --without-tool) で
	// セッションごとに上書きできる。
	Enabled *bool `json:"enabled,omitempty"`
	// URL はサーバーの base URL (例: http://tools.example.com:8000)。host から到達できれば
	// よい (LAN 内でも可。guest が直接つなぐわけではない)。http / https のどちらも使える。
	// Socket とはどちらか一方だけを指定する。
	URL string `json:"url,omitempty"`
	// Socket は host 上の Unix domain socket のパス。指定すると、その socket へ
	// HTTP で接続する (Host ヘッダーは localhost)。絶対パス、~/...、@名前 の
	// 抽象ソケットが使える。URL とはどちらか一方だけを指定する。
	Socket string `json:"socket,omitempty"`
	// Path は Socket 接続時の base path (例: "/api")。仕様取得と呼び出しの
	// どちらにも前置きされる。URL 接続では URL のパスに書くため指定しない。
	Path string `json:"path,omitempty"`
	// OpenAPIPath は OpenAPI 仕様 (JSON) の URL 内のパス。既定 "/openapi.json"。
	// Open WebUI のツールサーバーでは "/<ツール名>/openapi.json" のようになる。
	OpenAPIPath string `json:"openapi_path,omitempty"`
	// Header は秘密を載せるヘッダ名 (既定 Authorization)。
	Header string `json:"header,omitempty"`
	// Prefix はヘッダ値の前置き (Header が Authorization なら既定 "Bearer ")。
	Prefix *string `json:"prefix,omitempty"`
	// 秘密の取り出し方。認証が要らないサーバーでは 3 つとも省略する (認証なし)。
	SecretEnv     string   `json:"secret_env,omitempty"`
	SecretFile    string   `json:"secret_file,omitempty"`
	SecretCommand []string `json:"secret_command,omitempty"`
}

// provider は秘密まわりの設定を Provider として扱う (取り出し方を共通にするため)。
func (t ToolServer) provider() Provider {
	return Provider{Upstream: t.URL, Header: t.Header, Prefix: t.Prefix,
		SecretEnv: t.SecretEnv, SecretFile: t.SecretFile, SecretCommand: t.SecretCommand}
}

// IsEnabled は既定でセッションへ渡すかどうかを返す (既定: true)。
func (t ToolServer) IsEnabled() bool { return boolDefault(t.Enabled, true) }

// UsesSocket は Unix domain socket へ接続する設定かどうかを返す。
func (t ToolServer) UsesSocket() bool { return strings.TrimSpace(t.Socket) != "" }

// SocketPath は ~/ を展開した Unix domain socket のパスを返す。
func (t ToolServer) SocketPath() string { return expandHome(strings.TrimSpace(t.Socket)) }

// NeedsAuth は認証ヘッダを付けるかどうか (秘密の取り出し方が 1 つでもあれば true)。
func (t ToolServer) NeedsAuth() bool {
	return t.SecretEnv != "" || t.SecretFile != "" || len(t.SecretCommand) > 0
}

// HeaderName は秘密を載せるヘッダ名を返す。
func (t ToolServer) HeaderName() string { return t.provider().HeaderName() }

// AuthValue は認証ヘッダの値 (前置き込み) を返す。認証なしなら空文字列。
// 秘密は host のプロセス内だけで使い、guest には渡さない。
func (t ToolServer) AuthValue() (string, error) {
	if !t.NeedsAuth() {
		return "", nil
	}
	s, err := t.provider().Secret()
	if err != nil {
		return "", err
	}
	return t.provider().HeaderPrefix() + s, nil
}

// MCPServer は外部の MCP サーバー 1 台の設定。URL (Streamable HTTP)、
// Socket (Unix domain socket 上の Streamable HTTP)、Command (host 上で
// 起動する stdio サーバー) のどれか 1 つを指定する。接続も認証も host が
// 行い、秘密は guest には渡らない。
type MCPServer struct {
	// Enabled はセッション開始時に既定で渡すかどうか (既定: true)。
	// 起動時の選択でセッションごとに上書きできる。
	Enabled *bool `json:"enabled,omitempty"`
	// URL は Streamable HTTP の MCP エンドポイント
	// (例: https://example.com/mcp)。host から到達できればよい。
	URL string `json:"url,omitempty"`
	// Socket は host 上の Unix domain socket のパス。指定すると、その socket へ
	// Streamable HTTP で接続する (Host ヘッダーは localhost)。絶対パス、
	// ~/...、@名前 の抽象ソケットが使える。
	Socket string `json:"socket,omitempty"`
	// Path は Socket 接続時の MCP エンドポイントのパス。既定 "/mcp"。
	// URL / Command 接続では指定しない。
	Path string `json:"path,omitempty"`
	// Command は stdio MCP サーバーを host 上で起動するコマンドと引数。
	// host のユーザー権限でそのまま実行されるため、信頼できるものだけ書く。
	Command []string `json:"command,omitempty"`
	// Env は Command へ渡す環境変数。値の ${VAR} は host の環境変数で
	// 展開されるため、秘密そのものを設定ファイルへ書かずに済む。
	Env map[string]string `json:"env,omitempty"`
	// Header は URL / Socket 接続で秘密を載せるヘッダ名 (既定 Authorization)。
	Header string `json:"header,omitempty"`
	// Prefix はヘッダ値の前置き (Header が Authorization なら既定 "Bearer ")。
	Prefix *string `json:"prefix,omitempty"`
	// 秘密の取り出し方 (URL / Socket 接続用)。認証が要らないサーバーでは省略する。
	SecretEnv     string   `json:"secret_env,omitempty"`
	SecretFile    string   `json:"secret_file,omitempty"`
	SecretCommand []string `json:"secret_command,omitempty"`
}

func (m MCPServer) provider() Provider {
	return Provider{Upstream: m.URL, Header: m.Header, Prefix: m.Prefix,
		SecretEnv: m.SecretEnv, SecretFile: m.SecretFile, SecretCommand: m.SecretCommand}
}

// IsEnabled は既定でセッションへ渡すかどうかを返す (既定: true)。
func (m MCPServer) IsEnabled() bool { return boolDefault(m.Enabled, true) }

// UsesSocket は Unix domain socket へ接続する設定かどうかを返す。
func (m MCPServer) UsesSocket() bool { return strings.TrimSpace(m.Socket) != "" }

// SocketPath は ~/ を展開した Unix domain socket のパスを返す。
func (m MCPServer) SocketPath() string { return expandHome(strings.TrimSpace(m.Socket)) }

// NeedsAuth は認証ヘッダを付けるかどうか (秘密の取り出し方が 1 つでもあれば true)。
func (m MCPServer) NeedsAuth() bool {
	return m.SecretEnv != "" || m.SecretFile != "" || len(m.SecretCommand) > 0
}

// HeaderName は秘密を載せるヘッダ名を返す。
func (m MCPServer) HeaderName() string { return m.provider().HeaderName() }

// AuthValue は認証ヘッダの値 (前置き込み) を返す。認証なしなら空文字列。
func (m MCPServer) AuthValue() (string, error) {
	if !m.NeedsAuth() {
		return "", nil
	}
	s, err := m.provider().Secret()
	if err != nil {
		return "", err
	}
	return m.provider().HeaderPrefix() + s, nil
}

// 外部ツールの種類。
const (
	ExternalToolOpenAPI = "openapi"
	ExternalToolMCP     = "mcp"
)

// ExternalTool は設定にある外部ツールサーバー 1 台 (セッションごとの選択用)。
type ExternalTool struct {
	Name    string
	Kind    string // ExternalToolOpenAPI / ExternalToolMCP
	Enabled bool   // 既定でセッションへ渡すか
}

// ExternalTools は設定にある外部ツールサーバーを名前順に返す。同じ名前が
// tool_servers と mcp_servers の両方にある場合は、ツール名の前置きが
// 重なるためエラーにする。
func (c *Config) ExternalTools() ([]ExternalTool, error) {
	if c == nil {
		return nil, nil
	}
	var out []ExternalTool
	seen := map[string]string{}
	for name, srv := range c.ToolServers {
		seen[name] = ExternalToolOpenAPI
		out = append(out, ExternalTool{Name: name, Kind: ExternalToolOpenAPI, Enabled: srv.IsEnabled()})
	}
	for name, srv := range c.MCPServers {
		if kind, dup := seen[name]; dup {
			return nil, fmt.Errorf("外部ツール名 %q が tool_servers と mcp_servers の両方にある (%s と重複)。どちらかを改名する", name, kind)
		}
		out = append(out, ExternalTool{Name: name, Kind: ExternalToolMCP, Enabled: srv.IsEnabled()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func expandHome(p string) string { return homepath.ExpandHome(p) }

// RemoteReposPolicy はリモートリポジトリから VM をスポーンする設定。
// ホストが clone してよい remote を allowed_hosts で制限し、urls に並べた
// リモートを CLI の --remote-repo 省略時の既定にする。
type RemoteReposPolicy struct {
	// AllowedHosts は clone を許可するホスト (必要ならリポジトリの接頭辞まで)。
	// 例: "github.com", "gitea.example.com:8443", "github.com/org/repo"。
	// 大文字小文字・末尾のスラッシュや .git・既定ポート (22/443/80) の有無は
	// 同じものとして照合する。file:// の remote は "file:///path/prefix" の
	// ように明示した場合だけ許可する。空ならリモートスポーンを拒否する。
	AllowedHosts []string `json:"allowed_hosts,omitempty"`
	// URLs は --remote-repo を省略したときに使うリモート URL の一覧。
	URLs []string `json:"urls,omitempty"`
}

// RemotePolicy は remote agent モードのホスト側 Tailscale / SSH 設定。
// Tailscale ノードは host 側で起動し、auth key は VM には渡さない。
type RemotePolicy struct {
	// Auth key の取り出し方。どれも空なら環境変数 TS_AUTHKEY を読む。
	// auth key は host 側の tailscaled にだけ渡し、VM には置かない。
	AuthKeyEnv     string   `json:"auth_key_env,omitempty"`
	AuthKeyFile    string   `json:"auth_key_file,omitempty"`
	AuthKeyCommand []string `json:"auth_key_command,omitempty"`

	// SSH でログインさせる公開鍵。空なら AuthorizedKeysFile (既定:
	// ~/.ssh/authorized_keys) を読む。
	AuthorizedKeys     []string `json:"authorized_keys,omitempty"`
	AuthorizedKeysFile string   `json:"authorized_keys_file,omitempty"`
	// HostnamePrefix は Tailscale ノード名の接頭辞 (既定: quagent)。
	HostnamePrefix string `json:"hostname_prefix,omitempty"`
	// SSHPort は Tailscale ノード上で SSH を待ち受けるポート (既定: 22)。
	SSHPort int `json:"ssh_port,omitempty"`
	// TailscaleBin は tailscale コマンドの場所。空なら PATH から探す。
	TailscaleBin string `json:"tailscale_bin,omitempty"`
	// TailscaledBin は tailscaled コマンドの場所。空なら PATH から探す。
	TailscaledBin string `json:"tailscaled_bin,omitempty"`
}

// AuthKey は Tailscale の auth key を取り出す。
func (r *RemotePolicy) AuthKey() (string, error) {
	p := Provider{}
	if r != nil {
		p.SecretEnv, p.SecretFile, p.SecretCommand = r.AuthKeyEnv, r.AuthKeyFile, r.AuthKeyCommand
	}
	if p.SecretEnv == "" && p.SecretFile == "" && len(p.SecretCommand) == 0 {
		p.SecretEnv = "TS_AUTHKEY"
	}
	s, err := p.Secret()
	if err != nil {
		return "", fmt.Errorf("Tailscale の auth key を取得できない: %w", err)
	}
	return s, nil
}

// AuthorizedKeysResolved はゲストの authorized_keys に書く公開鍵を返す。
// インライン指定があればそれを、無ければファイル (既定: ~/.ssh/authorized_keys) を読む。
func (r *RemotePolicy) AuthorizedKeysResolved() ([]string, error) {
	var list []string
	if r != nil && len(r.AuthorizedKeys) > 0 {
		for _, k := range r.AuthorizedKeys {
			for _, line := range strings.Split(k, "\n") {
				list = append(list, line)
			}
		}
	} else {
		path := "~/.ssh/authorized_keys"
		if r != nil && strings.TrimSpace(r.AuthorizedKeysFile) != "" {
			path = strings.TrimSpace(r.AuthorizedKeysFile)
		}
		b, err := os.ReadFile(expandHome(path))
		if err != nil {
			return nil, fmt.Errorf("remote の公開鍵を読めない (%s): %w。remote.authorized_keys か authorized_keys_file で指定する", path, err)
		}
		list = strings.Split(string(b), "\n")
	}
	var keys []string
	for _, line := range list {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		keys = append(keys, line)
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("remote の SSH 公開鍵が空 (authorized_keys を設定する)")
	}
	return keys, nil
}

// TailscaleBinResolved は tailscale コマンドの場所を返す (未指定なら空)。
// チルダ (~/) で始まるパスはホームディレクトリに展開する。
func (r *RemotePolicy) TailscaleBinResolved() string {
	if r == nil {
		return ""
	}
	return expandHome(strings.TrimSpace(r.TailscaleBin))
}

// TailscaledBinResolved は tailscaled コマンドの場所を返す (未指定なら空)。
// チルダ (~/) で始まるパスはホームディレクトリに展開する。
func (r *RemotePolicy) TailscaledBinResolved() string {
	if r == nil {
		return ""
	}
	return expandHome(strings.TrimSpace(r.TailscaledBin))
}

// HostnamePrefixResolved は Tailscale ホスト名の接頭辞を返す。
func (r *RemotePolicy) HostnamePrefixResolved() string {
	if r != nil && strings.TrimSpace(r.HostnamePrefix) != "" {
		return strings.TrimSpace(r.HostnamePrefix)
	}
	return "quagent"
}

// SSHPortResolved は Tailscale ノード上で待ち受ける SSH ポートを返す。
func (r *RemotePolicy) SSHPortResolved() int {
	if r != nil && r.SSHPort > 0 {
		return r.SSHPort
	}
	return 22
}
