// Package console は承認コンソール。quagent 本体 (Server) と、tmux のペインで
// 動く UI (RunClient) が unix socket 上の JSON 行でやり取りする。
//
// 本体は利用者の端末で動き続ける (秘密を渡す環境変数などを保持するため)。
// UI は表示と入力だけを受け持つ。エージェントのペインの __attach も同じ socket に
// つなぎ、VM が出した OSC 52 (クリップボードへの書き込み要求) を本体に渡す。
package console

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nananek/quagent/internal/access"
)

// Msg は本体と UI (・__attach) の間のメッセージ。
//
//	本体 -> UI:      request / settled / clip / clipsettled / log
//	UI -> 本体:      ui (最初に名乗る) / decide / clipdecide / quit
//	__attach -> 本体: clipboard
type Msg struct {
	Type string `json:"type"`

	ID       int      `json:"id,omitempty"`
	Domains  []string `json:"domains,omitempty"`
	Reason   string   `json:"reason,omitempty"`
	Deadline string   `json:"deadline,omitempty"`
	// DeadlineUnix は Deadline と同じ期限を UNIX 秒で持つ。Discord の
	// 時刻マークアップ (<t:UNIX:R>) のように、表示側が時刻そのものを
	// 必要とするときに使う (旧来の UI 向けに Deadline も従来どおり残す)。
	DeadlineUnix int64 `json:"deadline_unix,omitempty"`

	Status   access.Status `json:"status,omitempty"`
	Kind     access.Kind   `json:"kind,omitempty"`
	Question string        `json:"question,omitempty"`

	// Decisions は申請メッセージに対して選べる判断。サーバーが配信し、
	// 旧来のメッセージでは省略される。
	Decisions []DecisionOption `json:"decisions,omitempty"`
	// DecideType は選んだ判断を送るときのメッセージ種別。
	DecideType string `json:"decide_type,omitempty"`

	Text string `json:"text,omitempty"`
	Data []byte `json:"data,omitempty"` // クリップボードに入れたい中身
	Size int    `json:"size,omitempty"`

	// Web 遠隔操作 (hub) のアクセス URL 再発行 (hubreissue / hubreissued)。
	URL   string `json:"url,omitempty"`
	Error string `json:"error,omitempty"`

	// PR の作成承認 (prrequest / prsettled) の内容。
	Repo       string `json:"repo,omitempty"`
	Branch     string `json:"branch,omitempty"`
	Base       string `json:"base,omitempty"`
	FromBranch string `json:"from_branch,omitempty"`
	Title      string `json:"title,omitempty"`
	Body       string `json:"body,omitempty"`
	Draft      *bool  `json:"draft,omitempty"`
	Note       string `json:"note,omitempty"`

	// 動的ヘッダ・メソッド緩和 (relaxrequest / relaxsettled) の内容。
	RelaxHost    string   `json:"relax_host,omitempty"`
	RelaxHeaders []string `json:"relax_headers,omitempty"`
	RelaxMethods []string `json:"relax_methods,omitempty"`
	AllowBody    bool     `json:"allow_body,omitempty"`

	// Docker イメージの取得承認 (dockerrequest / dockersettled) の内容。
	DockerRegistry   string `json:"docker_registry,omitempty"`
	DockerRepository string `json:"docker_repository,omitempty"`
	DockerReference  string `json:"docker_reference,omitempty"`

	// パッケージ一括取得承認 (batchrequest / batchsettled) の内容。
	BatchEcosystem string      `json:"batch_ecosystem,omitempty"`
	BatchItems     []BatchItem `json:"batch_items,omitempty"`
	// BatchMetadata はパッケージ取得ではなく、依存解決のためのメタデータ参照の
	// 許可を求めるダイアログであることを示す。
	BatchMetadata bool `json:"batch_metadata,omitempty"`
	// BatchRevision は表示中の項目一覧の版。合流で内容が変わるたびに増える。
	// 判断は自分が見た版を返し、サーバーは版が一致しない判断を拒否する。
	BatchRevision int `json:"batch_revision,omitempty"`

	// 承認不要の通知 (Type "notice" / "noticesettled")。エージェントやツールが
	// 利用者へ知らせるだけで、原則として判断は求めない。NoticeKind は表示の見出しに使う。
	NoticeKind   string        `json:"notice_kind,omitempty"`
	NoticeFields []NoticeField `json:"notice_fields,omitempty"`
	NoticeStatus string        `json:"notice_status,omitempty"`
	// 通知に回答ボタンとモーダルを付ける場合の入力仕様と、Discord から返った
	// 回答 (noticeanswer) を運ぶ。
	NoticeInteractive bool           `json:"notice_interactive,omitempty"`
	NoticeInputs      []NoticeInput  `json:"notice_inputs,omitempty"`
	NoticeKey         string         `json:"notice_key,omitempty"`
	NoticeAnswer      map[string]any `json:"notice_answer,omitempty"`

	// opencode の未回答フォーム (opencodeforms) の一覧。run 側の中継が持つ
	// active forms をそのまま映す。
	OpenCodeForms []OpenCodeForm `json:"opencode_forms,omitempty"`
}

// OpenCodeForm は opencode の未回答フォーム 1 件の要約。
type OpenCodeForm struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id,omitempty"`
	Title     string `json:"title,omitempty"`
	Summary   string `json:"summary,omitempty"`
}

// NoticeField は承認不要の通知に並べる 1 項目。Label は見出し、Text は本文。
type NoticeField struct {
	Label string `json:"label,omitempty"`
	Text  string `json:"text,omitempty"`
}

