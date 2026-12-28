package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/ws"
)

// cookieName は交換後のアクセスに使う Cookie の名前。
const cookieName = "quagent_hub"

// 端末の出力を溜める上限。溢れたら遅いクライアントとみなして切断する
// (再接続時に現在の画面を送り直すので、表示はすぐ復帰する)。
const terminalQueue = 256

// 端末の排他利用。1 つのブラウザセッション (Cookie) が端末を保持している間、
// 別のブラウザセッションからの接続は「使用中」で閉じる。同じブラウザの複数タブは
// 同じ保持者として扱う。
const (
	terminalBusyCode   = 4001
	terminalBusyReason = "このセッションの端末は別のブラウザで使用中です"
)

type terminalLease struct {
	holder string
	refs   int
}

// requestHolder は端末の保持者を Cookie のトークンで表す。
func requestHolder(r *http.Request) string {
	ck, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	return ck.Value
}

func (s *Server) acquireTerminal(id, holder string) bool {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	lease := s.terminalLeases[id]
	if lease == nil {
		s.terminalLeases[id] = &terminalLease{holder: holder, refs: 1}
		return true
	}
	if lease.holder != holder {
		return false
	}
	lease.refs++
	return true
}

func (s *Server) releaseTerminal(id, holder string) {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	lease := s.terminalLeases[id]
	if lease == nil || lease.holder != holder {
		return
	}
	lease.refs--
	if lease.refs <= 0 {
		delete(s.terminalLeases, id)
	}
}

// terminalHolder は現在端末を保持しているブラウザセッションを返す (テスト用)。
func (s *Server) terminalHolder(id string) string {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	if lease := s.terminalLeases[id]; lease != nil {
		return lease.holder
	}
	return ""
}

// termInput はブラウザから端末へ送るメッセージ。
type termInput struct {
	Type string `json:"type"`           // "input" / "resize" / "theme"
	Data string `json:"data,omitempty"` // base64 の入力バイト
	Cols int    `json:"cols,omitempty"`
	Rows int    `json:"rows,omitempty"`
	// Scheme はブラウザの配色 (light / dark)。run が端末の配色を判定できな
	// かったときにエージェントへ伝えるため、テーマファイルへ書く。
	Scheme string `json:"scheme,omitempty"`
}

// handleTerminal はエージェントの端末を WebSocket で中継する。
func (s *Server) handleTerminal(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.authSession(w, r)
	if !ok {
		return
	}
	if !s.acquireViewer(sess.ID) {
		http.Error(w, "同時接続数の上限に達している", http.StatusServiceUnavailable)
		return
	}
	defer s.releaseViewer(sess.ID)

	c, err := s.acceptWS(w, r)
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(wsReadLimit)

	holder := requestHolder(r)
	if !s.acquireTerminal(sess.ID, holder) {
		_ = c.Close(terminalBusyCode, terminalBusyReason)
		return
	}
	defer s.releaseTerminal(sess.ID, holder)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// sink は controlClient の read ゴルーチンから順に呼ばれる。番号を振って
	// おき、初回スナップショットに反映済みの古い出力を後から送り直さない
	// (古い画面を重ねると TUI が乱れる)。
	type terminalChunk struct {
		seq  uint64
		data []byte
	}
	out := make(chan terminalChunk, terminalQueue)
	var outputSeq uint64
	var overflowOnce sync.Once
	overflow := make(chan struct{})
	sink := func(b []byte) {
		outputSeq++
		select {
		case out <- terminalChunk{seq: outputSeq, data: b}:
		default:
			overflowOnce.Do(func() { close(overflow) })
		}
	}
	cc, err := startControl(sess.Tmux, sink)
	if err != nil {
		s.logf("端末へ接続できない (%s): %v", sess.Tmux, err)
		_ = c.Close(ws.StatusInternalError, "端末へ接続できない")
		return
	}
	defer cc.Close()

	// 入力・リサイズを受ける。
	go func() {
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				cancel()
				return
			}
			var m termInput
			if json.Unmarshal(data, &m) != nil {
				continue
			}
			switch m.Type {
			case "input":
				b, err := base64.StdEncoding.DecodeString(m.Data)
				if err != nil {
					continue
				}
				// キーストロークは send-keys、貼り付けはバッファ経由で送る。
				if isPaste(b) {
					_ = cc.Paste(b)
				} else {
					_ = cc.Send(b)
				}
			case "resize":
				_ = cc.Resize(m.Cols, m.Rows)
			case "theme":
				if err := sess.SetTheme(m.Scheme); err != nil {
					s.logf("端末の配色を記録できない (%s): %v", sess.Name, err)
				}
			}
		}
	}()

	// 繋いだ直後は現在の画面と端末モード (マウス・ブラケットペースト・代替画面) を
	// 送る。control mode は新しい出力しか流さないため、起動時のモード通知は
	// すでに過ぎている。スナップショットに反映済みの出力 (seq <= snapSeq) は
	// 流し直さない。
	snapOK := false
	var snapSeq uint64
	if screen, seq, err := cc.CaptureWithSeq(); err == nil && len(screen) > 0 {
		snapOK, snapSeq = true, seq
		if err := writeBinary(ctx, c, screen); err != nil {
			return
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-cc.Done():
			_ = c.Close(ws.StatusNormalClosure, "端末が終了した")
			return
		case <-overflow:
			_ = c.Close(ws.StatusPolicyViolation, "クライアントが遅い")
			return
		case chunk := <-out:
			if snapOK && chunk.seq <= snapSeq {
				continue
			}
			if err := writeBinary(ctx, c, chunk.data); err != nil {
				return
			}
		}
	}
}

