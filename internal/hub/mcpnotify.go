package hub

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/atomicfile"
	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/notifyhub"
	"github.com/nananek/quagent/internal/paths"
)

// mcpNotifySessionID は hub が discord-hub へ登録する固定のセッション ID。
// run のセッション ID (日時と乱数) とは衝突しない形にする。
const mcpNotifySessionID = "hub-mcp"

// mcpNotifyKind は MCP 承認のアクションを notifyhub の種別へ写す。
func mcpNotifyKind(action string) string {
	if action == mcpActionTerminate {
		return "mcpterminate"
	}
	return "mcplaunch"
}

// mcpNotifySettledKind は決着メッセージの種別を返す。
func mcpNotifySettledKind(action string) string {
	if action == mcpActionTerminate {
		return "mcpterminatesettled"
	}
	return "mcplaunchsettled"
}

// mcpNotifyRelay は MCP の承認依頼を Discord へ中継する。Web hub 自身が
// notifyhub のクライアント (固定セッション hub-mcp) として discord-hub へ
// 登録し、承認依頼を送る。判断は Web の承認待ち画面と Discord の先着で、
// 決着は承認レジストリの onMCPResolved から受けて Discord のカードへ返す。
// 期限は Web hub が管理し、Discord 側の時間切れは判断として扱わない。
type mcpNotifyRelay struct {
	srv    *Server
	bridge *notifyhub.Bridge

	mu   sync.Mutex
	seq  map[int]string // Discord 側の連番 -> 承認 ID
	byID map[string]int // 承認 ID -> 連番
	next int
}

// EnableMCPDiscordNotify は MCP 承認の Discord 中継を開始する。Discord が
// 設定されていない hub では呼ばない。秘密を用意できない場合は中継なしで
// hub を続けるため、呼び出し側はエラーをログに留めて起動を止めない。
func (s *Server) EnableMCPDiscordNotify() error {
	secret, err := loadOrCreateMCPNotifySecret()
	if err != nil {
		return err
	}
	relay := &mcpNotifyRelay{
		srv:  s,
		seq:  map[int]string{},
		byID: map[string]int{},
		next: mcpNotifySeqBase(),
	}
	bridge := notifyhub.StartBridge(notifyhub.BridgeConfig{
		Socket:    paths.DiscordHubSocket(),
		SessionID: mcpNotifySessionID,
		Secret:    secret,
		Repo:      "quagent hub (MCP)",
	}, relay, func(msg string) { s.logf("%s", msg) })
	relay.bridge = bridge
	s.mcpNotify = relay
	s.mcpApprovalCreated = relay.Created
	return nil
}

// mcpNotifySeqBase は連番の開始値を乱数でずらす。中継が再起動しても、
// 再起動前のカードの連番と新しい承認が重なりにくくするため。
func mcpNotifySeqBase() int {
	n, err := rand.Int(rand.Reader, big.NewInt(90000))
	if err != nil {
		return 10000
	}
	return int(n.Int64()) + 10000
}

// Created は mcpApprovalCreated の差し込み口。承認依頼を Discord へ送る。
func (r *mcpNotifyRelay) Created(view approvalView) {
	summary, _ := view.Summary["summary"].(string)
	detail, _ := view.Summary["detail"].(map[string]any)
	action, _ := view.Summary["action"].(string)
	r.mu.Lock()
	seq := r.next
	r.next++
	r.seq[seq] = view.ID
	r.byID[view.ID] = seq
	r.mu.Unlock()
	msg := console.Msg{
		Type:   mcpNotifyKind(action),
		ID:     seq,
		Reason: summary,
		Text:   mcpNotifyDetailText(detail),
	}
	if t, err := time.Parse(time.RFC3339, view.Deadline); err == nil {
		msg.DeadlineUnix = t.Unix()
	}
	r.bridge.Observe(msg)
}