// NoticeInput は通知の回答フォーム 1 項目の入力仕様。Type は string / number /
// integer / boolean / multiselect。Key はエージェントへ返す回答のキー。
type NoticeInput struct {
	Key      string         `json:"key"`
	Label    string         `json:"label,omitempty"`
	Type     string         `json:"type,omitempty"`
	Required bool           `json:"required,omitempty"`
	Custom   bool           `json:"custom,omitempty"`
	Multiple bool           `json:"multiple,omitempty"`
	Options  []NoticeOption `json:"options,omitempty"`
}

// NoticeOption は選択肢 1 つ。Value を回答としてエージェントへ返す。
type NoticeOption struct {
	Label       string `json:"label,omitempty"`
	Value       string `json:"value,omitempty"`
	Description string `json:"description,omitempty"`
}

// BatchItem はバッチ承認でダウンロードされる 1 つの項目。
type BatchItem struct {
	Ecosystem string `json:"ecosystem"` // "go", "cargo", "npm", "pypi", "docker"
	Name      string `json:"name"`      // パッケージ名 / クレート名
	Version   string `json:"version"`   // バージョン / タグ
}

// ApprovalObserver は承認待ちの発生・更新・決着を外部 (Discord Bot など) に
// 伝えるためのフック。Observe は broadcast から呼ばれるので、ブロックしては
// ならない (キューに積むなどして即座に戻る)。
type ApprovalObserver interface {
	Observe(msg Msg)
}

// BatchDownloadInfo はバッチ承認リクエスト情報。
type BatchDownloadInfo struct {
	Ecosystem string
	Items     []BatchItem
	// Metadata はパッケージそのものではなく、依存解決のためのメタデータ参照の
	// 許可を求める。承認はこの run 中の参照すべてに効く。
	Metadata bool
}

const (
	writeTimeout = 2 * time.Second // UI が受け取らなくても本体が止まらないように
	maxBacklog   = 200             // UI が繋がる前に溜めるログ
)

type client struct {
	c   net.Conn
	enc *json.Encoder
}

// Option は Server の構築時オプション。
type Option func(*Server)

// WithDecisionTimeout は承認待ちタイムアウトを指定する。
// 設定可能範囲外の値は採用せず既定値を残す。
func WithDecisionTimeout(d time.Duration) Option {
	return func(s *Server) {
		if d >= access.MinDecisionTimeout && d <= access.MaxDecisionTimeout {
			s.decisionTimeout = d
		}
	}
}

// Server は本体側。申請と DNS の拒否を UI に流し、UI の判断を Manager に渡す。
type Server struct {
	m    *access.Manager
	sock string
	l    net.Listener

	decisionTimeout time.Duration

	// Quit は UI から終了の指示が来ると閉じる。
	Quit     chan struct{}
	quitOnce sync.Once
	// Clipboard は承認されたクリップボードの中身を host に入れる (nil なら TmuxClipboard)。
	Clipboard func([]byte) error

	// hubReissue は Web 遠隔操作 (hub) のアクセス URL を再発行する。run が hub に
	// 登録したときに設定する (nil なら hub 未登録)。s.mu で保護する。
	hubReissue func() (string, error)

	// notifyCommand は承認待ちが発生したときに実行するコマンド (引数配列)。
	// notified は通知済みの申請を kind:id で覚え、決着したら消す。
	notifyMu      sync.Mutex
	notifyCommand []string
	notified      map[string]bool

	mu         sync.Mutex
	noticeMu   sync.Mutex
	clients    map[*client]bool
	shown      map[int]bool // UI に送った申請
	shownRelax map[int]bool // UI に送った緩和申請
	backlog    []Msg        // UI が繋がる前のログ
	clip       clipState
	observer   ApprovalObserver

	// opencodeFormsSource は未回答フォームの現在値を返す (run 側の relay)。
	// 登録時に現在値を送り、変更時は BroadcastOpenCodeForms で全 UI に配る。
	openCodeFormsSource func() []OpenCodeForm

	// notices は unanswered の通知 (opencode のフォームなど) を NoticeKey で覚える。
	// 接続中の UI に配り、後から接続した UI にも未決着の通知を再送する。
	notices map[string]Msg
	// noticeAnswerer は noticeanswer を実際のフォーム中継 (opencodeNoticeRelay) へ渡す。
	noticeAnswerer NoticeAnswerer

	// PR の作成承認。access.Manager とは別に、この Server が直接待つ。
	prMu      sync.Mutex
	prNextID  int
	prPending []*prRequest

	// Docker イメージの取得承認。
	dockerMu      sync.Mutex
	dockerNextID  int
	dockerPending []*dockerRequest

	// パッケージ一括取得承認 (バッチ承認)。
	batchMu      sync.Mutex
	batchNextID  int
	batchPending []*batchRequest
}

type batchRequest struct {
	id       int
	info     BatchDownloadInfo
	created  time.Time
	done     chan struct{}
	status   access.Status
	kind     access.Kind
	revision int
	metadata bool
	approved bool
}

// maxBatchReview は 1 枚のダイアログでレビューさせる項目数の上限。表示しきれない
// 項目を同じ承認で通さないため、超えた分は次のダイアログに分ける。
const maxBatchReview = 10

// PRInfo は承認コンソールに諮る PR 作成の内容。
type PRInfo struct {
	// Repo は複数リポジトリのうちどのリポジトリか (/work 下のディレクトリ名)。
	// 単一リポジトリのときは空。
	Repo       string
	Branch     string
	Base       string
	FromBranch string
	Title      string
	Body       string
	// Draft は PR のドラフト状態の希望。nil なら現状維持 (新規は通常の PR)。
	Draft *bool
	// Note は承認者に見せる備考 (直前の質問への回答など)。
	Note string
}

type prRequest struct {
	id       int
	info     PRInfo
	created  time.Time
	done     chan struct{}
	status   access.Status
	approved bool
	question string
}

