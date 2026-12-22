package hub

import (
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nananek/quagent/internal/console"
)

// 起動ログの状態。hub はまだセッションを起動する仕組みを持たないが、将来
// hub 側の spawn が起動プロセスの出力を hub のメモリに記録し、登録が届いた
// 時点で running へ遷移させる。ログの無い古い run は unavailable として扱う。
const (
	StartupStateStarting    = "starting"
	StartupStateRunning     = "running"
	StartupStateFailed      = "failed"
	StartupStateUnavailable = "unavailable"

	maxStartupLogs     = 32
	maxStartupLogBytes = 64 << 10
)

// startupEntry は 1 セッション分の起動ログ。内容は hub のメモリにだけ置く。
type startupEntry struct {
	id        string
	name      string
	state     string
	errMsg    string
	log       []byte
	truncated bool
	updated   time.Time
}

// startupInfo は起動ログ API が返す JSON。
type startupInfo struct {
	ID            string `json:"id"`
	Name          string `json:"name,omitempty"`
	State         string `json:"state"`
	Error         string `json:"error,omitempty"`
	Log           string `json:"log"`
	UpdatedAt     string `json:"updated_at,omitempty"`
	SessionExists bool   `json:"session_exists"`
	SessionURL    string `json:"session_url,omitempty"`
}

