// Package paths はホスト側の保存先 (XDG) を決める。
package paths

import (
	"os"
	"path/filepath"
)

func xdg(env, fallback string) string {
	if v := os.Getenv(env); v != "" {
		return filepath.Join(v, "quagent")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, fallback, "quagent")
}

// DataDir はベースイメージなど長期保持するものの置き場。
func DataDir() string { return xdg("XDG_DATA_HOME", ".local/share") }

// CacheDir はダウンロードしたクラウドイメージの置き場。
func CacheDir() string { return xdg("XDG_CACHE_HOME", ".cache") }

// StateDir は実行中 VM の作業ディレクトリの置き場 (終了時に消す)。
func StateDir() string { return xdg("XDG_STATE_HOME", ".local/state") }

// ImagesDir は焼いたベースイメージの置き場。
func ImagesDir() string { return filepath.Join(DataDir(), "images") }

// RunsDir は run ごとの作業ディレクトリの親。
func RunsDir() string { return filepath.Join(StateDir(), "runs") }

// RunSocketName は run の作業ディレクトリの下に置く、hub からの接続を受ける
// socket の名前。
const RunSocketName = "run.sock"

// RunSocket は run が hub からの接続を受ける socket のパスを返す。
func RunSocket(work string) string { return filepath.Join(work, RunSocketName) }

// OpenCodeSocketName は run の作業ディレクトリの下に置く、hub 向け
// opencode web プロキシの unix socket の名前。
const OpenCodeSocketName = "opencode.sock"

// OpenCodeSocket は run が hub へ opencode web を中継する socket のパスを返す。
func OpenCodeSocket(work string) string { return filepath.Join(work, OpenCodeSocketName) }

// FilesSocketName は run の作業ディレクトリの下に置く、hub 向けファイル
// 読み出し中継の unix socket の名前。
const FilesSocketName = "files.sock"

// FilesSocket は run が hub へ VM のファイル操作を中継する socket のパスを返す。
func FilesSocket(work string) string { return filepath.Join(work, FilesSocketName) }

// LogsDir は run 終了後も残す host 側ログの置き場。
func LogsDir() string { return filepath.Join(StateDir(), "logs") }

// HubSocket は Web 遠隔操作 (hub) が run からの登録を待ち受ける socket。
func HubSocket() string { return filepath.Join(StateDir(), "hub.sock") }

// DiscordHubSocket は Discord Bot 集約 hub (discord-hub) が run からの
// セッション登録と承認依頼を待ち受ける socket。
func DiscordHubSocket() string { return filepath.Join(StateDir(), "discord-hub.sock") }

// HubCredentials は hub の WebAuthn (パスキー) 認証情報を保存するファイル。
// 公開鍵と利用回数だけを保存し、秘密鍵は置かない。
func HubCredentials() string { return filepath.Join(StateDir(), "hub-credentials.json") }

// HubMCPTokens は hub が発行する MCP クライアント用トークンを保存するファイル。
// トークンの平文は置かず、SHA-256 のハッシュと表示用のメタデータだけを保存する。
func HubMCPTokens() string { return filepath.Join(StateDir(), "hub-mcp-tokens.json") }

// HubMCPNotifySecret は hub が discord-hub へ固定セッション hub-mcp として
// 登録するための秘密を保存するファイル。中身は秘密そのものなので 0600 で置く。
func HubMCPNotifySecret() string { return filepath.Join(StateDir(), "hub-mcp-notify-secret") }

// HubTSNetStateDir は hub の内蔵 Tailscale (tsnet) の永続 state ディレクトリ。
// 再起動後も同じノードとして復帰するため、終了時に消さない (0700 で作る)。
func HubTSNetStateDir() string { return filepath.Join(StateDir(), "tsnet") }

// ConfigFile はユーザー設定ファイル (~/.config/quagent/config.json)。
func ConfigFile() string { return filepath.Join(xdg("XDG_CONFIG_HOME", ".config"), "config.json") }

// SkillsDir はユーザー共通スキル (~/.config/quagent/skills) の置き場。
func SkillsDir() string { return filepath.Join(xdg("XDG_CONFIG_HOME", ".config"), "skills") }

// ProxyCacheDir は Docker イメージおよび各言語パッケージの統合キャッシュ置き場 (~/.cache/quagent/proxy)。
func ProxyCacheDir() string { return filepath.Join(CacheDir(), "proxy") }