// DockerImageInfo は承認コンソールに諮る Docker イメージ取得の内容。
type DockerImageInfo struct {
	Registry   string // "docker.io" または "ghcr.io"
	Repository string // "library/golang", "astral-sh/uv" など
	Reference  string // "1.24", "latest", または digest
}

type dockerRequest struct {
	id       int
	info     DockerImageInfo
	created  time.Time
	done     chan struct{}
	status   access.Status
	approved bool
}

// NewServer は sock で待ち受ける Server を作る。
func NewServer(m *access.Manager, sock string, opts ...Option) (*Server, error) {
	_ = os.Remove(sock)
	l, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	s := &Server{m: m, sock: sock, l: l, Quit: make(chan struct{}),
		decisionTimeout: access.DecisionTimeout,
		clients:         map[*client]bool{}, shown: map[int]bool{}, shownRelax: map[int]bool{},
		notified: map[string]bool{}, notices: map[string]Msg{}}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	m.Log = s.Log
	go s.accept()
	go s.watch()
	return s, nil
}

// Close は待ち受けを止め、待機中の承認と監視 goroutine も終わらせる。
func (s *Server) Close() {
	s.TriggerQuit()
	s.l.Close()
}

// Log は UI にログを流す。
func (s *Server) Log(text string) {
	s.broadcast(Msg{Type: "log", Text: time.Now().Format("15:04:05 ") + text})
}

func (s *Server) broadcast(msg Msg) {
	s.mu.Lock()
	obs := s.observer
	if len(s.clients) == 0 && msg.Type == "log" {
		if len(s.backlog) < maxBacklog {
			s.backlog = append(s.backlog, msg)
		}
		s.mu.Unlock()
		return
	}
	for cl := range s.clients {
		if s.send(cl, msg) != nil {
			delete(s.clients, cl)
			cl.c.Close()
		}
	}
	s.mu.Unlock()
	if obs != nil && isApprovalMsg(msg.Type) {
		obs.Observe(msg)
	}
}

// isApprovalMsg は承認の発生・更新・決着を表すメッセージかを返す。
func isApprovalMsg(t string) bool {
	switch t {
	case "request", "relaxrequest", "clip", "prrequest", "dockerrequest", "batchrequest",
		"settled", "clipsettled", "prsettled", "relaxsettled", "dockersettled", "batchsettled":
		return true
	}
	return false
}

// send は 1 つの UI に送る (s.mu を持って呼ぶ)。
func (s *Server) send(cl *client, msg Msg) error {
	_ = cl.c.SetWriteDeadline(time.Now().Add(writeTimeout))
	return cl.enc.Encode(msg)
}

func (s *Server) accept() {
	for {
		c, err := s.l.Accept()
		if err != nil {
			return
		}
		go s.serve(c)
	}
}

func (s *Server) serve(c net.Conn) {
	defer c.Close()
	cl := &client{c: c, enc: json.NewEncoder(c)}
	defer func() {
		s.mu.Lock()
		delete(s.clients, cl)
		s.mu.Unlock()
	}()
	dec := json.NewDecoder(c)
	for {
		var msg Msg
		if err := dec.Decode(&msg); err != nil {
			return
		}
		switch msg.Type {
		case "ui":
			s.register(cl)
		case "decide":
			err := s.m.Decide(msg.ID, access.Decision{Status: msg.Status, Kind: msg.Kind, Question: msg.Question})
			if err != nil {
				s.Log("判断を反映できない: " + err.Error())
			}
		case "relaxdecide":
			err := s.m.DecideRelaxation(msg.ID, access.Decision{Status: msg.Status, Kind: msg.Kind, Question: msg.Question})
			if err != nil {
				s.Log("緩和判断を反映できない: " + err.Error())
			}
		case "clipboard":
			s.onClipboard(msg)
		case "clipdecide":
			s.clipDecide(msg.ID, msg.Status == access.Approved)
		case "prdecide":
			s.settlePR(msg.ID, msg.Status, msg.Question)
		case "dockerdecide":
			s.settleDocker(msg.ID, msg.Status)
		case "batchdecide":
			s.settleBatch(msg.ID, msg.Status, msg.Kind, msg.BatchRevision)
		case "noticeanswer":
			applied, err := s.ApplyDecision(msg)
			if err != nil {
				s.Log("通知の回答を反映できない: " + err.Error())
			} else if !applied {
				s.Log("通知の回答は既に処理済みか対象が無い")
			}
		case "hubreissue":
			s.reissueHubURL()
		case "quit":
			s.TriggerQuit()
		}
	}
}

// TriggerQuit はコンソールの終了シグナルを発火する。
func (s *Server) TriggerQuit() {
	s.quitOnce.Do(func() { close(s.Quit) })
}

// SetHubReissue は hub のアクセス URL を再発行する関数を設定する (run が hub に
// 登録したときに呼ぶ)。nil なら hub 未登録として扱う。
func (s *Server) SetHubReissue(f func() (string, error)) {
	s.mu.Lock()
	s.hubReissue = f
	s.mu.Unlock()
}

// SetNotifyCommand は承認待ちが発生したときに実行するコマンド (引数配列) を設定する。
// スライスはコピーして保持する。
func (s *Server) SetNotifyCommand(argv []string) {
	s.notifyMu.Lock()
	if len(argv) == 0 {
		s.notifyCommand = nil
	} else {
		s.notifyCommand = append([]string(nil), argv...)
	}
	s.notifyMu.Unlock()
}

