package hub

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nananek/quagent/internal/console"
)

// MCPApprovalTimeout は MCP からの承認依頼 (起動・終了) を待つ上限。過ぎたら
// 時間切れとして待ち手を起こし、一覧からも外す。テストで短くできるよう変数にする。
var MCPApprovalTimeout = 10 * time.Minute

// 承認の決着。
const (
	approvalApproved = "approved"
	approvalDenied   = "denied"
	approvalQuestion = "question"
	approvalExpired  = "expired"
)

// 承認の出どころ。
const (
	approvalSourceRun = "run"
	approvalSourceMCP = "mcp"
)

// approvalDecidedByWeb は Web の承認 API から判断したことを表す。
const approvalDecidedByWeb = "web"

// approvalDecidedByDiscord は Discord のボタンから判断したことを表す。
const approvalDecidedByDiscord = "discord"

// runRequestKinds は run の承認コンソールが送る申請の種別。
var runRequestKinds = map[string]bool{
	"request":       true,
	"relaxrequest":  true,
	"prrequest":     true,
	"dockerrequest": true,
	"batchrequest":  true,
	"clip":          true,
	"notice":        true,
}

// runSettlementKinds は決着メッセージの種別 -> 申請の種別。決着で一覧から消す。
var runSettlementKinds = map[string]string{
	"settled":       "request",
	"relaxsettled":  "relaxrequest",
	"prsettled":     "prrequest",
	"dockersettled": "dockerrequest",
	"batchsettled":  "batchrequest",
	"clipsettled":   "clip",
	"noticesettled": "notice",
}

// approvalView は承認待ち一覧の 1 件。API の JSON の形でもある。
type approvalView struct {
	ID          string                   `json:"id"`
	Source      string                   `json:"source"`
	SessionID   string                   `json:"session_id"`
	SessionName string                   `json:"session_name"`
	Kind        string                   `json:"kind"`
	RequestedAt string                   `json:"requested_at"`
	Deadline    string                   `json:"deadline,omitempty"`
	Summary     map[string]any           `json:"summary"`
	Decisions   []console.DecisionOption `json:"decisions,omitempty"`
	// requestedAt は一覧の並び順に使う元の時刻 (JSON には出さない)。
	requestedAt time.Time
}

// runApprovalKey は run の承認待ちを一意にする。合流で内容が変わる申請は同じ
// キーで再送されるため、種別と ID までをキーにする。
type runApprovalKey struct {
	sessionID string
	kind      string
	msgID     int
	noticeKey string
}

type runApproval struct {
	sessionID   string
	sessionName string
	kind        string
	msg         console.Msg
	requestedAt time.Time
	deadline    time.Time
}

// runApprovalRef は判断を組み立てるために取り出した申請の写し。
type runApprovalRef struct {
	SessionID string
	Kind      string
	Msg       console.Msg
}

// approvalRegistry は全セッションの承認待ちを集める hub 全体のメモリ上の一覧。
// run の承認コンソールから届く申請 (source=run) と、MCP からの依頼
// (source=mcp) の両方を扱う。コンソールの中継は独自の goroutine から呼ぶため、
// 状態はすべて mu で守る。
type approvalRegistry struct {
	mu   sync.Mutex
	runs map[runApprovalKey]*runApproval
	mcp  map[string]*mcpApprovalPending

	// onMCPResolved は MCP の承認依頼が決着 (判断・期限切れ) したときに呼ぶ。
	// Discord 中継への決着通知に使う。未設定なら何もしない。
	onMCPResolved func(*mcpApprovalPending)
}

func newApprovalRegistry() *approvalRegistry {
	return &approvalRegistry{
		runs: map[runApprovalKey]*runApproval{},
		mcp:  map[string]*mcpApprovalPending{},
	}
}

// runApprovalID は run の申請を一覧と API で参照するための ID を組み立てる。
func runApprovalID(sessionID, kind string, msgID int) string {
	return fmt.Sprintf("run:%s:%s:%d", sessionID, kind, msgID)
}

// runNoticeApprovalID は ID を持たない通知を notice_key で一意にする ID。
func runNoticeApprovalID(sessionID, noticeKey string) string {
	return fmt.Sprintf("run:%s:notice:%s", sessionID, noticeKey)
}

func runApprovalKeyID(key runApprovalKey) string {
	if key.kind == "notice" {
		return runNoticeApprovalID(key.sessionID, key.noticeKey)
	}
	return runApprovalID(key.sessionID, key.kind, key.msgID)
}

