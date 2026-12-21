package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nananek/quagent/internal/console"
)

// sessionDetailInfo はセッション詳細画面と API が返す情報。既存の /api/session と
// 同じ形 (文字列の map) にして、画面と古い呼び出し側の両方で扱いやすくする。
func sessionDetailInfo(sess *Session) map[string]string {
	runVersion := ""
	if sess.RunVersion > 0 {
		runVersion = strconv.Itoa(sess.RunVersion)
	}
	status := sess.VersionStatus
	if status == "" {
		status = VersionUnknown
	}
	started := ""
	if !sess.Registered.IsZero() {
		started = sess.Registered.UTC().Format(time.RFC3339)
	}
	return map[string]string{
		"id":             sess.ID,
		"run_id":         sess.ID,
		"name":           sess.Name,
		"repo":           sess.Repo,
		"agent":          sess.Agent,
		"state":          sess.State(),
		"started_at":     started,
		"hub_version":    strconv.Itoa(ProtocolVersion),
		"run_version":    runVersion,
		"version_status": status,
	}
}

// sessionAPIPath は /api/sessions/<ID>[/terminate] (と /api/session/ の別名) から
// ID と操作名を取り出す。不正なパスなら ok=false。
func sessionAPIPath(path string) (id, action string, ok bool) {
	rest := ""
	for _, prefix := range []string{"/api/sessions/", "/api/session/"} {
		if strings.HasPrefix(path, prefix) {
			rest = strings.TrimPrefix(path, prefix)
			break
		}
	}
	if rest == "" {
		return "", "", false
	}
	if raw, suffix, found := strings.Cut(rest, "/"); found {
		if suffix != "terminate" {
			return "", "", false
		}
		id, err := url.PathUnescape(raw)
		if err != nil || id == "" || strings.ContainsRune(id, '/') {
			return "", "", false
		}
		return id, "terminate", true
	}
	id, err := url.PathUnescape(rest)
	if err != nil || id == "" || strings.ContainsRune(id, '/') {
		return "", "", false
	}
	return id, "detail", true
}

// authSessionByID はパスで指定されたセッションへのアクセスを認証する。運用者は
// どのセッションでも、ワンタイム URL を交換した端末はそのセッションだけを扱える。
func (s *Server) authSessionByID(w http.ResponseWriter, r *http.Request, id string) (*Session, bool) {
	kind, cookieSess := s.authenticate(r)
	switch kind {
	case authOperator:
		sess, ok := s.reg.get(id)
		if !ok {
			http.Error(w, "セッションが終了している", http.StatusNotFound)
			return nil, false
		}
		return sess, true
	case authSession:
		if cookieSess.ID != id {
			s.unauthorized(w)
			return nil, false
		}
		return cookieSess, true
	default:
		s.unauthorized(w)
		return nil, false
	}
}

// handleSessionAPI はセッション詳細 API と終了 API を処理する。
//
//	GET  /api/sessions/<ID>           詳細
//	POST /api/sessions/<ID>/terminate エージェントと VM の終了要求
func (s *Server) handleSessionAPI(w http.ResponseWriter, r *http.Request) {
	id, action, ok := sessionAPIPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	switch action {
	case "detail":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "GET で呼んでください", http.StatusMethodNotAllowed)
			return
		}
		sess, ok := s.authSessionByID(w, r, id)
		if !ok {
			return
		}
		writeJSON(w, sessionDetailInfo(sess))
	case "terminate":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "POST で呼んでください", http.StatusMethodNotAllowed)
			return
		}
		sess, ok := s.authSessionByID(w, r, id)
		if !ok {
			return
		}
		// 既に終了要求済みなら quit を送り直さず状態だけ返す。記録と確認を
		// 1 つの操作にして、同時に来た 2 本目の要求も quit を送らない。
		if sess.MarkTerminating() {
			if err := terminateSession(sess); err != nil {
				sess.ClearTerminating()
				s.logf("セッションを終了できない (%s): %v", sess.Name, err)
				http.Error(w, "エージェントを終了できない", http.StatusBadGateway)
				return
			}
			s.logf("セッションの終了を要求: %s", sess.Name)
		}
		writeJSON(w, sessionDetailInfo(sess))
	}
}

// terminateSession は run の承認コンソールへ quit を送る。run はコンソール TUI の
// 終了操作と同じ経路で tmux セッションを閉じ、run 本体が終了して VM を破棄する。
// hub が再発見した接続 (run.sock 経由) でも、登録時に受け取った console.sock を
// 使うので同じように効く。
func terminateSession(sess *Session) error {
	if sess.Console == "" {
		return errors.New("console.sock のパスが無い")
	}
	c, err := net.DialTimeout("unix", sess.Console, 2*time.Second)
	if err != nil {
		return fmt.Errorf("console.sock に接続できない: %w", err)
	}
	defer c.Close()
	_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if err := json.NewEncoder(c).Encode(console.Msg{Type: "quit"}); err != nil {
		return fmt.Errorf("終了を要求できない: %w", err)
	}
	return nil
}