// SetOpenCodeFormsSource は opencode の未回答フォームを読む関数を設定し、
// 現在値を接続中の UI へ配る。ソースは呼び出しごとに現在値を返す。
func (s *Server) SetOpenCodeFormsSource(source func() []OpenCodeForm) {
	s.mu.Lock()
	s.openCodeFormsSource = source
	s.mu.Unlock()
	s.BroadcastOpenCodeForms()
}

// BroadcastOpenCodeForms はソースから未回答フォームのスナップショットを読み、
// 全 UI へ opencodeforms として配る。空でも配る (最後のフォーム消滅を伝える)。
func (s *Server) BroadcastOpenCodeForms() {
	s.mu.Lock()
	source := s.openCodeFormsSource
	s.mu.Unlock()
	if source == nil {
		return
	}
	forms := source()
	if forms == nil {
		forms = []OpenCodeForm{}
	}
	s.broadcast(Msg{Type: "opencodeforms", OpenCodeForms: forms})
}

// NoticeAnswerer は noticeanswer をフォームの中継へ渡す受け口。
type NoticeAnswerer interface {
	ApplyDecision(Msg) (bool, error)
}

// SetNoticeAnswerer は noticeanswer を渡す先 (opencodeNoticeRelay) を設定する。
func (s *Server) SetNoticeAnswerer(a NoticeAnswerer) {
	s.mu.Lock()
	s.noticeAnswerer = a
	s.mu.Unlock()
}

// Notify は未決着の通知を UI へ配る。同じ key の再送は表示を差し替え、
// 後から接続した UI にも register で再送する。opencodeNoticeSink を満たす。
func (s *Server) Notify(key string, msg Msg) {
	if s == nil {
		return
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	if msg.Type == "" {
		msg.Type = "notice"
	}
	msg.NoticeKey = key
	s.noticeMu.Lock()
	if s.notices == nil {
		s.notices = map[string]Msg{}
	}
	s.notices[key] = msg
	s.noticeMu.Unlock()
	s.broadcast(msg)
}

// NotifySettled は決着した通知を未決着一覧から外し、UI へ決着を配る。
// opencodeNoticeSink を満たす。
func (s *Server) NotifySettled(key string, msg Msg) {
	if s == nil {
		return
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	if msg.Type == "" {
		msg.Type = "noticesettled"
	}
	msg.NoticeKey = key
	s.noticeMu.Lock()
	delete(s.notices, key)
	s.noticeMu.Unlock()
	s.broadcast(msg)
}

func (s *Server) pendingNoticesSnapshot() []Msg {
	s.noticeMu.Lock()
	defer s.noticeMu.Unlock()
	keys := make([]string, 0, len(s.notices))
	for key := range s.notices {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]Msg, 0, len(keys))
	for _, key := range keys {
		out = append(out, s.notices[key])
	}
	return out
}

// SetApprovalObserver は承認の発生・更新・決着を受け取る外部フックを設定する。
// 設定時点で保留中の申請があれば、それらもすぐに通知する。
func (s *Server) SetApprovalObserver(o ApprovalObserver) {
	if o == nil {
		s.mu.Lock()
		s.observer = nil
		s.mu.Unlock()
		return
	}
	// 保留中の申請を流すだけでなく、watch が流したのと同じく提示済み (shown) に
	// 記録する。watch は shown にある申請が pending から消えたのを見て settled を
	// 流すので、ここで記録しないと set 直後に決着した申請の settled が届かない。
	pending := s.m.Pending()
	pendingRelax := s.m.PendingRelaxations()
	var msgs []Msg
	for _, r := range pending {
		msgs = append(msgs, s.requestMsg(r))
	}
	for _, r := range pendingRelax {
		msgs = append(msgs, s.relaxRequestMsg(r))
	}
	s.mu.Lock()
	s.observer = o
	for _, r := range pending {
		s.shown[r.ID] = true
	}
	for _, r := range pendingRelax {
		s.shownRelax[r.ID] = true
	}
	if s.clip.pending != nil {
		msgs = append(msgs, clipMsg(s.clip.pending))
	}
	s.mu.Unlock()
	s.prMu.Lock()
	for _, r := range s.prPending {
		msgs = append(msgs, s.prRequestMsg(r))
	}
	s.prMu.Unlock()
	s.dockerMu.Lock()
	for _, r := range s.dockerPending {
		msgs = append(msgs, s.dockerRequestMsg(r))
	}
	s.dockerMu.Unlock()
	s.batchMu.Lock()
	for _, r := range s.batchPending {
		msgs = append(msgs, s.batchRequestMsg(r))
	}
	s.batchMu.Unlock()
	for _, m := range msgs {
		o.Observe(m)
	}
}

// ApplyDecision は承認コンソール以外 (Discord Bot など) から届いた判断を
// 適用する。既に他の経路で決着済みなら applied=false を返す。
func (s *Server) ApplyDecision(m Msg) (applied bool, err error) {
	switch m.Type {
	case "decide":
		if m.Status == access.TimedOut {
			if err := s.m.Timeout(m.ID); err != nil {
				return false, err
			}
			return true, nil
		}
		if err := s.m.Decide(m.ID, access.Decision{Status: m.Status, Kind: m.Kind, Question: m.Question}); err != nil {
			return false, err
		}
		return true, nil
	case "relaxdecide":
		if m.Status == access.TimedOut {
			if err := s.m.TimeoutRelaxation(m.ID); err != nil {
				return false, err
			}
			return true, nil
		}
		if err := s.m.DecideRelaxation(m.ID, access.Decision{Status: m.Status, Kind: m.Kind, Question: m.Question}); err != nil {
			return false, err
		}
		return true, nil
	case "prdecide":
		switch m.Status {
		case access.Approved, access.Denied, access.TimedOut:
		case access.Question:
			if strings.TrimSpace(m.Question) == "" {
				return false, fmt.Errorf("PR の質問が空")
			}
		default:
			return false, fmt.Errorf("PR の判断が不正: %s", m.Status)
		}
		return s.settlePR(m.ID, m.Status, m.Question), nil
	case "dockerdecide":
		if m.Status != access.Approved && m.Status != access.Denied && m.Status != access.TimedOut {
			return false, fmt.Errorf("Docker 取得の判断が不正: %s", m.Status)
		}
		return s.settleDocker(m.ID, m.Status), nil
	case "clipdecide":
		if m.Status == access.TimedOut {
			return s.clipSettle(m.ID, false, "時間切れ (拒否扱い)"), nil
		}
		if m.Status != access.Approved && m.Status != access.Denied {
			return false, fmt.Errorf("クリップボードの判断が不正: %s", m.Status)
		}
		return s.clipDecide(m.ID, m.Status == access.Approved), nil
	case "batchdecide":
		if m.Status != access.Approved && m.Status != access.Denied && m.Status != access.TimedOut {
			return false, fmt.Errorf("パッケージ取得の判断が不正: %s", m.Status)
		}
		if m.Status == access.Approved && m.Kind != access.Once && m.Kind != access.Session {
			return false, fmt.Errorf("パッケージ取得の承認種別が不正: %q", m.Kind)
		}
		return s.settleBatch(m.ID, m.Status, m.Kind, m.BatchRevision), nil
	case "noticeanswer":
		key := strings.TrimSpace(m.NoticeKey)
		if key == "" {
			return false, fmt.Errorf("通知の回答にキーが無い")
		}
		s.noticeMu.Lock()
		notice, ok := s.notices[key]
		s.noticeMu.Unlock()
		if ok && notice.NoticeInteractive && len(notice.NoticeInputs) > 0 {
			answer, errText := NormalizeNoticeAnswer(notice.NoticeInputs, m.NoticeAnswer)
			if errText != "" {
				return false, fmt.Errorf("通知の回答が不正: %s", errText)
			}
			m.NoticeAnswer = answer
		}
		s.mu.Lock()
		applier := s.noticeAnswerer
		s.mu.Unlock()
		if applier == nil {
			return false, nil
		}
		return applier.ApplyDecision(m)
	default:
		return false, fmt.Errorf("不明な判断の種類: %q", m.Type)
	}
}

const notifyCommandTimeout = 5 * time.Second

// notifyApproval は新しい承認待ちについて notify_command を 1 回だけ非同期に実行する。
// 同じ種別・ID の再送 (batch の合流など) では鳴らさない。承認内容は渡さない。
func (s *Server) notifyApproval(kind string, id int) {
	key := fmt.Sprintf("%s:%d", kind, id)
	s.notifyMu.Lock()
	if len(s.notifyCommand) == 0 || s.notified[key] {
		s.notifyMu.Unlock()
		return
	}
	s.notified[key] = true
	argv := append([]string(nil), s.notifyCommand...)
	s.notifyMu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), notifyCommandTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		// 標準入出力はつながず、失敗しても承認処理は止めない。
		cmd.Stdin = nil
		cmd.Stdout = nil
		cmd.Stderr = nil
		_ = cmd.Run()
	}()
}