// validStartupID は起動ログの ID としてパスに載せられるかを確かめる。
func validStartupID(id string) bool {
	if id == "" || len(id) > 128 || !utf8.ValidString(id) {
		return false
	}
	for _, r := range id {
		if r == '/' || r == '\\' || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// ensureStartupRoomLocked は上限を超えるとき最も古いログを捨てる。
func (s *Server) ensureStartupRoomLocked(id string) {
	if s.startups == nil {
		s.startups = map[string]*startupEntry{}
	}
	if _, exists := s.startups[id]; exists || len(s.startups) < maxStartupLogs {
		return
	}
	var oldestID string
	var oldest time.Time
	for k, e := range s.startups {
		if oldestID == "" || e.updated.Before(oldest) {
			oldestID, oldest = k, e.updated
		}
	}
	if oldestID != "" {
		delete(s.startups, oldestID)
	}
}

// BeginStartupLog は起動ログを開始する。hub 側の起動処理 (将来の spawn) が
// プロセスの出力を記録し始めるときに呼ぶ。
func (s *Server) BeginStartupLog(id, name string) {
	if !validStartupID(id) {
		return
	}
	name = cleanMeta(name, 120)
	if name == "" {
		name = id
	}
	s.startupMu.Lock()
	defer s.startupMu.Unlock()
	s.ensureStartupRoomLocked(id)
	s.startups[id] = &startupEntry{
		id: id, name: name, state: StartupStateStarting, updated: time.Now(),
	}
}

// AppendStartupLog は起動プロセスの出力を追記する。上限を超えた分は捨てる。
// 起動中のログにだけ追記する (失敗後や完了後は読める状態を保つ)。
func (s *Server) AppendStartupLog(id string, p []byte) {
	if len(p) == 0 {
		return
	}
	s.startupMu.Lock()
	defer s.startupMu.Unlock()
	e := s.startups[id]
	if e == nil || e.state != StartupStateStarting {
		return
	}
	room := maxStartupLogBytes - len(e.log)
	if room <= 0 {
		e.truncated = true
		return
	}
	n := min(len(p), room)
	e.log = append(e.log, p[:n]...)
	if n < len(p) {
		e.truncated = true
	}
	e.updated = time.Now()
}

// FinishStartupLog は起動が成功したことを記録する。登録済みのセッションがない
// 古い run には影響しない (ログが無ければ何もしない)。
func (s *Server) FinishStartupLog(id string) {
	s.startupMu.Lock()
	defer s.startupMu.Unlock()
	e := s.startups[id]
	if e == nil {
		return
	}
	e.state = StartupStateRunning
	e.errMsg = ""
	e.updated = time.Now()
}

// FailStartupLog は起動が失敗したことを記録する。ログは消さずに残す。
func (s *Server) FailStartupLog(id, reason string) {
	if !validStartupID(id) {
		return
	}
	s.startupMu.Lock()
	defer s.startupMu.Unlock()
	s.ensureStartupRoomLocked(id)
	e := s.startups[id]
	if e == nil {
		e = &startupEntry{id: id, name: id}
		s.startups[id] = e
	}
	e.state = StartupStateFailed
	e.errMsg = cleanMeta(reason, 500)
	if e.errMsg == "" {
		e.errMsg = "起動に失敗した"
	}
	e.updated = time.Now()
}

// startupInfo は API 用のスナップショットを返す。ログが無い ID でもエラーに
// せず unavailable を返し、古い run のセッションはそのまま操作できる。
func (s *Server) startupInfo(id string) startupInfo {
	// hub が起動した run は launch ID からセッション ID へ移したログを別名で引く。
	aliasID := id
	hasAlias := false
	if target, ok := s.launchAlias(id); ok {
		aliasID = target
		hasAlias = true
	}
	s.startupMu.Lock()
	var e startupEntry
	found := false
	if cur := s.startups[id]; cur != nil {
		e = *cur
		e.log = append([]byte(nil), cur.log...)
		found = true
	} else if hasAlias {
		if cur := s.startups[aliasID]; cur != nil {
			e = *cur
			e.log = append([]byte(nil), cur.log...)
			found = true
		}
	}
	s.startupMu.Unlock()

	info := startupInfo{ID: id, State: StartupStateUnavailable}
	if found {
		info.Name = e.name
		info.State = e.state
		info.Error = console.Sanitize(e.errMsg)
		info.Log = console.Sanitize(string(e.log))
		if e.truncated {
			if info.Log != "" && !strings.HasSuffix(info.Log, "\n") {
				info.Log += "\n"
			}
			info.Log += "… (起動ログが長すぎるため、以降は省略されました)\n"
		}
		if !e.updated.IsZero() {
			info.UpdatedAt = e.updated.UTC().Format(time.RFC3339Nano)
		}
	}
	sessionID := id
	sess, ok := s.reg.get(id)
	if !ok && hasAlias {
		sessionID = aliasID
		sess, ok = s.reg.get(aliasID)
	}
	if ok {
		info.SessionExists = true
		info.SessionURL = "/sessions/" + url.PathEscape(sessionID)
		if info.Name == "" {
			info.Name = sess.Name
		}
	}
	return info
}

// startupDisplayName は起動ログ画面の見出しに使う名前を返す。
func (s *Server) startupDisplayName(id string) string {
	target := id
	if t, ok := s.launchAlias(id); ok {
		target = t
	}
	if sess, ok := s.reg.get(id); ok {
		return sess.Name
	}
	if target != id {
		if sess, ok := s.reg.get(target); ok {
			return sess.Name
		}
	}
	s.startupMu.Lock()
	defer s.startupMu.Unlock()
	if e := s.startups[id]; e != nil {
		if e.name != "" {
			return e.name
		}
		return id
	}
	if target != id {
		if e := s.startups[target]; e != nil {
			if e.name != "" {
				return e.name
			}
			return id
		}
	}
	return id
}

// startupAPIPathID は /api/startup/<ID> から ID を取り出す。
func startupAPIPathID(path string) (string, bool) {
	rest, ok := strings.CutPrefix(path, "/api/startup/")
	if !ok || rest == "" || strings.ContainsRune(rest, '/') {
		return "", false
	}
	id, err := url.PathUnescape(rest)
	if err != nil || !validStartupID(id) {
		return "", false
	}
	return id, true
}

// handleStartupAPI は起動ログを返す (GET /api/startup/<ID>)。運用者だけが読める。
func (s *Server) handleStartupAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "GET で呼んでください", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireOperator(w, r) {
		return
	}
	id, ok := startupAPIPathID(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, s.startupInfo(id))
}

// handleStartupShortPage は /startup/<ID> を起動ログ画面へ渡す。通常の画面は
// /sessions/<ID>/startup で、MCP の launch_run が返す URL をそのまま開けるよう
// 短い別名を用意する。
func (s *Server) handleStartupShortPage(w http.ResponseWriter, r *http.Request) {
	id, err := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/startup/"))
	if err != nil || !validStartupID(id) || strings.ContainsRune(id, '/') {
		http.NotFound(w, r)
		return
	}
	s.renderStartupPage(w, r, id)
}

// renderStartupPage は起動ログの画面を返す。ログの有無や状態は JS が
// /api/startup/<ID> から読む (古い run でログが無くても「ログなし」を出す)。
func (s *Server) renderStartupPage(w http.ResponseWriter, r *http.Request, id string) {
	if !validStartupID(id) {
		http.NotFound(w, r)
		return
	}
	if !s.requireOperator(w, r) {
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := startupTemplate.Execute(w, map[string]string{
		"ID": id, "Name": s.startupDisplayName(id), "Host": s.displayHost(),
	}); err != nil {
		s.logf("起動ログ画面を描画できない: %v", err)
	}
}
