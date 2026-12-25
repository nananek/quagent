package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nananek/quagent/internal/paths"
)

// ProtocolVersion は hub と run の登録プロトコルの版数。run と hub は独立して
// 起動されるため、接続のたびに申告して確認する。既存のアプリ版数やビルド情報は
// 無いので、この境界の互換性を表す版数としてここで定義する。
const ProtocolVersion = 1

// 登録プロトコルの版の確認結果。hub は古い run を拒否せず、結果をセッション
// 情報に残して吸収する。
const (
	VersionMatch    = "match"    // 申告された版が一致
	VersionMismatch = "mismatch" // 申告された版が一致しない
	VersionUnknown  = "unknown"  // 申告が無い (古い run)
)

// versionStatus は相手が申告した版を現在の ProtocolVersion と比べる。
func versionStatus(peer int) string {
	switch {
	case peer <= 0:
		return VersionUnknown
	case peer == ProtocolVersion:
		return VersionMatch
	default:
		return VersionMismatch
	}
}

// 登録の接続でやり取りするメッセージ (新行区切り JSON)。run が登録を送り、
// hub が URL を返す。接続を保持している間だけ登録が有効 (切断 = 解除)。
// 登録後も同じ接続で URL の再発行を要求できる。hub が run の state から
// 能動的に接続する場合も、run が同じ register を送って始める。
type registerMsg struct {
	Type  string `json:"type"` // "register" / "reissue"
	ID    string `json:"id"`
	Name  string `json:"name"`
	Repo  string `json:"repo"`
	Agent string `json:"agent"`
	// Remote は remote login (Tailscale 経由の SSH) が有効か。任意項目で、
	// 古い run は送らない (hub は無効として吸収する)。
	Remote  bool   `json:"remote,omitempty"`
	Session string `json:"session"` // tmux セッション名
	Console string `json:"console"` // console.sock のパス
	// OpenCode は hub が /opencode/<ID>/ から opencode web へ中継する unix socket。
	// 古い run や opencode 以外のセッションでは空。
	OpenCode string `json:"opencode,omitempty"`
	// Files は hub が VM のファイル読み出しを中継する unix socket。
	// 古い run では空。
	Files string `json:"files,omitempty"`
	// ThemeFile は hub がブラウザの配色を書き込むファイル。run が端末の配色を
	// 判定できなかったとき、__attach が色問い合わせに答えるのに使う。
	ThemeFile string `json:"theme_file"`
	// Version は登録プロトコルの版数。任意項目で、古い run は送らない
	// (hub は不明として吸収する)。
	Version int `json:"version,omitempty"`
	// Instance は run プロセスの識別子。run が hub へ dial する経路と hub が
	// run の socket へ接続する経路の両方で同じ値を送り、二重登録を防ぐ。
	Instance string `json:"instance,omitempty"`
	// LaunchID は hub がこの run を起動したときの launch ID。古い run は送らない。
	LaunchID string `json:"launch_id,omitempty"`
}

type registerReply struct {
	Type  string `json:"type"` // "registered" / "reissued" / "error"
	URL   string `json:"url,omitempty"`
	Error string `json:"error,omitempty"`
	// Version は hub の登録プロトコルの版数。古い hub は送らない。
	Version int `json:"version,omitempty"`
}

// Request は run が hub へ登録する内容。
type Request struct {
	ID        string
	Name      string
	Repo      string
	Agent     string
	Remote    bool // remote login (Tailscale 経由の SSH) が有効か
	Session   string
	Console   string
	OpenCode  string
	Files     string
	ThemeFile string
	Version   int    // 登録プロトコルの版数 (古い run は 0 のまま送る)
	Instance  string // run プロセスの識別子 (同じ run の二重接続を識別する)
	LaunchID  string // hub が起動した launch の ID (古い run は空)
}

// Registration は run から hub への登録。Close するまで (接続を保持する間) 有効。
type Registration struct {
	conn net.Conn
	enc  *json.Encoder
	dec  *json.Decoder

	// HubVersion は hub が申告した登録プロトコルの版数。HubVersionStatus は
	// それを現在の ProtocolVersion と比べた結果 (match / mismatch / unknown)。
	HubVersion       int
	HubVersionStatus string

	mu  sync.Mutex
	url string
}

// URL は hub が発行したアクセス URL を返す。
func (r *Registration) URL() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.url
}

// Close は登録を解除する。
func (r *Registration) Close() error { return r.conn.Close() }

// reissueTimeout は URL 再発行の往復を待つ上限。
const reissueTimeout = 5 * time.Second

// Reissue は hub に新しいアクセス URL を発行させる。登録の接続を保持している間だけ
// 使える。発行済みの端末はそのまま使え、新しい端末を追加するための URL が返る。
func (r *Registration) Reissue() (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.enc.Encode(registerMsg{Type: "reissue"}); err != nil {
		return "", fmt.Errorf("hub に再発行を要求できない: %w", err)
	}
	_ = r.conn.SetReadDeadline(time.Now().Add(reissueTimeout))
	var rep registerReply
	if err := r.dec.Decode(&rep); err != nil {
		return "", fmt.Errorf("hub の応答を読めない: %w", err)
	}
	_ = r.conn.SetReadDeadline(time.Time{})
	if rep.Type != "reissued" {
		if rep.Error != "" {
			return "", errors.New(rep.Error)
		}
		return "", errors.New("hub が再発行を拒否した")
	}
	r.url = rep.URL
	return rep.URL, nil
}