// clearNotifyApproval は決着した承認待ちの重複防止の記録を消す。
func (s *Server) clearNotifyApproval(kind string, id int) {
	key := fmt.Sprintf("%s:%d", kind, id)
	s.notifyMu.Lock()
	delete(s.notified, key)
	s.notifyMu.Unlock()
}

// reissueHubURL は UI からの要求で hub のアクセス URL を再発行し、結果を全 UI に配る。
func (s *Server) reissueHubURL() {
	s.mu.Lock()
	f := s.hubReissue
	s.mu.Unlock()
	if f == nil {
		s.broadcast(Msg{Type: "hubreissued", Error: "hub に登録されていない"})
		return
	}
	url, err := f()
	if err != nil {
		s.Log("hub のアクセス URL を再発行できない: " + err.Error())
		s.broadcast(Msg{Type: "hubreissued", Error: err.Error()})
		return
	}
	// URL 自体はログに残さない (ログは hub 経由でブラウザにも届くため)。
	s.Log("hub のアクセス URL を再発行した")
	s.broadcast(Msg{Type: "hubreissued", URL: url})
}

// register は UI として名乗った接続に、溜めたログと承認待ちを送り、以後の通知先にする。
func (s *Server) register(cl *client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, msg := range s.backlog {
		_ = s.send(cl, msg)
	}
	s.backlog = nil
	if s.openCodeFormsSource != nil {
		forms := s.openCodeFormsSource()
		if forms == nil {
			forms = []OpenCodeForm{}
		}
		_ = s.send(cl, Msg{Type: "opencodeforms", OpenCodeForms: forms})
	}
	for _, notice := range s.pendingNoticesSnapshot() {
		_ = s.send(cl, notice)
	}
	for _, r := range s.m.Pending() {
		_ = s.send(cl, s.requestMsg(r))
	}
	for _, r := range s.m.PendingRelaxations() {
		_ = s.send(cl, s.relaxRequestMsg(r))
	}
	if s.clip.pending != nil {
		_ = s.send(cl, clipMsg(s.clip.pending))
	}
	s.prMu.Lock()
	for _, r := range s.prPending {
		_ = s.send(cl, s.prRequestMsg(r))
	}
	s.prMu.Unlock()
	s.dockerMu.Lock()
	for _, r := range s.dockerPending {
		_ = s.send(cl, s.dockerRequestMsg(r))
	}
	s.dockerMu.Unlock()
	s.batchMu.Lock()
	for _, r := range s.batchPending {
		_ = s.send(cl, s.batchRequestMsg(r))
	}
	s.batchMu.Unlock()
	s.clients[cl] = true
}