// handleConsole は承認コンソール (console.sock) を WebSocket で中継する。
func (s *Server) handleConsole(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.authSession(w, r)
	if !ok {
		return
	}
	if !s.acquireViewer(sess.ID) {
		http.Error(w, "同時接続数の上限に達している", http.StatusServiceUnavailable)
		return
	}
	defer s.releaseViewer(sess.ID)

	c, err := s.acceptWS(w, r)
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(wsReadLimit)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	send := make(chan console.Msg, terminalQueue)
	var overflowOnce sync.Once
	overflow := make(chan struct{})
	bridge := newConsoleBridge(sess.Console, func(m console.Msg) {
		if opts := console.DecisionOptionsFor(m); opts != nil {
			m.Decisions = opts
			if decideType, ok := console.DecisionTypeFor(m.Type); ok {
				m.DecideType = decideType
			}
		}
		if !browserVisible(m) {
			return
		}
		select {
		case send <- m:
		default:
			overflowOnce.Do(func() { close(overflow) })
		}
	})
	defer bridge.Close()

	go func() {
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				cancel()
				return
			}
			var m console.Msg
			if json.Unmarshal(data, &m) != nil {
				continue
			}
			if !isDecision(m.Type) {
				continue
			}
			if err := bridge.Send(m); err != nil {
				s.logf("承認の判断を送れない: %v", err)
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-overflow:
			_ = c.Close(ws.StatusPolicyViolation, "クライアントが遅い")
			return
		case m := <-send:
			b, err := json.Marshal(m)
			if err != nil {
				continue
			}
			wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
			err = c.Write(wctx, ws.MessageText, b)
			wcancel()
			if err != nil {
				return
			}
		}
	}
}

// handleSessionInfo はブラウザにセッションのメタデータを返す。
func (s *Server) handleSessionInfo(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.authSession(w, r)
	if !ok {
		return
	}
	writeJSON(w, sessionDetailInfo(sess))
}

// isDecision はブラウザから受け付ける判断メッセージかを返す。承認コンソールの
// プロトコルのうち、判断に関わる種別だけを通す (ui / clipboard / quit は通さない)。
func isDecision(t string) bool {
	switch t {
	case "decide", "relaxdecide", "prdecide", "dockerdecide", "batchdecide", "clipdecide", "noticeanswer":
		return true
	}
	return false
}

// browserVisible は console から受けたメッセージをブラウザへ中継してよいかを返す。
// hubreissued は再発行したワンタイム URL を運ぶ。Web 承認パネルは URL 再発行を
// 扱わないため、これをブラウザへ流さない (TUI だけが受け取る)。
// opencodeforms は hub が MCP と SSE のために読む内部スナップショット。
func browserVisible(m console.Msg) bool {
	return m.Type != "hubreissued" && m.Type != openCodeFormsMsgType
}

func writeBinary(ctx context.Context, c *ws.Conn, b []byte) error {
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.Write(wctx, ws.MessageBinary, b)
}

// acceptWS は WebSocket を確立する。Cookie と Host 検査で守るため、Origin は
// 設定した基点 (と実際の待ち受け) の scheme://host:port と一致するものだけを許す。
func (s *Server) acceptWS(w http.ResponseWriter, r *http.Request) (*ws.Conn, error) {
	return ws.AcceptOrigins(w, r, s.allowedOrigins()...)
}