// upsertRun は run の申請を登録する。同じ申請が再送されたら (合流で内容や版が
// 変わったとき) 保存したメッセージと期限を最新にし、最初に見た時刻は保つ。
func (r *approvalRegistry) upsertRun(sess *Session, msg console.Msg) {
	if sess == nil || !runRequestKinds[msg.Type] {
		return
	}
	key := runApprovalKey{sessionID: sess.ID, kind: msg.Type, msgID: msg.ID}
	if msg.Type == "notice" {
		key.noticeKey = strings.TrimSpace(msg.NoticeKey)
		if key.noticeKey == "" {
			return
		}
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.runs[key]
	if e == nil {
		e = &runApproval{sessionID: sess.ID, kind: msg.Type, requestedAt: now}
		r.runs[key] = e
	}
	e.sessionName = sess.Name
	e.msg = msg
	e.deadline = deadlineOf(msg)
}

// settleRun は run の決着メッセージに対応する申請を一覧から外す。
func (r *approvalRegistry) settleRun(sessionID string, msg console.Msg) {
	kind, ok := runSettlementKinds[msg.Type]
	if !ok {
		return
	}
	key := runApprovalKey{sessionID: sessionID, kind: kind, msgID: msg.ID}
	if kind == "notice" {
		key.noticeKey = strings.TrimSpace(msg.NoticeKey)
		if key.noticeKey == "" {
			return
		}
	}
	r.mu.Lock()
	delete(r.runs, key)
	r.mu.Unlock()
}

// dropSession はセッションが登録から外れたとき、そのセッションの申請を外す。
func (r *approvalRegistry) dropSession(sessionID string) {
	r.mu.Lock()
	for key := range r.runs {
		if key.sessionID == sessionID {
			delete(r.runs, key)
		}
	}
	r.mu.Unlock()
}

// runEntry は ID に一致する run の申請を返す。
func (r *approvalRegistry) runEntry(id string) (runApprovalRef, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, e := range r.runs {
		if runApprovalKeyID(key) == id {
			return runApprovalRef{SessionID: e.sessionID, Kind: e.kind, Msg: e.msg}, true
		}
	}
	return runApprovalRef{}, false
}

// mcpApprovalPending は MCP からの承認依頼。待ち手は Done / Wait で決着を待つ。
type mcpApprovalPending struct {
	id          string
	action      string
	tokenName   string
	summary     string
	detail      map[string]any
	requestedAt time.Time
	deadline    time.Time

	done chan struct{}

	mu        sync.Mutex
	decision  string
	decidedBy string
	question  string
}

// ID は承認依頼の ID を返す。
func (p *mcpApprovalPending) ID() string { return p.id }

// Done は決着したら閉じる。
func (p *mcpApprovalPending) Done() <-chan struct{} { return p.done }

// Decision は決着の結果 (approved / denied / question / expired) を返す。
// 未決着なら空。
func (p *mcpApprovalPending) Decision() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.decision
}

// DecidedBy は判断した経路 (web など) を返す。時間切れなら空。
func (p *mcpApprovalPending) DecidedBy() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.decidedBy
}

// Question は質問で決着したときの質問文を返す。それ以外は空。決着した
// あとも保持し、呼び出し側への結果と決着の通知に使う。
func (p *mcpApprovalPending) Question() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.question
}

// Wait は決着を待つ。ctx が先に終わったら ok=false。
func (p *mcpApprovalPending) Wait(ctx context.Context) (decision string, ok bool) {
	select {
	case <-p.done:
		return p.Decision(), true
	case <-ctx.Done():
		return "", false
	}
}

// finish は最初の決着だけを記録する。二度目以降は false。
func (p *mcpApprovalPending) finish(decision, decidedBy string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.decision != "" {
		return false
	}
	p.decision = decision
	p.decidedBy = decidedBy
	close(p.done)
	return true
}

// finishQuestion は質問での決着を記録する。判断した経路と質問文を残す。
// 最初の決着だけを採用し、二度目以降は false。
func (p *mcpApprovalPending) finishQuestion(decidedBy, question string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.decision != "" {
		return false
	}
	p.decision = approvalQuestion
	p.decidedBy = decidedBy
	p.question = question
	close(p.done)
	return true
}

// beginMCPApproval は MCP からの承認依頼を作り、期限を過ぎたら時間切れに
// するタイマーを仕掛ける。承認待ちの一覧にもすぐ現れる。
func (r *approvalRegistry) beginMCPApproval(action, tokenName, summary string, detail map[string]any) *mcpApprovalPending {
	now := time.Now()
	timeout := MCPApprovalTimeout
	p := &mcpApprovalPending{
		id:          "mcp:" + newToken(),
		action:      action,
		tokenName:   tokenName,
		summary:     summary,
		detail:      detail,
		requestedAt: now,
		deadline:    now.Add(timeout),
		done:        make(chan struct{}),
	}
	r.mu.Lock()
	r.mcp[p.id] = p
	r.mu.Unlock()
	time.AfterFunc(timeout, func() { r.expireMCP(p.id, p) })
	return p
}

// expireMCP は期限切れの依頼を一覧から外し、待ち手を時間切れで起こす。
func (r *approvalRegistry) expireMCP(id string, p *mcpApprovalPending) {
	r.mu.Lock()
	if cur := r.mcp[id]; cur == p {
		delete(r.mcp, id)
	}
	r.mu.Unlock()
	if p.finish(approvalExpired, "") && r.onMCPResolved != nil {
		r.onMCPResolved(p)
	}
}