func (s *Server) requestMsg(r *access.Request) Msg {
	deadline := r.Created.Add(s.decisionTimeout)
	return Msg{Type: "request", ID: r.ID, Domains: r.Domains, Reason: r.Reason,
		Deadline: deadline.Format("15:04:05"), DeadlineUnix: deadline.Unix()}
}

func (s *Server) relaxRequestMsg(r *access.RelaxRequest) Msg {
	deadline := r.Created.Add(s.decisionTimeout)
	return Msg{Type: "relaxrequest", ID: r.ID,
		RelaxHost:    r.Relaxation.Host,
		RelaxHeaders: r.Relaxation.Headers,
		RelaxMethods: r.Relaxation.Methods,
		AllowBody:    r.Relaxation.AllowBody,
		Reason:       r.Reason,
		Deadline:     deadline.Format("15:04:05"),
		DeadlineUnix: deadline.Unix()}
}

// PRQuestionError は PR 作成の承認で、承認者が判断の代わりに質問を返した
// ことを表す。PR は作成されず、呼び出し側は質問に答えて再申請する。
type PRQuestionError struct {
	Question string
}

func (e *PRQuestionError) Error() string {
	return "PR の作成承認で質問が返った。質問に答えて再度 create_pull_request してください: " + e.Question
}

// ApprovalQuestion は質問文を返す。pr.Publisher が質問による差し戻しを
// 通常の失敗と区別するために使う。
func (e *PRQuestionError) ApprovalQuestion() string { return e.Question }

// AskPR は PR の作成を承認コンソールに諮り、承認されるまで待つ。拒否・時間切れ・
// 終了ならエラーを返し、呼び出し側 (pr.Publisher) は push しない。質問が返った
// 場合も *PRQuestionError を返し、PR は作成しない。
func (s *Server) AskPR(info PRInfo) error {
	req := &prRequest{info: info, created: time.Now(), done: make(chan struct{})}
	s.prMu.Lock()
	s.prNextID++
	req.id = s.prNextID
	s.prPending = append(s.prPending, req)
	s.prMu.Unlock()
	s.notifyApproval("prrequest", req.id)
	s.broadcast(s.prRequestMsg(req))

	t := time.NewTimer(s.decisionTimeout)
	defer t.Stop()
	select {
	case <-req.done:
	case <-t.C:
		s.settlePR(req.id, access.TimedOut)
		<-req.done
	case <-s.Quit:
		s.settlePR(req.id, access.Denied)
		return fmt.Errorf("終了したので PR を作らなかった")
	}
	if req.status == access.Question {
		return &PRQuestionError{Question: req.question}
	}
	if req.approved {
		return nil
	}
	if req.status == access.TimedOut {
		return fmt.Errorf("時間切れで承認されなかったので PR を作らなかった")
	}
	return fmt.Errorf("PR の作成は承認されなかった")
}

// settlePR は承認待ちの PR を決着させ、UI に知らせる。既に決着していれば何もしない。
func (s *Server) settlePR(id int, status access.Status, question ...string) bool {
	s.prMu.Lock()
	idx := -1
	for i, r := range s.prPending {
		if r.id == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.prMu.Unlock()
		return false
	}
	req := s.prPending[idx]
	s.prPending = append(s.prPending[:idx], s.prPending[idx+1:]...)
	req.status = status
	req.approved = status == access.Approved
	if len(question) > 0 && status == access.Question {
		req.question = question[0]
	}
	s.prMu.Unlock()
	s.clearNotifyApproval("prrequest", id)
	close(req.done)
	s.broadcast(Msg{Type: "prsettled", ID: id, Status: status, Question: req.question})
	return true
}

func (s *Server) prRequestMsg(r *prRequest) Msg {
	deadline := r.created.Add(s.decisionTimeout)
	return Msg{Type: "prrequest", ID: r.id, Repo: r.info.Repo, Branch: r.info.Branch, Base: r.info.Base,
		FromBranch: r.info.FromBranch, Title: r.info.Title, Body: r.info.Body, Draft: r.info.Draft,
		Note:     r.info.Note,
		Deadline: deadline.Format("15:04:05"), DeadlineUnix: deadline.Unix()}
}

// AskDockerDownload は Docker イメージのキャッシュ取得を承認コンソールに諮り、承認されるまで待つ。
func (s *Server) AskDockerDownload(info DockerImageInfo) error {
	req := &dockerRequest{info: info, created: time.Now(), done: make(chan struct{})}
	s.dockerMu.Lock()
	s.dockerNextID++
	req.id = s.dockerNextID
	s.dockerPending = append(s.dockerPending, req)
	s.dockerMu.Unlock()
	s.notifyApproval("dockerrequest", req.id)
	s.broadcast(s.dockerRequestMsg(req))

	t := time.NewTimer(s.decisionTimeout)
	defer t.Stop()
	select {
	case <-req.done:
	case <-t.C:
		s.settleDocker(req.id, access.TimedOut)
		<-req.done
	case <-s.Quit:
		s.settleDocker(req.id, access.Denied)
		return fmt.Errorf("終了したので Docker イメージを取得しなかった")
	}
	if req.approved {
		return nil
	}
	if req.status == access.TimedOut {
		return fmt.Errorf("時間切れで承認されなかったので Docker イメージを取得しなかった")
	}
	return fmt.Errorf("Docker イメージの取得は承認されなかった")
}