// mcpNotifyDetailFields は詳細の表示順と見出し。ここに無いキーは元の
// 名前のまま後ろへ出す。
var mcpNotifyDetailFields = []struct {
	key, label, zero string
}{
	{"urls", "リポジトリ", ""},
	{"repo", "リポジトリ", ""},
	{"session_name", "セッション", ""},
	{"session_id", "セッション ID", ""},
	{"agent", "エージェント", "既定 (opencode)"},
	{"remote", "リモートログイン", ""},
	{"image", "イメージ", "既定"},
	{"branch", "ブランチ", "既定ブランチ"},
	{"cpus", "CPU", "既定"},
	{"mem_mib", "メモリ", "既定"},
	{"tools", "外部ツール", "既定"},
	{"with_tools", "追加するツール", "なし"},
	{"without_tools", "除外するツール", "なし"},
	{"allow", "許可ドメイン", "なし"},
	{"local_head", "ローカル HEAD", ""},
	{"nested_virt", "Nested Virtualization", ""},
	{"pr_approval_off", "PR 承認の省略", ""},
	{"note", "備考", ""},
}

// mcpNotifyDetailText は承認の詳細をカード本文向けの行へ整える。未指定を
// 意味するゼロ値 (空文字、0、false、空のリスト) は行ごと省き、指定された
// 項目だけを見出し付きで並べる。
func mcpNotifyDetailText(detail map[string]any) string {
	if len(detail) == 0 {
		return ""
	}
	seen := map[string]bool{}
	var lines []string
	for _, f := range mcpNotifyDetailFields {
		v, ok := detail[f.key]
		if !ok {
			continue
		}
		seen[f.key] = true
		s := mcpNotifyDetailValue(f.key, v)
		if s == "" {
			s = f.zero
		}
		if s != "" {
			lines = append(lines, f.label+": "+s)
		}
	}
	keys := make([]string, 0, len(detail))
	for k := range detail {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		if s := mcpNotifyDetailValue(k, detail[k]); s != "" {
			lines = append(lines, k+": "+s)
		}
	}
	return strings.Join(lines, "\n")
}

// mcpNotifyDetailValue は値をカード向けの文字列にする。未指定を意味する
// ゼロ値は空を返す。
func mcpNotifyDetailValue(key string, v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(t)
	case bool:
		return mcpNotifyBoolText(key, t)
	case int:
		return mcpNotifyNumberValue(key, int64(t))
	case int64:
		return mcpNotifyNumberValue(key, t)
	case float64:
		if t == float64(int64(t)) {
			return mcpNotifyNumberValue(key, int64(t))
		}
		return fmt.Sprintf("%v", t)
	case []string:
		parts := make([]string, 0, len(t))
		for _, e := range t {
			if s := strings.TrimSpace(e); s != "" {
				parts = append(parts, s)
			}
		}
		return mcpNotifyListValue(key, parts)
	case []any:
		parts := make([]string, 0, len(t))
		for _, e := range t {
			if s := mcpNotifyDetailValue("", e); s != "" {
				parts = append(parts, s)
			}
		}
		return mcpNotifyListValue(key, parts)
	}
	return fmt.Sprintf("%v", v)
}

// mcpNotifyBoolText は真偽値の項目を、項目の意味に沿った文言にする。
func mcpNotifyBoolText(key string, b bool) string {
	switch key {
	case "local_head":
		if b {
			return "使う"
		}
		return "使わない"
	case "pr_approval_off":
		if b {
			return "省略する"
		}
		return "省略しない"
	}
	if b {
		return "有効"
	}
	return "無効"
}

func mcpNotifyNumberValue(key string, n int64) string {
	if n == 0 {
		return ""
	}
	if key == "mem_mib" {
		if n >= 1024 && n%1024 == 0 {
			return fmt.Sprintf("%d GiB", n/1024)
		}
		return fmt.Sprintf("%d MiB", n)
	}
	return fmt.Sprintf("%d", n)
}