// allowedOrigins は WebSocket の Origin 検査で許可する基点を返す。設定した基点 URL と、
// 実際に待ち受けているアドレスを許す (後者は、基点を名前で設定して IP で直接開く場合や、
// ポート 0 で待ち受けるテストのため)。ポートまで比べるので、同一ホストの別ポートからは
// 接続できない。
func (s *Server) allowedOrigins() []string {
	out := make([]string, 0, 2)
	if s.baseURL != "" {
		out = append(out, s.baseURL)
	}
	if ln := s.httpListener(); ln != nil {
		out = append(out, "http://"+ln.Addr().String())
	}
	return out
}

// authSession は Cookie からセッションを引く。無効なら応答を書いて false を返す。
//
// パスキーでログインした運用者は ?session=<ID> で対象のセッションを指定する。
// ワンタイム URL を交換した端末は、その Cookie に束縛されたセッションだけを
// 開ける (?session=<ID> を付けるなら一致する必要がある)。
func (s *Server) authSession(w http.ResponseWriter, r *http.Request) (*Session, bool) {
	kind, cookieSess := s.authenticate(r)
	switch kind {
	case authOperator:
		id := r.URL.Query().Get("session")
		if id == "" {
			s.unauthorized(w)
			return nil, false
		}
		sess, ok := s.reg.get(id)
		if !ok {
			http.Error(w, "セッションが終了している", http.StatusNotFound)
			return nil, false
		}
		return sess, true
	case authSession:
		if id := r.URL.Query().Get("session"); id != "" && id != cookieSess.ID {
			s.unauthorized(w)
			return nil, false
		}
		return cookieSess, true
	default:
		s.unauthorized(w)
		return nil, false
	}
}

// unauthorized は未ログインの相手へログイン画面を返す。かつてはワンタイム
// URL を開くよう案内するだけだったが、運用者は通常のログイン (パスキー /
// パスワード) で入れる。ワンタイム URL の交換経路は通知リンク用に残る。
func (s *Server) unauthorized(w http.ResponseWriter) {
	s.renderLogin(w, http.StatusUnauthorized)
}

// handleExchange はワンタイム URL のシークレットを Cookie に交換する。
//
// 交換は GET に限定する。HEAD は安全メソッドで、リンクチェッカやプレビューが
// 先に叩いてシークレットを消費してしまうため受け付けない。
func (s *Server) handleExchange(w http.ResponseWriter, r *http.Request) {
	if !s.requireMethod(w, r, http.MethodGet, "この URL は使えません。") {
		return
	}
	secret := strings.TrimPrefix(r.URL.Path, "/s/")
	if secret == "" || strings.ContainsRune(secret, '/') {
		s.exchangeFail(w, http.StatusNotFound)
		return
	}
	sess := s.reg.bySecret(secret)
	if sess == nil {
		// 総当たり対策は「シークレットが一致しなかった試行」だけを数える。
		// 有効なシークレットの交換まで他人の失敗で止めない (認証導線の DoS 防止)。
		if !s.limits.Allow(hostOnly(r.RemoteAddr)) {
			http.Error(w, "試行が多すぎます。しばらくしてからどうぞ。", http.StatusTooManyRequests)
			return
		}
		s.exchangeFail(w, http.StatusNotFound)
		return
	}
	token, ok := sess.Exchange(secret)
	if !ok {
		// 使用済みかどうかは応答で区別させない (存在と状態を推測させない)。
		s.exchangeFail(w, http.StatusNotFound)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: token, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.secure,
	})
	http.Redirect(w, r, "/", http.StatusFound)
}

// exchangeFail は交換に失敗したときの一律の応答を返す。「未知」と「使用済み」で
// 本文を変えると、シークレットの存在と使用状態を判定できてしまう。
func (s *Server) exchangeFail(w http.ResponseWriter, status int) {
	http.Error(w, "この URL は使えません。", status)
}

// handleIndex は "/" の HTML を返す。パスキーでログインした運用者には
// セッション一覧を、ワンタイム URL を交換した端末にはそのセッションの
// 操作画面 (構造化されたセッション画面) を返す。
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	kind, sess := s.authenticate(r)
	switch kind {
	case authOperator:
		s.renderSessionList(w)
	case authSession:
		s.renderSessionDetail(w, sess)
	default:
		s.renderLogin(w, http.StatusUnauthorized)
	}
}

