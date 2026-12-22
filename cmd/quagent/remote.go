package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/guest"
	"github.com/nananek/quagent/internal/remote"
)

// cliWrapperWriteFile はゲストに置く /usr/local/bin/quagent ラッパー (cloud-init の
// write_files 断片)。既存の quagent-guest バイナリに __cli サブコマンドを付けて呼ぶ。
func cliWrapperWriteFile() string {
	return writeFileItem("/usr/local/bin/quagent", "0755", `#!/bin/sh
exec /usr/local/bin/quagent-guest __cli "$@"
`)
}

// writeFileItem は cloud-init の write_files に 1 つ項目を足す。
func writeFileItem(path, perms, content string) string {
	return fmt.Sprintf("  - path: %s\n    permissions: '%s'\n    content: |\n%s", path, perms, indentBlock(content, "      "))
}

// remoteSSHDWriteFile は remote agent モードで sshd を 127.0.0.1 だけで待ち受け
// させるスクリプト (cloud-init の write_files 断片)。
func remoteSSHDWriteFile() string {
	return writeFileItem("/usr/local/sbin/quagent-remote-sshd.sh", "0755", `#!/bin/bash
set -e
ssh-keygen -A >/dev/null 2>&1 || true
install -d -m 0755 /etc/ssh/sshd_config.d
cat > /usr/local/bin/quagent-remote-command <<'EOF'
#!/bin/bash
log="$HOME/.quagent/ssh-commands.log"
(umask 077; mkdir -p "$HOME/.quagent"; : >> "$log"; chmod 600 "$log") 2>/dev/null
__quagent_log_ssh_command() {
  local cmd=${1//$'\r'/\\r}
  cmd=${cmd//$'\n'/\\n}
  cmd=${cmd//$'\t'/\\t}
  local ts
  printf -v ts '%(%s)T' -1
  printf '%s\t%s\n' "$ts" "${cmd:0:4096}" >> "$log" 2>/dev/null
}
if [ -n "${SSH_ORIGINAL_COMMAND:-}" ]; then
  __quagent_log_ssh_command "$SSH_ORIGINAL_COMMAND"
  exec /usr/local/bin/quagent-guest __sandbox -- /bin/bash -c "$SSH_ORIGINAL_COMMAND"
fi
exec /usr/local/bin/quagent-guest __sandbox -- /bin/bash -l
EOF
chmod 0755 /usr/local/bin/quagent-remote-command
cat > /etc/ssh/sshd_config.d/00-quagent-remote.conf <<'EOF'
ListenAddress 127.0.0.1
AddressFamily inet
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin no
AllowUsers agent
PubkeyAuthentication yes
PermitEmptyPasswords no
AllowTcpForwarding no
AllowAgentForwarding no
AllowStreamLocalForwarding no
PermitTunnel no
X11Forwarding no
ForceCommand /usr/local/bin/quagent-remote-command
EOF
if [ -f /etc/ssh/sshd_config ] && ! grep -q '^Include /etc/ssh/sshd_config.d' /etc/ssh/sshd_config; then
  sed -i '1i Include /etc/ssh/sshd_config.d/*.conf' /etc/ssh/sshd_config
fi
for u in sshd-vsock.socket sshd-unix-local.socket ssh.socket sshd.socket; do
  systemctl mask --now "$u" 2>/dev/null || true
done
for u in sshd.service ssh.service; do
  systemctl unmask "$u" 2>/dev/null || true
  systemctl enable "$u" 2>/dev/null || true
done
systemctl restart sshd.service 2>/dev/null || systemctl restart ssh.service
`)
}

// remoteHistoryWriteFile は remote agent の SSH 対話シェルで実行されたコマンドを
// ~/.quagent/ssh-commands.log に記録する /etc/profile.d スクリプト (cloud-init の
// write_files 断片)。非対話の `ssh host command` は quagent-remote-command が記録する。
func remoteHistoryWriteFile() string {
	return writeFileItem("/etc/profile.d/quagent-remote-history.sh", "0644", remoteHistorySnippet)
}

