package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/remote"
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
	info := map[string]string{
		"id":             sess.ID,
		"run_id":         sess.ID,
		"name":           sess.Name,
		"repo":           sess.Repo,
		"agent":          sess.Agent,
		"remote_login":   strconv.FormatBool(sess.Remote),
		"state":          sess.State(),
		"started_at":     started,
		"hub_version":    strconv.Itoa(ProtocolVersion),
		"run_version":    runVersion,
		"version_status": status,
	}
	// remote agent の接続情報は run が既に書いている remote.json を読む。
	// 古い run やファイルが無い場合は空のまま (画面は項目を隠す)。
	if ri, ok := remoteInfoForSession(sess); ok {
		if v := cleanMeta(ri.Hostname, 200); v != "" {
			info["remote_hostname"] = v
		}
		if v := cleanMeta(ri.DNSName, 200); v != "" {
			info["remote_dns"] = v
		}
		if v := cleanMeta(strings.Join(ri.IPs, ", "), 300); v != "" {
			info["remote_ips"] = v
		}
		if v := cleanMeta(ri.SSHCommand, 300); v != "" {
			info["remote_ssh"] = v
		}
	}
	return info
}

// remoteInfoForSession は remote agent セッションの作業ディレクトリにある
// remote.json を読む。console.sock のパスは登録時に検証済みなので、その隣の
// ファイルだけを対象にする。
func remoteInfoForSession(sess *Session) (remote.Info, bool) {
	if !sess.Remote || !validConsolePath(sess.Console) {
		return remote.Info{}, false
	}
	info, err := remote.ReadInfo(remote.InfoPath(filepath.Dir(sess.Console)))
	if err != nil {
		return remote.Info{}, false
	}
	return info, true
}

// remoteHistoryFileName は run が作業ディレクトリへ書き出す SSH コマンド履歴の
// スナップショット。remote.json と同じ場所に置く。
const remoteHistoryFileName = "remote-history.log"

// remoteHistoryLimit は履歴 API が返す最大件数 (末尾から)。
const remoteHistoryLimit = 200

type remoteHistoryEntry struct {
	At      string `json:"at"`
	Command string `json:"command"`
}

// remoteHistoryEntries は remote agent セッションの SSH コマンド履歴を読む。
// run の上ペイン TUI が定期的に書き出すスナップショット (epoch<TAB>command 行)
// を解釈する。ファイルが無い古い run では空の一覧を返す。
func remoteHistoryEntries(sess *Session) []remoteHistoryEntry {
	entries := []remoteHistoryEntry{}
	if !sess.Remote || !validConsolePath(sess.Console) {
		return entries
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(sess.Console), remoteHistoryFileName))
	if err != nil {
		return entries
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		cmd := line
		at := ""
		if tsStr, rest, ok := strings.Cut(line, "\t"); ok {
			if sec, err := strconv.ParseInt(tsStr, 10, 64); err == nil {
				at = time.Unix(sec, 0).UTC().Format(time.RFC3339)
				cmd = rest
			}
		}
		if cmd == "" {
			continue
		}
		entries = append(entries, remoteHistoryEntry{At: at, Command: cmd})
	}
	if len(entries) > remoteHistoryLimit {
		entries = entries[len(entries)-remoteHistoryLimit:]
	}
	return entries
}

// sessionLogTailLines はログ表示で返す末尾の行数、sessionLogTailBytes は
// 読み取り量の上限 (末尾から読む)。
const sessionLogTailLines = 200
const sessionLogTailBytes = 256 << 10

// sessionLogs はセッション画面のログ表示へ返す、run の作業ディレクトリにある
// ホスト側ログの末尾。
type sessionLogs struct {
	HostLog []string `json:"host_log"`
	RunLog  []string `json:"run_log"`
}

// sessionLogFiles は全セッションが持つ host.log (エージェントがホストへ求めた
// 操作の監査ログ) と、ヘッドレスな run だけが持つ run.log (run の標準出力) の
// 末尾を返す。ファイルが無いものは空の一覧になる。
func sessionLogFiles(sess *Session) sessionLogs {
	out := sessionLogs{HostLog: []string{}, RunLog: []string{}}
	if !validConsolePath(sess.Console) {
		return out
	}
	dir := filepath.Dir(sess.Console)
	out.HostLog = tailLogFile(filepath.Join(dir, "host.log"))
	out.RunLog = tailLogFile(filepath.Join(dir, "run.log"))
	return out
}

// tailLogFile はログファイルの末尾 (最大 sessionLogTailBytes バイト) を読み、
// 末尾 sessionLogTailLines 行を返す。行は画面へ出せる形に無害化する。
func tailLogFile(path string) []string {
	lines := []string{}
	f, err := os.Open(path)
	if err != nil {
		return lines
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return lines
	}
	var start int64
	if info.Size() > sessionLogTailBytes {
		start = info.Size() - sessionLogTailBytes
	}
	buf := make([]byte, info.Size()-start)
	if _, err := f.ReadAt(buf, start); err != nil && !errors.Is(err, io.EOF) {
		return lines
	}
	text := string(buf)
	if start > 0 {
		// 途中から読んだ先頭の行は欠けているので捨てる。
		i := strings.IndexByte(text, '\n')
		if i < 0 {
			return lines
		}
		text = text[i+1:]
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		lines = append(lines, console.Sanitize(line))
	}
	if len(lines) > sessionLogTailLines {
		lines = lines[len(lines)-sessionLogTailLines:]
	}
	return lines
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
		if suffix != "terminate" && suffix != "history" && suffix != "logs" {
			return "", "", false
		}
		id, err := url.PathUnescape(raw)
		if err != nil || id == "" || strings.ContainsRune(id, '/') {
			return "", "", false
		}
		return id, suffix, true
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
	case "history":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "GET で呼んでください", http.StatusMethodNotAllowed)
			return
		}
		sess, ok := s.authSessionByID(w, r, id)
		if !ok {
			return
		}
		writeJSON(w, map[string]any{"entries": remoteHistoryEntries(sess)})
	case "logs":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "GET で呼んでください", http.StatusMethodNotAllowed)
			return
		}
		sess, ok := s.authSessionByID(w, r, id)
		if !ok {
			return
		}
		writeJSON(w, sessionLogFiles(sess))
	case "terminate":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "POST で呼んでください", http.StatusMethodNotAllowed)
			return
		}
		if !s.checkOrigin(w, r) {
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

// checkOrigin は状態を変更するリクエストの Origin を、許可した基点
// (設定した基点 URL と実際の待ち受け) と照合する。Cookie はポートに
// 紐づかないため、同一ホストの別ポートで配信されたページからでも
// Cookie 付きのリクエストが届く。ポートまで含めて比べるのは
// WebSocket の Origin 検査 (acceptWS) と同じ理由である。Origin が
// 無いリクエスト (ブラウザ以外) は判定せず通す。
func (s *Server) checkOrigin(w http.ResponseWriter, r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	if got, ok := originKey(origin); ok {
		for _, allowed := range s.allowedOrigins() {
			if want, ok := originKey(allowed); ok && got == want {
				return true
			}
		}
	}
	http.Error(w, "Origin が許可されていない", http.StatusForbidden)
	return false
}

// originKey は "scheme://host[:port]" を scheme://host:port に正規化する。
// 既定ポートを補い、ホストは小文字にする。パスや userinfo は受け付けない。
func originKey(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Path != "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", false
	}
	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(host, port), true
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