// Register は hub の socket へ登録する (run 側)。hub が居なければエラー。
func Register(sock string, req Request, timeout time.Duration) (*Registration, error) {
	c, err := net.DialTimeout("unix", sock, timeout)
	if err != nil {
		return nil, err
	}
	enc := json.NewEncoder(c)
	dec := json.NewDecoder(c)
	msg := registerMsg{
		Type: "register", ID: req.ID, Name: req.Name, Repo: req.Repo,
		Agent: req.Agent, Remote: req.Remote, Session: req.Session, Console: req.Console,
		OpenCode: req.OpenCode, Files: req.Files, ThemeFile: req.ThemeFile, Version: req.Version,
		Instance: req.Instance, LaunchID: req.LaunchID,
	}
	if err := enc.Encode(msg); err != nil {
		c.Close()
		return nil, err
	}
	_ = c.SetReadDeadline(time.Now().Add(timeout))
	var rep registerReply
	if err := dec.Decode(&rep); err != nil {
		c.Close()
		return nil, fmt.Errorf("hub の応答を読めない: %w", err)
	}
	_ = c.SetReadDeadline(time.Time{})
	if rep.Type != "registered" {
		c.Close()
		if rep.Error != "" {
			return nil, errors.New(rep.Error)
		}
		return nil, errors.New("hub が登録を拒否した")
	}
	return &Registration{
		conn: c, enc: enc, dec: dec, url: rep.URL,
		HubVersion: rep.Version, HubVersionStatus: versionStatus(rep.Version),
	}, nil
}

// listenRegister は sock (0600) で run からの登録を待ち受ける。
func (s *Server) listenRegister(sock string) (net.Listener, error) {
	if dir := filepath.Dir(sock); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	_ = os.Remove(sock)
	l, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go s.handleRegister(c)
		}
	}()
	return l, nil
}

