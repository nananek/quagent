package notifyhub

import (
	"net"
	"sync"
	"time"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
)

// run (の Bridge) と hub の間で Unix domain socket 上を流れる 1 行 JSON。
// 認証は最初の register で行い、その接続が切れるまで同じセッションに紐づく。
type clientMessage struct {
	Type      string `json:"type"` // "register" / "update" / "ack"
	SessionID string `json:"session_id,omitempty"`
	Secret    string `json:"secret,omitempty"`
	// Repo は run が開いているリポジトリ (origin の URL など) を登録時に添える
	// 任意項目。旧い hub は未知の項目を無視し、旧い bridge が送らなくても動く。
	Repo string `json:"repo,omitempty"`

	// run 側の承認キー (kind:id)。hub が発行する request_id とは別物。
	Key       string       `json:"key,omitempty"`
	Msg       *console.Msg `json:"msg,omitempty"`
	Settled   bool         `json:"settled,omitempty"`
	SettleMsg *console.Msg `json:"settle_msg,omitempty"`
	UpdateSeq uint64       `json:"update_seq,omitempty"`
	AckSeq    uint64       `json:"ack_seq,omitempty"`
}

type serverMessage struct {
	Type      string       `json:"type"` // "registered" / "request_ack" / "decision" / "error"
	Error     string       `json:"error,omitempty"`
	SessionID string       `json:"session_id,omitempty"`
	Key       string       `json:"key,omitempty"`
	RequestID string       `json:"request_id,omitempty"`
	State     string       `json:"state,omitempty"`
	UpdateSeq uint64       `json:"update_seq,omitempty"`
	Seq       uint64       `json:"seq,omitempty"`
	Decision  *console.Msg `json:"decision,omitempty"`
}

type storedResult struct {
	Seq       uint64      `json:"seq"`
	RequestID string      `json:"request_id"`
	Key       string      `json:"key"`
	Decision  console.Msg `json:"decision"`
}

type sessionState struct {
	ID         string         `json:"id"`
	SecretHash string         `json:"secret_hash"`
	Repo       string         `json:"repo,omitempty"`
	NextSeq    uint64         `json:"next_seq,omitempty"`
	Results    []storedResult `json:"results,omitempty"`

	conn    net.Conn // JSON には含めない。
	writeMu sync.Mutex
}

type persistedState struct {
	Version   int                       `json:"version"`
	Sessions  map[string]*sessionState  `json:"sessions"`
	Requests  map[string]*requestRecord `json:"requests"`
	ByKey     map[string]string         `json:"by_key,omitempty"`
	ByMessage map[string]string         `json:"by_message,omitempty"`
}

const (
	statePending  = "pending"
	stateResolved = "resolved"
)

type requestRecord struct {
	ID         string      `json:"id"`
	SessionID  string      `json:"session_id"`
	Key        string      `json:"key"`
	Kind       string      `json:"kind"`
	State      string      `json:"state"`
	Msg        console.Msg `json:"msg"`
	SettleMsg  console.Msg `json:"settle_msg,omitempty"`
	Decision   console.Msg `json:"decision,omitempty"`
	ResolvedBy string      `json:"resolved_by,omitempty"` // hub / run / restart / timeout / stale
	ChannelID  string      `json:"channel_id"`
	MessageID  string      `json:"message_id,omitempty"`
	// ExtraMessageIDs は本文を分割して投稿した続きのメッセージ ID。
	// 分割しない設定では空。古い状態ファイルでも省略可能。
	ExtraMessageIDs []string  `json:"extra_message_ids,omitempty"`
	Deadline        time.Time `json:"deadline"`
	Revision        int       `json:"revision,omitempty"`
	CreatedAt       time.Time `json:"created_at"`

	// 実行時のワーカー状態 (永続化しない)。
	dirty    bool
	attempts int
	retryAt  time.Time
	gen      uint64
}

func applyMsgForKind(kind string, id int, status access.Status, approveKind access.Kind, question string, revision int) (console.Msg, bool) {
	switch kind {
	case "request":
		return console.Msg{Type: "decide", ID: id, Status: status, Kind: approveKind, Question: question}, true
	case "relaxrequest":
		return console.Msg{Type: "relaxdecide", ID: id, Status: status, Kind: approveKind, Question: question}, true
	case "prrequest":
		return console.Msg{Type: "prdecide", ID: id, Status: status, Kind: approveKind, Question: question}, true
	case "dockerrequest":
		return console.Msg{Type: "dockerdecide", ID: id, Status: status, Kind: approveKind, Question: question}, true
	case "clip":
		return console.Msg{Type: "clipdecide", ID: id, Status: status, Kind: approveKind, Question: question}, true
	case "mcplaunch", "mcpterminate":
		return console.Msg{Type: "mcpdecide", ID: id, Status: status, Kind: approveKind, Question: question}, true
	case "batchrequest":
		return console.Msg{Type: "batchdecide", ID: id, Status: status, Kind: approveKind, Question: question, BatchRevision: revision}, true
	}
	return console.Msg{}, false
}

// decisionForButton は押されたボタンの action から (Status, Kind) を決める。
// "a" は今回のみの承認、"s" はこのセッションの承認、"w" は以後確認しない
// 承認、"d" は拒否。batch の BatchMetadata も専用の分岐を設けず、押された
// 明示ボタンの kind をそのまま使う (メタデータ参照のカードはセッション承認
// だけを出す)。
func decisionForButton(kind string, id int, action string, revision int) (console.Msg, bool) {
	switch action {
	case "d":
		return applyMsgForKind(kind, id, access.Denied, "", "", revision)
	case "a":
		switch kind {
		case "request", "relaxrequest", "batchrequest":
			return applyMsgForKind(kind, id, access.Approved, access.Once, "", revision)
		case "prrequest", "dockerrequest", "clip", "mcplaunch", "mcpterminate":
			// Kind を持たない種別。承認は 1 回だけの意味で Kind は空のまま。
			return applyMsgForKind(kind, id, access.Approved, "", "", revision)
		}
	case "s":
		switch kind {
		case "request", "relaxrequest", "batchrequest":
			return applyMsgForKind(kind, id, access.Approved, access.Session, "", revision)
		}
	case "w":
		if kind == "request" {
			return applyMsgForKind(kind, id, access.Approved, access.Always, "", revision)
		}
	}
	return console.Msg{}, false
}

func decisionForQuestion(kind string, id int, answer string) (console.Msg, bool) {
	if !supportsQuestion(kind) {
		return console.Msg{}, false
	}
	return applyMsgForKind(kind, id, access.Question, "", answer, 0)
}

func settledKind(t string) string {
	switch t {
	case "request":
		return "settled"
	case "clip":
		return "clipsettled"
	case "prrequest":
		return "prsettled"
	case "relaxrequest":
		return "relaxsettled"
	case "dockerrequest":
		return "dockersettled"
	case "batchrequest":
		return "batchsettled"
	case "mcplaunch":
		return "mcplaunchsettled"
	case "mcpterminate":
		return "mcpterminatesettled"
	case "notice":
		return "noticesettled"
	}
	return ""
}