// remoteHistorySnippet は PS0 (コマンドを読み込んだ直後、実行前) で履歴を 1 行
// 追記する。PROMPT_COMMAND は直前のプロンプトで記録済みの履歴番号を覚えておき、
// 同じ履歴を二重に書かない。対話シェル以外 (host の bash -lc など) では何もしない。
const remoteHistorySnippet = `# quagent: remote agent の上ペインに出すため、SSH 経由で実行されたコマンドを記録する
case $- in
  *i*) ;;
  *) return 0 ;;
esac
if [ -z "${QUAGENT_SSH_HISTORY_HOOK:-}" ]; then
  QUAGENT_SSH_HISTORY_HOOK=1
  __quagent_ssh_history_log="$HOME/.quagent/ssh-commands.log"
  __quagent_ssh_history_append() {
    local cmd=${1//$'\r'/\\r} ts
    cmd=${cmd//$'\n'/\\n}
    cmd=${cmd//$'\t'/\\t}
    printf -v ts '%(%s)T' -1
    printf '%s\t%s\n' "$ts" "${cmd:0:4096}" >> "$__quagent_ssh_history_log" 2>/dev/null
    return 0
  }
  __quagent_ssh_history_ps0() {
    local entry num cmd
    entry=$(HISTTIMEFORMAT= history 1 2>/dev/null) || return 0
    [[ $entry =~ ^[[:space:]]*([0-9]+)[[:space:]]+(.*)$ ]] || return 0
    num=${BASH_REMATCH[1]}
    cmd=${BASH_REMATCH[2]}
    [[ ${__quagent_ssh_history_seen:-} =~ ^[0-9]+$ ]] || return 0
    if (( num > __quagent_ssh_history_seen )); then
      __quagent_ssh_history_append "$cmd"
    fi
    return 0
  }
  __quagent_ssh_history_prompt() {
    local entry
    entry=$(HISTTIMEFORMAT= history 1 2>/dev/null)
    if [[ $entry =~ ^[[:space:]]*([0-9]+)[[:space:]] ]]; then
      __quagent_ssh_history_seen=${BASH_REMATCH[1]}
    else
      __quagent_ssh_history_seen=0
    fi
    if [ -n "${__quagent_ssh_history_prev_prompt:-}" ]; then
      eval "$__quagent_ssh_history_prev_prompt"
    fi
    return 0
  }
  __quagent_ssh_history_prev_prompt="${PROMPT_COMMAND-}"
  PROMPT_COMMAND=__quagent_ssh_history_prompt
  PS0='$(__quagent_ssh_history_ps0)'"${PS0:-}"
  (umask 077; mkdir -p "$HOME/.quagent"; : >> "$__quagent_ssh_history_log"; chmod 600 "$__quagent_ssh_history_log") 2>/dev/null
fi
`

// remoteMaskUnits は remote agent モードで起動直後に止める ssh のソケット。
// sshd.service 自体は後段のスクリプトで 127.0.0.1 限定で起動する。
func remoteMaskUnits() []string {
	return []string{"sshd-vsock.socket", "sshd-unix-local.socket", "ssh.socket", "sshd.socket"}
}

// checkRemoteSSH は remote agent モードの sshd が 127.0.0.1:22 だけを待ち受けている
// ことを確かめる。vmnet 外向き (0.0.0.0 など) や vsock に開いていれば起動をやめる。
func checkRemoteSSH(g vmGuest) error {
	script := "ss -Hln -A inet,vsock | awk '$5 ~ /:22$/ {print $5}'"
	out, err := g.sh(script+"; true", nil)
	if err != nil {
		return fmt.Errorf("remote sshd の待ち受けを確かめられない: %v: %s", err, out)
	}
	return validateRemoteSSHListeners(string(out))
}

// validateRemoteSSHListeners は ss の待ち受け一覧 (アドレス列) を検査する。
func validateRemoteSSHListeners(out string) error {
	var foundLoopback bool
	var bad []string
	for _, line := range strings.Split(out, "\n") {
		addr := strings.TrimSpace(line)
		if addr == "" {
			continue
		}
		// 127.0.0.1:22 だけを許可する (IPv6 の ::1 も待ち受けていない前提)。
		if addr == "127.0.0.1:22" {
			foundLoopback = true
			continue
		}
		bad = append(bad, addr)
	}
	if len(bad) > 0 {
		return fmt.Errorf("remote sshd が loopback 以外で待ち受けている: %s", strings.Join(bad, ", "))
	}
	if !foundLoopback {
		return fmt.Errorf("remote sshd が 127.0.0.1:22 で待ち受けていない")
	}
	return nil
}