// mcpNotifyListValue はリストを 1 行へつなぐ。リポジトリの URL だけは
// 複数あるときに 1 行 1 件で並べる。
func mcpNotifyListValue(key string, parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	if key == "urls" {
		return strings.Join(parts, "\n")
	}
	return strings.Join(parts, ", ")
}

// ApplyDecision は notifyhub.DecisionApplier の実装。Discord のボタン判断を
// 承認レジストリへ渡す。時間切れなどの通知は判断として扱わない (期限は
// Web hub が管理する)。Web 側が先に決着させた場合はレジストリが false を
// 返し、その決着は Resolved 経由でカードへ届いている。
func (r *mcpNotifyRelay) ApplyDecision(msg console.Msg) (bool, error) {
	if msg.Type != "mcpdecide" {
		return false, nil
	}
	r.mu.Lock()
	id, ok := r.seq[msg.ID]
	r.mu.Unlock()
	if !ok {
		return false, nil
	}
	switch msg.Status {
	case access.Approved:
		return r.srv.approvals.decideMCP(id, approvalDecidedByDiscord, true), nil
	case access.Denied:
		return r.srv.approvals.decideMCP(id, approvalDecidedByDiscord, false), nil
	case access.Question:
		if strings.TrimSpace(msg.Question) == "" {
			return false, nil
		}
		return r.srv.approvals.questionMCP(id, approvalDecidedByDiscord, msg.Question), nil
	}
	return false, nil
}

// Resolved は承認レジストリの onMCPResolved から呼ばれる。決着を Discord の
// カードへ返す。判断の経路 (Web / Discord) と結果を本文に添える。
func (r *mcpNotifyRelay) Resolved(p *mcpApprovalPending) {
	r.mu.Lock()
	seq, ok := r.byID[p.id]
	if ok {
		delete(r.byID, p.id)
		delete(r.seq, seq)
	}
	r.mu.Unlock()
	if !ok {
		return
	}
	msg := console.Msg{
		Type: mcpNotifySettledKind(p.action),
		ID:   seq,
	}
	switch p.Decision() {
	case approvalApproved:
		msg.Status = access.Approved
		msg.Text = "承認されました" + mcpNotifyDecidedBySuffix(p.DecidedBy())
	case approvalDenied:
		msg.Status = access.Denied
		msg.Text = "拒否されました" + mcpNotifyDecidedBySuffix(p.DecidedBy())
	case approvalQuestion:
		msg.Status = access.Question
		msg.Question = p.Question()
		msg.Text = "質問で差し戻しました: " + p.Question() + mcpNotifyDecidedBySuffix(p.DecidedBy())
	default:
		msg.Status = access.TimedOut
		msg.Text = "期限切れになりました"
	}
	r.bridge.Observe(msg)
}

func mcpNotifyDecidedBySuffix(decidedBy string) string {
	switch decidedBy {
	case approvalDecidedByWeb:
		return " (Web)"
	case approvalDecidedByDiscord:
		return " (Discord)"
	}
	return ""
}

// loadOrCreateMCPNotifySecret は discord-hub 登録用の秘密を読む。無ければ
// 生成して 0600 で保存する。権限が広い既存ファイルは使わない。
func loadOrCreateMCPNotifySecret() (string, error) {
	path := paths.HubMCPNotifySecret()
	if b, err := os.ReadFile(path); err == nil {
		info, statErr := os.Stat(path)
		if statErr != nil {
			return "", statErr
		}
		if err := atomicfile.CheckNotWorldAccessible(info.Mode().Perm()); err != nil {
			return "", fmt.Errorf("%s の権限が広すぎる (0600 にすること)", path)
		}
		secret := strings.TrimSpace(string(b))
		if secret == "" {
			return "", fmt.Errorf("%s が空", path)
		}
		return secret, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	secret := hex.EncodeToString(raw[:])
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			// 同時に作られた側を読む。
			return loadOrCreateMCPNotifySecret()
		}
		return "", err
	}
	if _, err := f.WriteString(secret + "\n"); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return secret, nil
}