// settleDocker は承認待ちの Docker イメージ取得を決着させ、UI に知らせる。
func (s *Server) settleDocker(id int, status access.Status) bool {
	s.dockerMu.Lock()
	idx := -1
	for i, r := range s.dockerPending {
		if r.id == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.dockerMu.Unlock()
		return false
	}
	req := s.dockerPending[idx]
	s.dockerPending = append(s.dockerPending[:idx], s.dockerPending[idx+1:]...)
	req.status = status
	req.approved = status == access.Approved
	s.dockerMu.Unlock()
	s.clearNotifyApproval("dockerrequest", id)
	close(req.done)
	s.broadcast(Msg{Type: "dockersettled", ID: id, Status: status})
	return true
}

func (s *Server) dockerRequestMsg(r *dockerRequest) Msg {
	deadline := r.created.Add(s.decisionTimeout)
	return Msg{
		Type:             "dockerrequest",
		ID:               r.id,
		DockerRegistry:   r.info.Registry,
		DockerRepository: r.info.Repository,
		DockerReference:  r.info.Reference,
		Deadline:         deadline.Format("15:04:05"),
		DeadlineUnix:     deadline.Unix(),
	}
}

// AskBatchDownload はパッケージ一括取得を承認コンソールに諮り、承認されるまで待つ。
// 既に未決のダイアログがあれば新しい項目をそこへ合流させ、1 枚にまとめる。
// 戻り値の kind は承認の種類で、Session なら呼び出し側は同じエコシステムの取得を
// この run のあいだ確認なしで通してよい。
func (s *Server) AskBatchDownload(info BatchDownloadInfo) (access.Kind, error) {
	if info.Metadata {
		return s.askBatchMetadata(info)
	}

	info.Items = normalizeBatchItems(info.Ecosystem, info.Items)
	if len(info.Items) == 0 {
		return access.Once, nil
	}
	info.Ecosystem = batchEcosystems(info.Items, info.Ecosystem)

	// 1 枚に表示できる件数に分ける。Session が選ばれたら残りは諮らない。
	for start := 0; start < len(info.Items); start += maxBatchReview {
		end := min(start+maxBatchReview, len(info.Items))
		kind, err := s.askBatchChunk(BatchDownloadInfo{
			Ecosystem: info.Ecosystem,
			Items:     info.Items[start:end],
		})
		if err != nil {
			return "", err
		}
		if kind == access.Session {
			return access.Session, nil
		}
	}
	return access.Once, nil
}

// askBatchChunk は 1 枚分の項目を未決ダイアログへ合流させ、判断を待つ。
func (s *Server) askBatchChunk(info BatchDownloadInfo) (access.Kind, error) {
	req, msg, merged := s.addOrMergeBatch(info)
	if !merged {
		s.notifyApproval("batchrequest", req.id)
	}
	// 新規でも合流でも、表示中のダイアログを最新の内容に更新する (同じ ID で再送)。
	s.broadcast(msg)
	return s.waitBatch(req, merged)
}

// askBatchMetadata はメタデータ参照の許可を 1 回だけ諮る。合流はしない。
// 承認は run 全体に効くので、UI が once / session のどちらを返しても Session を返す。
func (s *Server) askBatchMetadata(info BatchDownloadInfo) (access.Kind, error) {
	info.Items = nil
	if strings.TrimSpace(info.Ecosystem) == "" {
		return "", fmt.Errorf("メタデータ参照の対象エコシステムが空")
	}

	s.batchMu.Lock()
	s.batchNextID++
	req := &batchRequest{
		id:       s.batchNextID,
		info:     info,
		created:  time.Now(),
		done:     make(chan struct{}),
		revision: 1,
		metadata: true,
	}
	s.batchPending = append(s.batchPending, req)
	s.batchMu.Unlock()
	s.notifyApproval("batchrequest", req.id)
	s.broadcast(s.batchRequestMsg(req))

	if _, err := s.waitBatch(req, false); err != nil {
		return "", err
	}
	return access.Session, nil
}

// waitBatch はダイアログの決着を待つ。merged のときは、ダイアログを出した側の
// タイマーと終了処理に任せる。
func (s *Server) waitBatch(req *batchRequest, merged bool) (access.Kind, error) {
	if !merged {
		t := time.NewTimer(s.decisionTimeout)
		defer t.Stop()
		select {
		case <-req.done:
		case <-t.C:
			s.settleBatch(req.id, access.TimedOut, "", 0)
			<-req.done
		case <-s.Quit:
			s.settleBatch(req.id, access.Denied, "", 0)
			return "", fmt.Errorf("終了したのでパッケージを取得しなかった")
		}
	} else {
		<-req.done
	}

	if req.approved {
		if req.kind == access.Session {
			return access.Session, nil
		}
		return access.Once, nil
	}
	if req.status == access.TimedOut {
		if req.metadata {
			return "", fmt.Errorf("時間切れで承認されなかったのでメタデータを参照しなかった")
		}
		return "", fmt.Errorf("時間切れで承認されなかったのでパッケージを取得しなかった")
	}
	if req.metadata {
		return "", fmt.Errorf("メタデータの参照は承認されなかった")
	}
	return "", fmt.Errorf("パッケージの取得は承認されなかった")
}

// addOrMergeBatch は未決のダイアログに項目を合流させる。合流先が無ければ新しい
// 申請を作る。merged は既存のダイアログへ合流したとき true。msg は表示用の
// スナップショット (合流で内容が変わるため、ロックを離す前に作る)。
func (s *Server) addOrMergeBatch(info BatchDownloadInfo) (req *batchRequest, msg Msg, merged bool) {
	s.batchMu.Lock()
	defer s.batchMu.Unlock()
	for _, r := range s.batchPending {
		if r.metadata {
			continue
		}
		if len(r.info.Items)+len(info.Items) > maxBatchReview {
			continue
		}
		r.info.Items = appendDedupBatchItems(r.info.Items, info.Items)
		r.info.Ecosystem = batchEcosystems(r.info.Items, r.info.Ecosystem)
		r.revision++
		return r, s.batchRequestMsg(r), true
	}
	s.batchNextID++
	req = &batchRequest{info: info, created: time.Now(), done: make(chan struct{}), revision: 1}
	req.id = s.batchNextID
	s.batchPending = append(s.batchPending, req)
	return req, s.batchRequestMsg(req), false
}