// startRemoteAccess はゲストの authorized_keys を設定して Tailscale sidecar を起動する。
func startRemoteAccess(g vmGuest, cfg *config.Config, work string) (*remote.Access, error) {
	pol := cfg.Remote
	authKey, err := pol.AuthKey()
	if err != nil {
		return nil, err
	}
	keys, err := pol.AuthorizedKeysResolved()
	if err != nil {
		return nil, err
	}
	script := `umask 077 && mkdir -p ~/.ssh && cat > ~/.ssh/authorized_keys && chmod 700 ~/.ssh && chmod 600 ~/.ssh/authorized_keys`
	if out, err := g.sh(script, bytes.NewReader([]byte(strings.Join(keys, "\n")+"\n"))); err != nil {
		return nil, fmt.Errorf("SSH 公開鍵を VM に書けない: %v: %s", err, out)
	}
	hostname := remote.Hostname(pol.HostnamePrefixResolved(), filepathBase(work))
	access, err := remote.Start(context.Background(), remote.Config{
		WorkDir:       work,
		Hostname:      hostname,
		AuthKey:       authKey,
		SSHPort:       pol.SSHPortResolved(),
		CID:           g.cid,
		DialGuest:     func() (net.Conn, error) { return guest.DialSSH(g.cid) },
		TailscaleBin:  pol.TailscaleBinResolved(),
		TailscaledBin: pol.TailscaledBinResolved(),
		Logf:          logf,
	})
	if err != nil {
		return nil, err
	}
	logf("remote login: ssh agent@%s (port %d, tailscale node %s)", access.Info.DNSName, access.Info.SSHPort, access.Info.Hostname)
	if len(access.Info.IPs) > 0 {
		logf("remote agent: tailscale ip %s", strings.Join(access.Info.IPs, ", "))
	}
	return access, nil
}