// handleRegister は 1 件の登録を処理し、接続が切れるまで保持する。接続中の再発行要求
// (URL の再発行) にも応える。
func (s *Server) handleRegister(c net.Conn) {
	defer c.Close()
	s.trackConn(c)
	defer s.untrackConn(c)
	enc := json.NewEncoder(c)
	dec := json.NewDecoder(c)
	_ = c.SetReadDeadline(time.Now().Add(registerTimeout))
	var m registerMsg
	if err := dec.Decode(&m); err != nil {
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	reject := func(reason string) {
		_ = enc.Encode(registerReply{Type: "error", Error: reason})
	}
	if m.Type != "register" {
		reject("登録の種類が不正")
		return
	}
	if strings.TrimSpace(m.ID) == "" || strings.TrimSpace(m.Session) == "" {
		reject("登録の内容が不正")
		return
	}
	// console.sock と tmux セッション名は run が使う値に限定する。無検証だと
	// 常駐 daemon が任意の unix socket や tmux セッションを対象にしてしまう。
	if !validConsolePath(m.Console) {
		reject("console.sock のパスが不正")
		return
	}
	if !validThemeFile(m.ThemeFile) {
		reject("テーマファイルのパスが不正")
		return
	}
	if m.OpenCode != "" && !validOpenCodePath(m.OpenCode) {
		reject("opencode.sock のパスが不正")
		return
	}
	if m.Files != "" && !validFilesPath(m.Files) {
		reject("files.sock のパスが不正")
		return
	}
	if !validSessionName(m.Session) {
		reject("tmux セッション名が不正")
		return
	}
	// 旧 run の agent=remote は、廃止に伴い agent=none + remote login として
	// 吸収する (hub と run の境界は寛容)。
	agent := cleanMeta(m.Agent, 40)
	remote := m.Remote
	if agent == "remote" {
		agent = "none"
		remote = true
	}
	sess, err := newSession(cleanMeta(m.ID, 64), cleanMeta(m.Name, 120), cleanMeta(m.Repo, 300),
		agent, m.Session, m.Console)
	if err != nil {
		reject(err.Error())
		return
	}
	sess.Remote = remote
	sess.OpenCode = m.OpenCode
	sess.Files = m.Files
	sess.ThemeFile = m.ThemeFile
	sess.Instance = cleanMeta(m.Instance, 64)
	sess.RunVersion = m.Version
	sess.VersionStatus = versionStatus(m.Version)
	switch sess.VersionStatus {
	case VersionMismatch:
		s.logf("登録プロトコルの版が一致しない: run=%d hub=%d (%s)。古い/新しい相手を吸収して続行する",
			m.Version, ProtocolVersion, sess.ID)
	case VersionUnknown:
		s.logf("登録プロトコルの版が申告されない (不明として吸収): %s", sess.ID)
	}
	actual, err := s.reg.addOrJoin(sess)
	if err != nil {
		reject(err.Error())
		return
	}
	// 登録中のセッションには常設の承認コンソール中継を張り、ブラウザが開いて
	// いなくても承認待ちを hub の一覧に集める。同じ run の別経路の接続では
	// 既存の中継を再利用する。
	s.startTracker(actual)
	// hub 側で起動ログを記録していたセッションが登録されたら、起動成功として
	// running へ遷移させる (起動ログ画面はこれを監視してセッション画面へ移る)。
	// hub が起動した run なら launch ID のログをセッション ID のキーへ移す。
	if m.LaunchID != "" && validStartupID(m.LaunchID) {
		s.noteLaunchRegistration(m.LaunchID, actual.ID)
	}
	s.FinishStartupLog(actual.ID)
	defer func() {
		if actual.releaseConn() {
			s.reg.removeIf(actual.ID, actual)
			s.stopTracker(actual)
			s.logf("セッションの登録が切れた: %s", actual.Name)
		}
	}()
	if actual != sess {
		s.logf("同じ run の別経路の接続を同じセッションに紐づけた: %s (%s)", actual.Name, actual.Instance)
	}
	url := actual.URL(s.baseURL)
	if err := enc.Encode(registerReply{Type: "registered", URL: url, Version: ProtocolVersion}); err != nil {
		return
	}
	s.logf("セッションを登録: %s (%s)", actual.Name, actual.Agent)

	// 接続が切れるまで保持する (切断 = 解除)。run からのデータは再発行要求だけ。
	for {
		var req registerMsg
		if err := dec.Decode(&req); err != nil {
			break
		}
		if req.Type != "reissue" {
			continue
		}
		newURL, err := s.reissue(actual)
		if err != nil {
			_ = enc.Encode(registerReply{Type: "error", Error: err.Error()})
			continue
		}
		_ = enc.Encode(registerReply{Type: "reissued", URL: newURL})
	}
}

// reissue はセッションの URL を再発行する (登録中の run からの要求で呼ぶ)。
func (s *Server) reissue(sess *Session) (string, error) {
	url, err := sess.Reissue(s.baseURL)
	if err != nil {
		return "", err
	}
	s.logf("セッションのアクセス URL を再発行: %s", sess.Name)
	return url, nil
}

// validConsolePath は console.sock のパスが run の作業ディレクトリ配下の
// console.sock であることを確かめる。
func validConsolePath(p string) bool { return validRunsFile(p, "console.sock") }

// validRunSocketPath は run の待ち受け socket が run の作業ディレクトリ配下の
// run.sock であることを確かめる。
func validRunSocketPath(p string) bool { return validRunsFile(p, paths.RunSocketName) }

// validThemeFile はテーマファイルのパスが run の作業ディレクトリ配下の theme で
// あることを確かめる。hub はここへブラウザの配色を書き込むので、run が使う値に
// 限定する (常駐 daemon に任意のファイルを書かせない)。空は未指定として許す
// (run 側が配色を判定できていれば不要)。
func validThemeFile(p string) bool {
	if p == "" {
		return true
	}
	return validRunsFile(p, "theme")
}

// validOpenCodePath は opencode web 中継の unix socket が run の作業
// ディレクトリ配下の opencode.sock であることを確かめる。
func validOpenCodePath(p string) bool { return validRunsFile(p, "opencode.sock") }

// validFilesPath はファイル読み出し中継の unix socket が run の作業
// ディレクトリ配下の files.sock であることを確かめる。
func validFilesPath(p string) bool { return validRunsFile(p, paths.FilesSocketName) }

// validRunsFile はパスが run の作業ディレクトリ (RunsDir 直下) の base という
// 名前のファイルであることを確かめる。
func validRunsFile(p, base string) bool {
	if p == "" {
		return false
	}
	clean := filepath.Clean(p)
	if filepath.Base(clean) != base {
		return false
	}
	root := filepath.Clean(paths.RunsDir())
	rel, err := filepath.Rel(root, clean)
	if err != nil || filepath.IsAbs(rel) || filepath.Base(rel) != base {
		return false
	}
	dir := filepath.Dir(rel)
	if dir == "." || dir == ".." || strings.ContainsRune(dir, filepath.Separator) {
		return false
	}
	return true
}

var sessionNameRe = regexp.MustCompile(`^quagent-[0-9A-Za-z._-]{1,120}$`)

// validSessionName は tmux セッション名が run の命名 (quagent-<作業ディレクトリ名>)
// に合うことを確かめる。
func validSessionName(s string) bool { return sessionNameRe.MatchString(s) }

// cleanMeta は run から渡されるメタデータを表示用に整える (制御文字を落とし長さを切る)。
func cleanMeta(s string, maxRunes int) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	if utf8.RuneCountInString(s) > maxRunes {
		r := []rune(s)
		s = string(r[:maxRunes]) + "…"
	}
	return strings.TrimSpace(s)
}