// handleSessionPage は /session/<ID> の端末画面を返す。かつて別画面だった
// /session/<ID>/detail は、端末画面か remote agent の操作画面へ転送する。
// パスキーでログインした運用者と、そのセッションに束縛された端末だけが開ける。
func (s *Server) handleSessionPage(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/session/")
	if id, ok := strings.CutSuffix(rest, "/detail"); ok {
		if id == "" || strings.ContainsRune(id, '/') {
			http.NotFound(w, r)
			return
		}
		sess, ok := s.authSessionByID(w, r, id)
		if !ok {
			return
		}
		// 詳細は端末画面のダイアログに移した。エージェントを自動起動しない
		// (agent=none) セッションだけは端末を持たない構造化画面 (PR #168) が
		// 操作画面なので、そちらへ戻す。
		target := "/session/" + url.PathEscape(sess.ID)
		if sess.Agent == "none" {
			target = "/sessions/" + url.PathEscape(sess.ID)
		}
		http.Redirect(w, r, target, http.StatusFound)
		return
	}
	id := rest
	if id == "" || strings.ContainsRune(id, '/') {
		http.NotFound(w, r)
		return
	}
	kind, cookieSess := s.authenticate(r)
	switch kind {
	case authOperator:
		sess, ok := s.reg.get(id)
		if !ok {
			http.NotFound(w, r)
			return
		}
		s.renderSessionPage(w, sess)
	case authSession:
		if cookieSess.ID != id {
			s.unauthorized(w)
			return
		}
		s.renderSessionPage(w, cookieSess)
	default:
		s.unauthorized(w)
	}
}

// handleSessionDetailPage は /sessions/<ID> の詳細 (構造化された操作画面) と、
// /sessions/<ID>/startup の起動ログ画面を処理する。
func (s *Server) handleSessionDetailPage(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/sessions/")
	if rawID, ok := strings.CutSuffix(rest, "/startup"); ok {
		id, err := url.PathUnescape(rawID)
		if err != nil || id == "" || strings.ContainsRune(id, '/') {
			http.NotFound(w, r)
			return
		}
		s.renderStartupPage(w, r, id)
		return
	}
	id, err := url.PathUnescape(rest)
	if err != nil || id == "" || strings.ContainsRune(id, '/') {
		http.NotFound(w, r)
		return
	}
	sess, ok := s.authSessionByID(w, r, id)
	if !ok {
		return
	}
	s.renderSessionDetail(w, sess)
}

// handleSettings はログイン済みの運用者に設定画面を返す。旧 /account も同じ画面を返す。
func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	s.operatorPage(w, r, s.renderSettings)
}

// displayHost は navbar の左端に固定表示する、この hub のホスト名。
// BaseURL のホスト部を使う。画面ごとに変わる文字列を navbar の左端に置くと
// 後ろの導線の位置がずれるため、ホスト名で固定する。
func (s *Server) displayHost() string {
	if u, err := url.Parse(s.baseURL); err == nil && u.Host != "" {
		return u.Host
	}
	return "quagent hub"
}

// renderSessionPage はセッションの操作画面 (端末と承認パネル) を返す。
func (s *Server) renderSessionPage(w http.ResponseWriter, sess *Session) {
	// セッション名と ID だけ差し込む (それ以外は静的な JS が /api/session から取る)。
	s.renderHTML(w, http.StatusOK, indexTemplate, map[string]string{"Name": sess.Name, "ID": sess.ID, "Host": s.displayHost()})
}

// renderSessionDetail はセッション操作画面を返す。詳細の中身は JS が
// /api/sessions/<ID> から取得し、読み込み中・未存在・失敗を出し分ける。
// 端末は画面の一部 (非 remote agent のときだけ読み込むコンポーネント) として扱う。
func (s *Server) renderSessionDetail(w http.ResponseWriter, sess *Session) {
	s.renderHTML(w, http.StatusOK, sessionDetailTemplate, map[string]string{
		"Name": sess.Name, "ID": sess.ID, "Agent": sess.Agent,
		"Remote": strconv.FormatBool(sess.Remote), "OpenCode": strconv.FormatBool(sess.OpenCode != ""),
		"OpenCodeHref": s.openCodeHref(sess), "Host": s.displayHost(),
	})
}

// renderSettings は設定画面を返す。
func (s *Server) renderSettings(w http.ResponseWriter) {
	s.renderHTML(w, http.StatusOK, settingsTemplate, map[string]string{
		"Username": s.cfg.Operator.Username, "Host": s.displayHost(),
	})
}

// renderApprovals は承認待ちの画面を返す。一覧は JS が /api/approvals から取る。
func (s *Server) renderApprovals(w http.ResponseWriter) {
	s.renderHTML(w, http.StatusOK, approvalsTemplate, map[string]string{"Host": s.displayHost()})
}