// filepathBase は filepath.Base の薄いラッパ (テストで差し替えやすくする)。
func filepathBase(p string) string {
	p = strings.TrimRight(p, "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// cmdRemoteStatus は remote agent の上ペインに接続情報と SSH コマンド履歴を出す。
// 端末上ではマウス対応の TUI で表示し、--once・端末でない標準出力・TERM=dumb の
// ときは従来のフレーム上書き表示を使う。
func cmdRemoteStatus(args []string) error {
	fs := flag.NewFlagSet("remote status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	work := fs.String("work", "", "run の作業ディレクトリ")
	once := fs.Bool("once", false, "1 回だけ表示して終了する")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *work == "" {
		return fmt.Errorf("--work が必要")
	}
	if !*once && isTerminal(os.Stdout) && os.Getenv("TERM") != "dumb" {
		return runRemoteStatusTUI(*work)
	}
	path := remote.InfoPath(*work)
	fmt.Fprint(os.Stdout, "\x1b[?25l")
	defer fmt.Fprint(os.Stdout, "\x1b[?25h")
	for {
		printRemoteStatus(os.Stdout, path)
		if *once {
			return nil
		}
		time.Sleep(2 * time.Second)
	}
}

// printRemoteStatus は表示内容をフレーム化し、1 回の Write で出す。
// 全画面クリア (\x1b[2J) は取得完了まで画面が空になって点滅するため使わず、
// カーソルを左上へ戻して行単位で上書きし、残りを \x1b[J で消す。
func printRemoteStatus(w io.Writer, infoPath string) {
	var body bytes.Buffer
	writeRemoteStatus(&body, infoPath)

	var frame bytes.Buffer
	frame.WriteString("\x1b[H")
	lines := strings.Split(strings.TrimSuffix(body.String(), "\n"), "\n")
	for _, line := range lines {
		frame.WriteString(line)
		frame.WriteString("\x1b[K\n")
	}
	frame.WriteString("\x1b[J")
	_, _ = w.Write(frame.Bytes())
}

// 上ペインの装飾。承認コンソール (internal/console/client.go) と同じく、
// 見出しは太字＋シアン、ラベルは太字、補足はグレーの淡色にする。
const (
	remoteANSIReset      = "\x1b[0m"
	remoteANSIBold       = "\x1b[1m"
	remoteANSIBoldCyan   = "\x1b[1;36m"
	remoteANSIDim        = "\x1b[90m"
	remoteStatusLabelLen = 10
	remoteRepoMaxRunes   = 160
)

// remoteStatusColor は上ペインの装飾を出すかを返す。NO_COLOR が設定されている
// ときと TERM=dumb のときは装飾しない。
func remoteStatusColor() bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	return os.Getenv("TERM") != "dumb"
}

func remoteStyle(enabled bool, code, s string) string {
	if !enabled || s == "" {
		return s
	}
	return code + s + remoteANSIReset
}

// readRemoteRepoPaths は infoPath と同じディレクトリの meta.json から、開いている
// リポジトリの表示名を読む。表示名はリモート (origin) の URL で、取れないときは
// ディレクトリ名だけにする。ホスト側のパス (ローカルのユーザー名を含む) は
// 表示にもコピーにも出さない。meta.json が無い・壊れているときは nil を返す。
func readRemoteRepoPaths(infoPath string) []string {
	b, err := os.ReadFile(filepath.Join(filepath.Dir(infoPath), "meta.json"))
	if err != nil {
		return nil
	}
	var m runMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return nil
	}
	paths := m.Repos
	if len(paths) == 0 && m.Repo != "" {
		paths = []string{m.Repo}
	}
	var out []string
	for _, p := range paths {
		if p != "" {
			out = append(out, repoDisplayName(p))
		}
	}
	return out
}

var repoDisplayCache sync.Map // ホスト側パス -> 表示名

// repoDisplayName はリポジトリの表示名を返す。origin の URL が取れればそれを
// (資格情報を除いて) 使い、取れなければディレクトリ名だけにする。
func repoDisplayName(path string) string {
	if v, ok := repoDisplayCache.Load(path); ok {
		return v.(string)
	}
	name := filepath.Base(path)
	if looksLikeRemoteURL(path) {
		// meta.json にはリモートスポーンの表示用 URL を入れる。ホストの一時領域の
		// パスは見せず、資格情報も落とす。
		if url := stripURLCredentials(strings.TrimSpace(path)); url != "" {
			name = url
		}
		repoDisplayCache.Store(path, name)
		return name
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", path, "remote", "get-url", "origin").Output()
	if err == nil {
		if url := stripURLCredentials(strings.TrimSpace(string(out))); url != "" {
			name = url
		}
	}
	repoDisplayCache.Store(path, name)
	return name
}

// looksLikeRemoteURL は git の remote URL (scheme://... か scp 形式の user@host:path)
// かを返す。ローカルのパスと区別する。
func looksLikeRemoteURL(s string) bool {
	if strings.Contains(s, "://") {
		return true
	}
	at := strings.Index(s, "@")
	colon := strings.Index(s, ":")
	return at > 0 && colon > at && !strings.Contains(s[:at], "/")
}

// stripURLCredentials は URL のユーザー情報 (user:pass@) を除く。
// git@github.com:owner/repo.git のような scp 形式はそのまま返す。
func stripURLCredentials(url string) string {
	i := strings.Index(url, "://")
	if i < 0 {
		return url
	}
	rest := url[i+3:]
	slash := strings.Index(rest, "/")
	authority := rest
	if slash >= 0 {
		authority = rest[:slash]
	}
	// ユーザー情報はホスト部 (最初の / まで) にしか無い。パスに @ を含む URL で
	// LastIndex を使うと資格情報を落とし損ねる。
	at := strings.LastIndex(authority, "@")
	if at < 0 {
		return url
	}
	return url[:i+3] + rest[at+1:]
}

func writeRemoteStatus(w io.Writer, infoPath string) {
	color := remoteStatusColor()
	title := func(s string) string { return remoteStyle(color, remoteANSIBoldCyan, s) }
	bold := func(s string) string { return remoteStyle(color, remoteANSIBold, s) }
	dim := func(s string) string { return remoteStyle(color, remoteANSIDim, s) }

	info, err := remote.ReadInfo(infoPath)
	if err != nil {
		fmt.Fprintln(w, title("quagent remote agent"))
		fmt.Fprintln(w)
		fmt.Fprintf(w, "remote.json を読めない: %v\n", err)
		return
	}
	fmt.Fprintln(w, title("quagent remote agent (Tailscale / SSH)"))
	fmt.Fprintln(w, dim(strings.Repeat("-", 40)))
	labelCol := func(label string) string {
		l := label + ":"
		return bold(l) + strings.Repeat(" ", max(0, remoteStatusLabelLen-len(l)))
	}
	for i, p := range readRemoteRepoPaths(infoPath) {
		val := clipRunes(console.Sanitize(p), remoteRepoMaxRunes)
		if i == 0 {
			fmt.Fprintf(w, "%s%s\n", labelCol("repo"), val)
		} else {
			fmt.Fprintf(w, "%s%s\n", strings.Repeat(" ", remoteStatusLabelLen), val)
		}
	}
	fmt.Fprintf(w, "%s%s\n", labelCol("node"), info.Hostname)
	if info.DNSName != "" {
		fmt.Fprintf(w, "%s%s\n", labelCol("dns"), info.DNSName)
	}
	if len(info.IPs) > 0 {
		fmt.Fprintf(w, "%s%s\n", labelCol("ip"), strings.Join(info.IPs, ", "))
	}
	fmt.Fprintf(w, "%s%s\n", labelCol("ssh"), info.SSHCommand)
	fmt.Fprintf(w, "%s%s\n", labelCol("cli"), dim("VM 内で quagent help を実行"))
	fmt.Fprintln(w)
	fmt.Fprintln(w, bold("SSH コマンド履歴:"))
	if info.CID == 0 {
		return
	}
	raw, err := fetchRemoteHistory(info.CID, remoteHistoryDisplay)
	if err != nil {
		fmt.Fprintf(w, "履歴を取得できない: %v\n", err)
		return
	}
	writeRemoteHistory(w, raw)
}

const remoteHistoryDisplay = 20

// remoteHistoryCommand はゲストの SSH コマンド履歴を末尾から limit 行読むコマンド。
func remoteHistoryCommand(limit int) string {
	return "tail -n " + strconv.Itoa(limit) + " $HOME/.quagent/ssh-commands.log 2>/dev/null || true"
}

// fetchRemoteHistory はゲストの SSH コマンド履歴ログを limit 行読む。
// remoteHistorySnapshotName は hub のセッション画面が読む SSH コマンド履歴の
// スナップショットのファイル名 (作業ディレクトリ直下)。
const remoteHistorySnapshotName = "remote-history.log"

// writeRemoteHistorySnapshot はゲストから取得した履歴を作業ディレクトリへ
// 原子的に書き出す。内容が同じなら書き直さない。失敗は表示側の都合なので
// 呼び出し側へは返さない。
func writeRemoteHistorySnapshot(work, raw string) {
	if raw == "" {
		return
	}
	path := filepath.Join(work, remoteHistorySnapshotName)
	if cur, err := os.ReadFile(path); err == nil && string(cur) == raw {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(raw), 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

func fetchRemoteHistory(cid uint32, limit int) (string, error) {
	g := vmGuest{cid: cid}
	out, err := g.sh(remoteHistoryCommand(limit), nil)
	return string(out), err
}

// writeRemoteHistory はゲストの履歴ログ (epoch<TAB>command 行) を上ペイン向けに整形する。
func writeRemoteHistory(w io.Writer, raw string) {
	for _, line := range formatRemoteHistory(raw, remoteHistoryDisplay, remoteStatusColor()) {
		fmt.Fprintln(w, line)
	}
}

// formatRemoteHistory はゲストの履歴ログ (epoch<TAB>command 行) を表示行へ整形する。
// limit が正なら末尾 limit 件だけを残す。ゲストから渡される文字列は制御文字を
// 無害化し、長すぎるコマンドは切り詰める。
func formatRemoteHistory(raw string, limit int, color bool) []string {
	entries := parseRemoteHistory(raw)
	if len(entries) == 0 {
		return []string{"  (まだコマンドはありません)"}
	}
	if limit > 0 && len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		cmd := clipRunes(console.Sanitize(e.Command), 160)
		if e.At.IsZero() {
			lines = append(lines, "          "+cmd)
		} else {
			ts := remoteStyle(color, remoteANSIDim, e.At.Local().Format("15:04:05"))
			lines = append(lines, ts+"  "+cmd)
		}
	}
	return lines
}

type remoteHistoryEntry struct {
	At      time.Time
	Command string
}

func parseRemoteHistory(raw string) []remoteHistoryEntry {
	var entries []remoteHistoryEntry
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		var e remoteHistoryEntry
		cmd := line
		if tsStr, rest, ok := strings.Cut(line, "\t"); ok {
			if sec, err := strconv.ParseInt(tsStr, 10, 64); err == nil {
				e.At = time.Unix(sec, 0)
				cmd = rest
			}
		}
		if cmd == "" {
			continue
		}
		e.Command = cmd
		entries = append(entries, e)
	}
	return entries
}

func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
