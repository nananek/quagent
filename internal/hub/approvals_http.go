package hub

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
)

// maxApprovalAPIBody は承認の判断 API が受け取る JSON の上限。
const maxApprovalAPIBody = 8 << 10

// runDecisionType は run の申請種別 -> 判断メッセージの種別。
var runDecisionType = map[string]string{
	"request":       "decide",
	"relaxrequest":  "relaxdecide",
	"prrequest":     "prdecide",
	"dockerrequest": "dockerdecide",
	"batchrequest":  "batchdecide",
	"clip":          "clipdecide",
}

// runDecisionKinds は申請種別ごとに許す承認の種類。空は種類を取らない申請
// (成立するかどうかだけを決める)。
var runDecisionKinds = map[string][]string{
	"request":       {"once", "session", "always"},
	"relaxrequest":  {"once", "session"},
	"batchrequest":  {"once", "session"},
	"prrequest":     nil,
	"dockerrequest": nil,
	"clip":          nil,
}

// questionAllowedKinds は質問 (問い返し) を返せる申請種別。
var questionAllowedKinds = map[string]bool{
	"request":      true,
	"relaxrequest": true,
}

// approvalDecisionReq は POST /api/approvals/decide の本文。
type approvalDecisionReq struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Kind     string `json:"kind"`
	Question string `json:"question"`
}

// handleApprovalsPage は全セッションの承認待ちを並べる画面を返す。設定画面と
// 同じく運用者だけに見せる。
func (s *Server) handleApprovalsPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "GET で呼んでください", http.StatusMethodNotAllowed)
		return
	}
	kind, _ := s.authenticate(r)
	switch kind {
	case authOperator:
		s.renderApprovals(w)
	case authNone:
		s.renderLogin(w, http.StatusUnauthorized)
	default:
		s.unauthorized(w)
	}
}

// handleApprovalsAPI は承認待ちの一覧を返す (GET /api/approvals)。運用者専用で、
// セッションに束縛された端末や MCP のトークンからは使えない。
func (s *Server) handleApprovalsAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "GET で呼んでください", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireOperator(w, r) {
		return
	}
	writeJSON(w, map[string]any{"approvals": s.approvals.list()})
}

// handleApprovalDecision は承認待ちに判断を送る (POST /api/approvals/decide)。
// 送り先は run の承認コンソールか、MCP の依頼を待っている待ち手。
func (s *Server) handleApprovalDecision(w http.ResponseWriter, r *http.Request) {
	if !s.requirePost(w, r) {
		return
	}
	if !s.checkOrigin(w, r) {
		return
	}
	if !s.requireOperator(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxApprovalAPIBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req approvalDecisionReq
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "リクエストを読めない", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.ID) == "" {
		http.Error(w, "承認待ちの ID が無い", http.StatusBadRequest)
		return
	}
	if ref, ok := s.approvals.runEntry(req.ID); ok {
		s.decideRunApproval(w, ref, req)
		return
	}
	s.decideMCPApproval(w, req)
}

// decideRunApproval は run の申請に判断を送る。判断メッセージをそのセッションの
// 常設中継から console.sock へ流すだけで、一覧からは消さない (消えるのは
// コンソールが決着を broadcast したとき)。
func (s *Server) decideRunApproval(w http.ResponseWriter, ref runApprovalRef, req approvalDecisionReq) {
	decideType, ok := runDecisionType[ref.Kind]
	if !ok {
		http.Error(w, "この申請には判断を送れない", http.StatusBadRequest)
		return
	}
	msg := console.Msg{Type: decideType, ID: ref.Msg.ID}
	switch req.Status {
	case string(access.Approved):
		if !allowedDecisionKind(ref.Kind, req.Kind) {
			http.Error(w, "承認の種類がこの申請に合わない", http.StatusBadRequest)
			return
		}
		msg.Status = access.Approved
		msg.Kind = access.Kind(req.Kind)
	case string(access.Denied):
		if req.Kind != "" {
			http.Error(w, "拒否に承認の種類は指定できない", http.StatusBadRequest)
			return
		}
		msg.Status = access.Denied
	case string(access.Question):
		if !questionAllowedKinds[ref.Kind] {
			http.Error(w, "この申請には質問を返せない", http.StatusBadRequest)
			return
		}
		if req.Kind != "" {
			http.Error(w, "質問に承認の種類は指定できない", http.StatusBadRequest)
			return
		}
		q := strings.TrimSpace(req.Question)
		if q == "" {
			http.Error(w, "質問の内容が空", http.StatusBadRequest)
			return
		}
		msg.Status = access.Question
		msg.Question = q
	default:
		http.Error(w, "判断のステータスが不正", http.StatusBadRequest)
		return
	}
	if ref.Kind == "batchrequest" {
		// 合流で内容が変わっていないか照合するため、見ていた版をそのまま返す。
		msg.BatchRevision = ref.Msg.BatchRevision
	}
	bridge := s.trackerFor(ref.SessionID)
	if bridge == nil {
		http.Error(w, "セッションの承認コンソールに繋がっていない", http.StatusBadGateway)
		return
	}
	if err := bridge.Send(msg); err != nil {
		s.logf("承認の判断を送れない (%s): %v", ref.SessionID, err)
		http.Error(w, "承認コンソールへ判断を送れない", http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// allowedDecisionKind は承認の種類が申請種別に合うかを返す。種類を取らない
// 申請では空だけを許す。
func allowedDecisionKind(kind, k string) bool {
	kinds := runDecisionKinds[kind]
	if len(kinds) == 0 {
		return k == ""
	}
	for _, allowed := range kinds {
		if k == allowed {
			return true
		}
	}
	return false
}

// decideMCPApproval は MCP からの依頼に判断を返す。許可・拒否のほかに
// 質問 (リテイク) も返せる。既に決着した依頼 (期限切れ・二重送信を含む)
// は 404。
func (s *Server) decideMCPApproval(w http.ResponseWriter, req approvalDecisionReq) {
	if req.Kind != "" {
		http.Error(w, "承認の種類は指定できない", http.StatusBadRequest)
		return
	}
	switch req.Status {
	case string(access.Approved), string(access.Denied):
		if req.Question != "" {
			http.Error(w, "許可・拒否に質問は付けられない", http.StatusBadRequest)
			return
		}
		if !s.approvals.decideMCP(req.ID, approvalDecidedByWeb, req.Status == string(access.Approved)) {
			http.Error(w, "この承認は存在しないか既に決着している", http.StatusNotFound)
			return
		}
	case string(access.Question):
		q := strings.TrimSpace(req.Question)
		if q == "" {
			http.Error(w, "質問の内容が空", http.StatusBadRequest)
			return
		}
		if !s.approvals.questionMCP(req.ID, approvalDecidedByWeb, q) {
			http.Error(w, "この承認は存在しないか既に決着している", http.StatusNotFound)
			return
		}
	default:
		http.Error(w, "MCP の承認は許可・拒否・質問だけ", http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}