// normalizeBatchItems は項目のエコシステムを補い、重複を落とす。
func normalizeBatchItems(ecosystem string, items []BatchItem) []BatchItem {
	out := make([]BatchItem, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, it := range items {
		if it.Ecosystem == "" {
			it.Ecosystem = ecosystem
		}
		key := it.Ecosystem + "\x00" + it.Name
		if it.Name == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, it)
	}
	return out
}

// appendDedupBatchItems は dst に無い項目だけを足す。
func appendDedupBatchItems(dst, add []BatchItem) []BatchItem {
	seen := make(map[string]bool, len(dst)+len(add))
	for _, it := range dst {
		seen[it.Ecosystem+"\x00"+it.Name] = true
	}
	for _, it := range add {
		key := it.Ecosystem + "\x00" + it.Name
		if it.Name == "" || seen[key] {
			continue
		}
		seen[key] = true
		dst = append(dst, it)
	}
	return dst
}

// batchEcosystems は項目に含まれるエコシステムを列挙する。複数エコシステムを
// 1 枚のダイアログにまとめたとき、表示用に "npm, pypi" のように返す。
func batchEcosystems(items []BatchItem, fallback string) string {
	seen := make(map[string]bool, len(items))
	var list []string
	for _, it := range items {
		if it.Ecosystem == "" || seen[it.Ecosystem] {
			continue
		}
		seen[it.Ecosystem] = true
		list = append(list, it.Ecosystem)
	}
	if len(list) == 0 {
		return fallback
	}
	return strings.Join(list, ", ")
}

// settleBatch は承認待ちのバッチ取得を決着させ、UI に知らせる。
// 項目一覧が更新された後に古い版の承認が届いた場合は決着させない。
func (s *Server) settleBatch(id int, status access.Status, kind access.Kind, revision int) bool {
	s.batchMu.Lock()
	idx := -1
	for i, r := range s.batchPending {
		if r.id == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.batchMu.Unlock()
		return false
	}
	req := s.batchPending[idx]
	if status == access.Approved && !req.metadata && revision != req.revision {
		s.batchMu.Unlock()
		s.Log("パッケージ一覧が更新されたので、内容を確認して再承認してください")
		return false
	}
	s.batchPending = append(s.batchPending[:idx], s.batchPending[idx+1:]...)
	req.status = status
	req.approved = status == access.Approved
	if req.approved && kind == access.Session {
		req.kind = access.Session
	}
	s.batchMu.Unlock()
	s.clearNotifyApproval("batchrequest", id)
	close(req.done)
	s.broadcast(Msg{Type: "batchsettled", ID: id, Status: status, Kind: req.kind})
	return true
}

func (s *Server) batchRequestMsg(r *batchRequest) Msg {
	deadline := r.created.Add(s.decisionTimeout)
	return Msg{
		Type:           "batchrequest",
		ID:             r.id,
		BatchEcosystem: r.info.Ecosystem,
		BatchItems:     r.info.Items,
		BatchMetadata:  r.metadata,
		BatchRevision:  r.revision,
		Deadline:       deadline.Format("15:04:05"),
		DeadlineUnix:   deadline.Unix(),
	}
}

// watch は新しい申請を UI に送り、決着した申請 (時間切れを含む) を知らせる。
func (s *Server) watch() {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-s.m.Notify:
		case <-tick.C:
		case <-s.Quit:
			return
		}
		pending := map[int]bool{}
		for _, r := range s.m.Pending() {
			pending[r.ID] = true
			s.mu.Lock()
			isNew := !s.shown[r.ID]
			s.shown[r.ID] = true
			s.mu.Unlock()
			if isNew {
				s.notifyApproval("request", r.ID)
				s.broadcast(s.requestMsg(r))
			}
		}
		s.mu.Lock()
		var settled []int
		for id := range s.shown {
			if !pending[id] {
				settled = append(settled, id)
				delete(s.shown, id)
			}
		}
		s.mu.Unlock()
		for _, id := range settled {
			s.clearNotifyApproval("request", id)
			msg := Msg{Type: "settled", ID: id}
			if res, ok := s.m.Settled(id); ok {
				msg.Status, msg.Kind, msg.Question = res.Status, res.Kind, res.Question
			}
			s.broadcast(msg)
		}

		pendingRelax := map[int]bool{}
		for _, r := range s.m.PendingRelaxations() {
			pendingRelax[r.ID] = true
			s.mu.Lock()
			isNew := !s.shownRelax[r.ID]
			s.shownRelax[r.ID] = true
			s.mu.Unlock()
			if isNew {
				s.notifyApproval("relaxrequest", r.ID)
				s.broadcast(s.relaxRequestMsg(r))
			}
		}
		s.mu.Lock()
		var settledRelax []int
		for id := range s.shownRelax {
			if !pendingRelax[id] {
				settledRelax = append(settledRelax, id)
				delete(s.shownRelax, id)
			}
		}
		s.mu.Unlock()
		for _, id := range settledRelax {
			s.clearNotifyApproval("relaxrequest", id)
			msg := Msg{Type: "relaxsettled", ID: id}
			if res, ok := s.m.SettledRelaxation(id); ok {
				msg.Status, msg.Kind, msg.Question = res.Status, res.Kind, res.Question
			}
			s.broadcast(msg)
		}
	}
}