// decideMCP は MCP の承認依頼を決着させる。最初の判断だけを採用し、既に
// 決着済み・期限切れ・未知の ID なら false を返す。
func (r *approvalRegistry) decideMCP(id, decidedBy string, approved bool) bool {
	r.mu.Lock()
	p, ok := r.mcp[id]
	if ok {
		delete(r.mcp, id)
	}
	r.mu.Unlock()
	if !ok {
		return false
	}
	decision := approvalDenied
	if approved {
		decision = approvalApproved
	}
	if !p.finish(decision, decidedBy) {
		return false
	}
	if r.onMCPResolved != nil {
		r.onMCPResolved(p)
	}
	return true
}

// questionMCP は MCP の承認依頼を質問で決着させる (リテイク)。申請は実行
// されず、質問文が呼び出し側へ返る。最初の判断だけを採用し、既に決着済み・
// 期限切れ・未知の ID なら false を返す。
func (r *approvalRegistry) questionMCP(id, decidedBy, question string) bool {
	r.mu.Lock()
	p, ok := r.mcp[id]
	if ok {
		delete(r.mcp, id)
	}
	r.mu.Unlock()
	if !ok {
		return false
	}
	if !p.finishQuestion(decidedBy, question) {
		return false
	}
	if r.onMCPResolved != nil {
		r.onMCPResolved(p)
	}
	return true
}

// list は承認待ちを依頼時刻の古い順に返す。
func (r *approvalRegistry) list() []approvalView {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]approvalView, 0, len(r.runs)+len(r.mcp))
	for key, e := range r.runs {
		out = append(out, approvalView{
			ID:          runApprovalKeyID(key),
			Source:      approvalSourceRun,
			SessionID:   e.sessionID,
			SessionName: e.sessionName,
			Kind:        e.kind,
			RequestedAt: e.requestedAt.UTC().Format(time.RFC3339),
			Deadline:    formatDeadline(e.deadline),
			Summary:     runApprovalSummary(e.msg),
			Decisions:   console.DecisionOptionsFor(e.msg),
			requestedAt: e.requestedAt,
		})
	}
	for _, p := range r.mcp {
		out = append(out, approvalView{
			ID:          p.id,
			Source:      approvalSourceMCP,
			Kind:        "mcp_" + p.action,
			RequestedAt: p.requestedAt.UTC().Format(time.RFC3339),
			Deadline:    formatDeadline(p.deadline),
			Summary: map[string]any{
				"action":     p.action,
				"token_name": p.tokenName,
				"summary":    p.summary,
				"detail":     p.detail,
			},
			Decisions:   console.MCPDecisionOptions(),
			requestedAt: p.requestedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].requestedAt.Equal(out[j].requestedAt) {
			return out[i].requestedAt.Before(out[j].requestedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// deadlineOf は申請メッセージの期限を返す。申告が無ければゼロ値。
func deadlineOf(msg console.Msg) time.Time {
	if msg.DeadlineUnix <= 0 {
		return time.Time{}
	}
	return time.Unix(msg.DeadlineUnix, 0)
}

// formatDeadline は期限を RFC3339 にする。時刻が無ければ空。
func formatDeadline(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// runApprovalSummary は承認待ちページが必要とする項目だけを申請メッセージから
// 写す。種別ごとに表示する項目が違う。
func runApprovalSummary(m console.Msg) map[string]any {
	s := map[string]any{}
	switch m.Type {
	case "request":
		s["reason"] = m.Reason
		s["domains"] = m.Domains
	case "relaxrequest":
		s["reason"] = m.Reason
		s["relax_host"] = m.RelaxHost
		s["relax_headers"] = m.RelaxHeaders
		s["relax_methods"] = m.RelaxMethods
		s["allow_body"] = m.AllowBody
	case "prrequest":
		s["reason"] = m.Reason
		s["repo"] = m.Repo
		s["branch"] = m.Branch
		s["base"] = m.Base
		s["from_branch"] = m.FromBranch
		s["title"] = m.Title
		s["body"] = m.Body
		s["note"] = m.Note
	case "dockerrequest":
		s["docker_registry"] = m.DockerRegistry
		s["docker_repository"] = m.DockerRepository
		s["docker_reference"] = m.DockerReference
	case "batchrequest":
		s["batch_ecosystem"] = m.BatchEcosystem
		s["batch_items"] = m.BatchItems
		s["batch_metadata"] = m.BatchMetadata
		s["batch_revision"] = m.BatchRevision
	case "clip":
		s["size"] = m.Size
		s["text"] = m.Text
	case "notice":
		s["notice_key"] = m.NoticeKey
		s["notice_kind"] = m.NoticeKind
		s["notice_fields"] = m.NoticeFields
		s["notice_interactive"] = m.NoticeInteractive
		s["notice_inputs"] = m.NoticeInputs
	}
	return s
}