// sessionListEntry はセッション一覧の 1 行分。詳細は端末画面のダイアログに
// 移したため、通常は端末画面を指す。agent=none と OpenCode セッション
// (OpenCode socket を持つ run) は構造化された操作画面 (/sessions/<ID>) を指す。
type sessionListEntry struct {
	ID       string
	Name     string
	Agent    string
	Remote   bool
	Repo     string
	Href     string
	State    string
	OpenCode openCodeListSummary
}

type sessionListView struct {
	Sessions []sessionListEntry
	Host     string
}

// renderSessionList は登録中のセッションを一覧にして返す。
func (s *Server) renderSessionList(w http.ResponseWriter) {
	list := s.reg.list()
	sort.Slice(list, func(i, j int) bool {
		if list[i].Name != list[j].Name {
			return list[i].Name < list[j].Name
		}
		return list[i].ID < list[j].ID
	})
	view := sessionListView{Sessions: make([]sessionListEntry, 0, len(list)), Host: s.displayHost()}
	summaries := s.openCodeListSummaries(list)
	for _, sess := range list {
		escaped := url.PathEscape(sess.ID)
		href := "/session/" + escaped
		if sess.Agent == "none" || sess.OpenCode != "" {
			href = "/sessions/" + escaped
		}
		view.Sessions = append(view.Sessions, sessionListEntry{
			ID:       sess.ID,
			Name:     sess.Name,
			Agent:    sess.Agent,
			Remote:   sess.Remote,
			Repo:     sess.Repo,
			Href:     href,
			State:    sess.State(),
			OpenCode: summaries[sess.ID],
		})
	}
	s.renderHTML(w, http.StatusOK, sessionListTemplate, view)
}

// 交換試行の制限。送信元ごとに窓あたりの失敗回数を数える。
const (
	exchangeWindow   = 10 * time.Second
	exchangeMaxFails = 30
	exchangeMaxKeys  = 1024
)

type rateWindow struct {
	start time.Time
	count int
}

type rateLimiter struct {
	mu      sync.Mutex
	byKey   map[string]*rateWindow
	window  time.Duration
	max     int
	maxKeys int
}

func newRateLimiter() *rateLimiter {
	return newRateLimiterWith(exchangeWindow, exchangeMaxFails)
}

func newRateLimiterWith(window time.Duration, max int) *rateLimiter {
	return &rateLimiter{byKey: map[string]*rateWindow{}, window: window, max: max, maxKeys: exchangeMaxKeys}
}

func normalizeRateKey(key string) string {
	if key == "" {
		return "-"
	}
	return key
}

// pruneLocked は古い窓を捨て、キーの数が上限を超えたら 1 つ捨てる。
func (l *rateLimiter) pruneLocked(now time.Time) {
	if len(l.byKey) <= l.maxKeys {
		return
	}
	for k, w := range l.byKey {
		if now.Sub(w.start) > l.window {
			delete(l.byKey, k)
		}
	}
	for len(l.byKey) > l.maxKeys {
		for k := range l.byKey {
			delete(l.byKey, k)
			break
		}
	}
}

// Allow は key の試行が上限内なら true を返す。key が空なら共有バケットを使う。
// 呼び出すたびに試行を 1 回数える (交換の総当たり対策)。
func (l *rateLimiter) Allow(key string) bool {
	key = normalizeRateKey(key)
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pruneLocked(now)
	w := l.byKey[key]
	if w == nil || now.Sub(w.start) > l.window {
		l.byKey[key] = &rateWindow{start: now, count: 1}
		return true
	}
	w.count++
	return w.count <= l.max
}

// Blocked は key が現在の窓で上限に達しているかを返す (数は増やさない)。
func (l *rateLimiter) Blocked(key string) bool {
	key = normalizeRateKey(key)
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.byKey[key]
	if w == nil || now.Sub(w.start) > l.window {
		return false
	}
	return w.count >= l.max
}

// RecordFailure は失敗を 1 回数える。窓が過ぎていれば新しい窓を始める。
func (l *rateLimiter) RecordFailure(key string) {
	key = normalizeRateKey(key)
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pruneLocked(now)
	w := l.byKey[key]
	if w == nil || now.Sub(w.start) > l.window {
		l.byKey[key] = &rateWindow{start: now, count: 1}
		return
	}
	w.count++
}

// Succeed は key の連続失敗の記録を消す。
func (l *rateLimiter) Succeed(key string) {
	key = normalizeRateKey(key)
	l.mu.Lock()
	delete(l.byKey, key)
	l.mu.Unlock()
}
