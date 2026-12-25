// Package notifyhub は Discord Bot のトークンと Gateway 接続を 1 つだけ持つ
// ホスト側の常駐プロセス (discord-hub) と、run 側から Unix domain socket で
// 承認依頼を送るクライアントを実装する。
//
// run プロセスと VM は Gateway へ直接接続せず、Bot トークンも読まない。hub が
// 投稿・ボタン応答・メッセージ編集・質問モーダルを完結させ、確定した判断だけを
// 元のセッションへ配信する。
package notifyhub

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/atomicfile"
	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/notify"
)

const (
	stateVersion     = 1
	maxHubSessions   = 256
	maxHubRequests   = 2048
	maxSessionRepo   = 500
	hubMaxAttempts   = 3
	hubHTTPTimeout   = 11 * time.Second
	hubAuthTimeout   = 10 * time.Second
	hubWriteTimeout  = 5 * time.Second
	hubConnectCheck  = 200 * time.Millisecond
	hubHeartbeatTick = time.Second
)

// Config は discord-hub サーバーの設定。
type Config struct {
	// Socket は run からの登録・承認依頼を待ち受ける Unix domain socket。
	Socket string
	// StateFile は再起動時に未確定リクエストを失敗として通知するための状態保存先。
	// 空なら Socket + ".state"。
	StateFile string
	// Bot は hub が保有する唯一の Discord Bot クライアント。
	Bot    *notify.Bot
	Logger func(string)
	Now    func() time.Time
	// RequestTimeout はリクエスト表に記録する期限 (既定: access.DecisionTimeout)。
	RequestTimeout time.Duration
	// SplitLongCards は本文が 1 通の embed に収まらないとき、省略せずに
	// 続きのメッセージへ分割して投稿する。既定 (false) は分割せず、省略
	// 記号と閉じフェンスで省略したことを明示する。
	SplitLongCards bool
}

// Server は Discord Bot 集約 hub 本体。
type Server struct {
	socket     string
	statePath  string
	bot        *notify.Bot
	logf       func(string)
	now        func() time.Time
	requestTTL time.Duration
	splitCards bool

	mu        sync.Mutex
	sessions  map[string]*sessionState
	requests  map[string]*requestRecord
	byKey     map[string]string // sessionID\x00runKey -> requestID
	byMessage map[string]string // messageID -> requestID

	wake chan struct{}

	ctx       context.Context
	cancel    context.CancelFunc
	ln        net.Listener
	wg        sync.WaitGroup
	started   bool
	closed    chan struct{}
	once      sync.Once
	closeOnce sync.Once
}

// New は状態ファイルを読み込み、前回の hub 起動で未確定だったリクエストを
// 時間切れとして解決してセッションの配信キューへ積む。
func New(cfg Config) (*Server, error) {
	socket := strings.TrimSpace(cfg.Socket)
	if socket == "" {
		return nil, errors.New("discord-hub の socket パスが空")
	}
	if cfg.Bot == nil {
		return nil, errors.New("discord-hub の Bot クライアントが無い")
	}
	statePath := strings.TrimSpace(cfg.StateFile)
	if statePath == "" {
		statePath = socket + ".state"
	}
	logf := cfg.Logger
	if logf == nil {
		logf = func(string) {}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	ttl := cfg.RequestTimeout
	if ttl <= 0 {
		ttl = access.DecisionTimeout
	}
	s := &Server{
		socket: socket, statePath: statePath, bot: cfg.Bot,
		logf: logf, now: now, requestTTL: ttl, splitCards: cfg.SplitLongCards,
		sessions:  map[string]*sessionState{},
		requests:  map[string]*requestRecord{},
		byKey:     map[string]string{},
		byMessage: map[string]string{},
		wake:      make(chan struct{}, 1),
		closed:    make(chan struct{}),
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	if s.recoverPendingLocked() {
		s.saveLocked()
	}
	return s, nil
}

func (s *Server) load() error {
	b, err := os.ReadFile(s.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("discord-hub の状態ファイルを読めない (%s): %w", s.statePath, err)
	}
	var p persistedState
	if err := json.Unmarshal(b, &p); err != nil {
		return fmt.Errorf("discord-hub の状態ファイルが壊れている (%s): %w", s.statePath, err)
	}
	if p.Version != 0 && p.Version != stateVersion {
		return fmt.Errorf("discord-hub の状態ファイルの版が非対応 (%d)", p.Version)
	}
	if p.Sessions != nil {
		s.sessions = p.Sessions
	}
	if p.Requests != nil {
		s.requests = p.Requests
	}
	if p.ByKey != nil {
		s.byKey = p.ByKey
	}
	if p.ByMessage != nil {
		s.byMessage = p.ByMessage
	}
	for id, sess := range s.sessions {
		if sess == nil {
			delete(s.sessions, id)
			continue
		}
		if sess.ID == "" {
			sess.ID = id
		}
		sess.conn = nil
	}
	return nil
}

func (s *Server) saveLocked() {
	if s.statePath == "" {
		return
	}
	p := persistedState{
		Version:   stateVersion,
		Sessions:  s.sessions,
		Requests:  s.requests,
		ByKey:     s.byKey,
		ByMessage: s.byMessage,
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		s.logf("discord-hub の状態を JSON にできない: " + err.Error())
		return
	}
	err = atomicfile.WriteFile(s.statePath, b, 0o600, atomicfile.WriteOptions{
		DirPerm:     0o700,
		TempPattern: ".discord-hub-state-*",
	})
	if err == nil {
		return
	}
	var ae *atomicfile.Error
	if errors.As(err, &ae) {
		switch ae.Op {
		case atomicfile.OpMkdir:
			s.logf("discord-hub の状態ディレクトリを作れない: " + ae.Err.Error())
		case atomicfile.OpCreateTemp:
			s.logf("discord-hub の状態を書き出せない: " + ae.Err.Error())
		case atomicfile.OpChmod:
			s.logf("discord-hub の状態ファイルの権限を設定できない: " + ae.Err.Error())
		case atomicfile.OpWrite:
			s.logf("discord-hub の状態を書き込めない: " + ae.Err.Error())
		case atomicfile.OpSync:
			s.logf("discord-hub の状態を同期できない: " + ae.Err.Error())
		case atomicfile.OpClose:
			s.logf("discord-hub の状態ファイルを閉じられない: " + ae.Err.Error())
		case atomicfile.OpRename:
			s.logf("discord-hub の状態ファイルを置き換えられない: " + ae.Err.Error())
		}
		return
	}
	s.logf("discord-hub の状態を書き出せない: " + err.Error())
}

// recoverPendingLocked は前回のプロセスで未確定だったリクエストを失敗 (期限切れ)
// として確定し、元のセッションへ配信する結果を積む。
func (s *Server) recoverPendingLocked() bool {
	changed := false
	for _, rec := range s.requests {
		if rec == nil || rec.State != statePending {
			continue
		}
		apply, ok := applyMsgForKind(rec.Kind, rec.Msg.ID, access.TimedOut, "", "", rec.Revision)
		rec.State = stateResolved
		rec.ResolvedBy = "restart"
		if rec.Kind == "notice" {
			rec.SettleMsg = console.Msg{Type: "noticesettled", NoticeKind: rec.Msg.NoticeKind, NoticeStatus: "中断", Status: access.TimedOut}
		} else {
			rec.SettleMsg = console.Msg{Type: settledKind(rec.Kind), ID: rec.Msg.ID, Status: access.TimedOut}
		}
		rec.Decision = apply
		rec.dirty = rec.MessageID != ""
		rec.attempts = 0
		rec.retryAt = time.Time{}
		rec.gen++
		if ok {
			if sess := s.sessions[rec.SessionID]; sess != nil {
				s.enqueueResultLocked(sess, rec.ID, rec.Key, apply)
			}
		}
		changed = true
	}
	return changed
}

// Start は socket の待ち受け、ワーカー、Gateway 接続 (1 本だけ) を開始する。
// Gateway へ接続するのは hub だけであり、各 run は接続しない。
func (s *Server) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var startErr error
	s.once.Do(func() {
		s.ctx, s.cancel = context.WithCancel(ctx)
		if err := s.prepareSocket(); err != nil {
			startErr = err
			return
		}
		ln, err := net.Listen("unix", s.socket)
		if err != nil {
			startErr = fmt.Errorf("discord-hub の socket を待ち受けできない (%s): %w", s.socket, err)
			return
		}
		if err := os.Chmod(s.socket, 0o600); err != nil {
			_ = ln.Close()
			startErr = err
			return
		}
		s.ln = ln
		s.started = true
		s.wg.Add(3)
		go func() { defer s.wg.Done(); s.acceptLoop(ln) }()
		go func() { defer s.wg.Done(); s.workerLoop(s.ctx) }()
		go func() { defer s.wg.Done(); s.bot.RunGateway(s.ctx, s.handleInteraction, s.logf) }()
		go func() {
			select {
			case <-s.ctx.Done():
				s.Close()
			case <-s.closed:
			}
		}()
	})
	return startErr
}

func (s *Server) prepareSocket() error {
	dir := filepath.Dir(s.socket)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("discord-hub の socket ディレクトリを作れない: %w", err)
	}
	if c, err := net.DialTimeout("unix", s.socket, hubConnectCheck); err == nil {
		_ = c.Close()
		return fmt.Errorf("discord-hub は既に起動している (%s)", s.socket)
	}
	if err := os.Remove(s.socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("古い discord-hub の socket を消せない: %w", err)
	}
	return nil
}

// Socket は待ち受けている socket パスを返す。
func (s *Server) Socket() string { return s.socket }

// Close は待ち受け・Gateway・ワーカーを止める。未確定リクエストは状態ファイルに
// 残したままなので、次回起動時に失敗として通知される。
func (s *Server) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		if s.ln != nil {
			_ = s.ln.Close()
		}
		s.mu.Lock()
		for _, sess := range s.sessions {
			if sess.conn != nil {
				_ = sess.conn.Close()
			}
		}
		s.mu.Unlock()
		s.wg.Wait()
		if s.ln != nil {
			_ = os.Remove(s.socket)
		}
		close(s.closed)
	})
}

func (s *Server) acceptLoop(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.serveConn(c)
		}()
	}
}

func (s *Server) serveConn(c net.Conn) {
	defer c.Close()
	dec := json.NewDecoder(c)
	sess, err := s.authenticate(c, dec)
	if err != nil {
		_ = s.writeRaw(c, serverMessage{Type: "error", Error: err.Error()})
		return
	}
	defer func() {
		s.mu.Lock()
		if sess.conn == c {
			sess.conn = nil
		}
		s.mu.Unlock()
	}()
	if err := s.writeConn(sess, c, serverMessage{Type: "registered", SessionID: sess.ID}); err != nil {
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	if err := s.flushResults(sess, c); err != nil {
		return
	}
	for {
		var m clientMessage
		if err := dec.Decode(&m); err != nil {
			return
		}
		switch m.Type {
		case "update":
			s.handleUpdate(sess, c, m)
		case "ack":
			s.handleAck(sess, m.AckSeq)
		}
	}
}

func (s *Server) authenticate(c net.Conn, dec *json.Decoder) (*sessionState, error) {
	_ = c.SetReadDeadline(time.Now().Add(hubAuthTimeout))
	var m clientMessage
	if err := dec.Decode(&m); err != nil {
		return nil, errors.New("登録メッセージを読めない")
	}
	if m.Type != "register" {
		return nil, errors.New("最初は register が必要")
	}
	id := strings.TrimSpace(m.SessionID)
	secret := m.Secret
	if id == "" || len(id) > 128 || secret == "" || len(secret) > 256 {
		return nil, errors.New("セッション ID または登録シークレットが不正")
	}
	sum := sha256.Sum256([]byte(secret))
	hash := hex.EncodeToString(sum[:])
	repo := strings.TrimSpace(m.Repo)
	if repo != "" {
		repo = truncateRunesStrict(repo, maxSessionRepo)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[id]
	if sess != nil {
		if subtle.ConstantTimeCompare([]byte(sess.SecretHash), []byte(hash)) != 1 {
			s.logf("Discord hub のセッション認証に失敗した")
			return nil, errors.New("認証に失敗した")
		}
		if sess.conn != nil {
			_ = sess.conn.Close()
		}
		if repo != "" && sess.Repo != repo {
			sess.Repo = repo
			s.saveLocked()
		}
	} else {
		if len(s.sessions) >= maxHubSessions {
			return nil, errors.New("セッション数が上限に達した")
		}
		sess = &sessionState{ID: id, SecretHash: hash, Repo: repo}
		s.sessions[id] = sess
		s.saveLocked()
	}
	sess.conn = c
	return sess, nil
}

func (s *Server) writeRaw(c net.Conn, msg serverMessage) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	_ = c.SetWriteDeadline(time.Now().Add(hubWriteTimeout))
	_, err = c.Write(b)
	if err != nil {
		_ = c.Close()
	}
	return err
}

func (s *Server) writeConn(sess *sessionState, c net.Conn, msg serverMessage) error {
	if sess == nil || c == nil {
		return errors.New("接続が無い")
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	sess.writeMu.Lock()
	defer sess.writeMu.Unlock()
	_ = c.SetWriteDeadline(time.Now().Add(hubWriteTimeout))
	_, err = c.Write(b)
	if err != nil {
		_ = c.Close()
	}
	return err
}

func (s *Server) flushResults(sess *sessionState, c net.Conn) error {
	s.mu.Lock()
	results := append([]storedResult(nil), sess.Results...)
	s.mu.Unlock()
	for _, r := range results {
		dec := r.Decision
		if err := s.writeConn(sess, c, serverMessage{
			Type: "decision", SessionID: sess.ID, Seq: r.Seq,
			RequestID: r.RequestID, Key: r.Key, Decision: &dec,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) deliverResult(sessID string, seq uint64) {
	s.mu.Lock()
	sess := s.sessions[sessID]
	var conn net.Conn
	var result *storedResult
	if sess != nil {
		conn = sess.conn
		for i := range sess.Results {
			if sess.Results[i].Seq == seq {
				r := sess.Results[i]
				result = &r
				break
			}
		}
	}
	s.mu.Unlock()
	if sess == nil || conn == nil || result == nil {
		return
	}
	dec := result.Decision
	_ = s.writeConn(sess, conn, serverMessage{
		Type: "decision", SessionID: sessID, Seq: result.Seq,
		RequestID: result.RequestID, Key: result.Key, Decision: &dec,
	})
}

func (s *Server) handleAck(sess *sessionState, seq uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(sess.Results) == 0 {
		return
	}
	kept := sess.Results[:0]
	changed := false
	for _, r := range sess.Results {
		if r.Seq <= seq {
			changed = true
			continue
		}
		kept = append(kept, r)
	}
	sess.Results = kept
	if changed {
		s.saveLocked()
	}
}

func sessionKey(sessionID, key string) string {
	return sessionID + "\x00" + key
}

func (s *Server) currentRequestLocked(sessionID, key string) *requestRecord {
	id := s.byKey[sessionKey(sessionID, key)]
	if id == "" {
		return nil
	}
	rec := s.requests[id]
	if rec == nil {
		delete(s.byKey, sessionKey(sessionID, key))
		return nil
	}
	return rec
}

func (s *Server) newRequestIDLocked() (string, error) {
	for i := 0; i < 8; i++ {
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		id := hex.EncodeToString(b[:])
		if _, exists := s.requests[id]; !exists {
			return id, nil
		}
	}
	return "", errors.New("リクエスト ID を生成できない")
}

func (s *Server) enqueueResultLocked(sess *sessionState, requestID, key string, decision console.Msg) storedResult {
	sess.NextSeq++
	r := storedResult{Seq: sess.NextSeq, RequestID: requestID, Key: key, Decision: decision}
	sess.Results = append(sess.Results, r)
	return r
}

func (s *Server) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Server) handleUpdate(sess *sessionState, c net.Conn, m clientMessage) {
	if strings.TrimSpace(m.Key) == "" {
		return
	}
	now := s.now()
	var ack serverMessage
	s.mu.Lock()
	if m.Settled {
		rec := s.currentRequestLocked(sess.ID, m.Key)
		settle := console.Msg{}
		if m.SettleMsg != nil {
			settle = *m.SettleMsg
		} else if m.Msg != nil {
			settle = *m.Msg
		}
		if rec == nil {
			ack = serverMessage{Type: "request_ack", Key: m.Key, UpdateSeq: m.UpdateSeq}
		} else if rec.ResolvedBy == "stale" {
			ack = serverMessage{Type: "request_ack", Key: m.Key, RequestID: rec.ID, State: rec.State, UpdateSeq: m.UpdateSeq}
		} else if rec.State == statePending {
			rec.State = stateResolved
			rec.ResolvedBy = "run"
			rec.SettleMsg = settle
			if m.Msg != nil {
				rec.Msg = *m.Msg
			}
			rec.dirty = true
			rec.attempts = 0
			rec.retryAt = time.Time{}
			rec.gen++
			s.saveLocked()
			s.signal()
			ack = serverMessage{Type: "request_ack", Key: m.Key, RequestID: rec.ID, State: rec.State, UpdateSeq: m.UpdateSeq}
		} else {
			changed := false
			if m.Msg != nil && !reflect.DeepEqual(rec.Msg, *m.Msg) {
				rec.Msg = *m.Msg
				changed = true
			}
			if !reflect.DeepEqual(rec.SettleMsg, settle) {
				rec.SettleMsg = settle
				changed = true
			}
			if changed {
				rec.dirty = true
				rec.attempts = 0
				rec.retryAt = time.Time{}
				rec.gen++
				s.saveLocked()
				s.signal()
			}
			ack = serverMessage{Type: "request_ack", Key: m.Key, RequestID: rec.ID, State: rec.State, UpdateSeq: m.UpdateSeq}
		}
	} else {
		if m.Msg == nil {
			s.mu.Unlock()
			return
		}
		msg := *m.Msg
		rec := s.currentRequestLocked(sess.ID, m.Key)
		if rec == nil {
			id, err := s.newRequestIDLocked()
			if err != nil {
				s.mu.Unlock()
				s.logf("Discord のリクエスト ID を生成できない: " + err.Error())
				return
			}
			rec = &requestRecord{
				ID: id, SessionID: sess.ID, Key: m.Key, Kind: msg.Type,
				State: statePending, Msg: msg, ChannelID: s.bot.ChannelID(),
				Deadline: now.Add(s.requestTTL), Revision: msg.BatchRevision,
				CreatedAt: now, dirty: true, gen: 1,
			}
			s.requests[id] = rec
			s.byKey[sessionKey(sess.ID, m.Key)] = id
			s.pruneRequestsLocked()
			s.saveLocked()
			s.signal()
			ack = serverMessage{Type: "request_ack", Key: m.Key, RequestID: rec.ID, State: rec.State, UpdateSeq: m.UpdateSeq}
		} else if rec.State == statePending {
			if rec.Kind == "batchrequest" && msg.BatchRevision != 0 && rec.Revision != 0 && msg.BatchRevision != rec.Revision {
				old := rec
				old.State = stateResolved
				old.ResolvedBy = "stale"
				old.dirty = false
				old.gen++
				id, err := s.newRequestIDLocked()
				if err != nil {
					s.mu.Unlock()
					s.logf("Discord のリクエスト ID を生成できない: " + err.Error())
					return
				}
				newRec := &requestRecord{
					ID: id, SessionID: sess.ID, Key: m.Key, Kind: msg.Type,
					State: statePending, Msg: msg, ChannelID: s.bot.ChannelID(),
					Deadline: old.Deadline, Revision: msg.BatchRevision,
					CreatedAt: now, MessageID: old.MessageID, dirty: true, gen: 1,
				}
				s.requests[id] = newRec
				s.byKey[sessionKey(sess.ID, m.Key)] = id
				if old.MessageID != "" {
					s.byMessage[old.MessageID] = id
				}
				rec = newRec
				s.saveLocked()
				s.signal()
				ack = serverMessage{Type: "request_ack", Key: m.Key, RequestID: rec.ID, State: rec.State, UpdateSeq: m.UpdateSeq}
			} else {
				changed := false
				if !reflect.DeepEqual(rec.Msg, msg) {
					rec.Msg = msg
					rec.Revision = msg.BatchRevision
					changed = true
				}
				if changed {
					rec.dirty = true
					rec.attempts = 0
					rec.retryAt = time.Time{}
					rec.gen++
					s.saveLocked()
					s.signal()
				}
				ack = serverMessage{Type: "request_ack", Key: m.Key, RequestID: rec.ID, State: rec.State, UpdateSeq: m.UpdateSeq}
			}
		} else {
			ack = serverMessage{Type: "request_ack", Key: m.Key, RequestID: rec.ID, State: rec.State, UpdateSeq: m.UpdateSeq}
		}
	}
	s.mu.Unlock()
	_ = s.writeConn(sess, c, ack)
}

func (s *Server) pruneRequestsLocked() {
	if len(s.requests) <= maxHubRequests {
		return
	}
	// 古い確定済みリクエストから落とす。不明な custom_id は「既に処理済み」に
	// なるため、確定済みの後着無効の意味は保たれる。
	var oldestID string
	var oldest time.Time
	for id, rec := range s.requests {
		if rec.State != stateResolved {
			continue
		}
		if oldestID == "" || rec.CreatedAt.Before(oldest) {
			oldestID, oldest = id, rec.CreatedAt
		}
	}
	if oldestID == "" {
		return
	}
	rec := s.requests[oldestID]
	delete(s.requests, oldestID)
	k := sessionKey(rec.SessionID, rec.Key)
	if s.byKey[k] == oldestID {
		delete(s.byKey, k)
	}
	if rec.MessageID != "" && s.byMessage[rec.MessageID] == oldestID {
		delete(s.byMessage, rec.MessageID)
	}
}

// ---- Discord interaction ----

func modalAnswer(in notify.Interaction) string {
	for _, row := range in.Data.Components {
		for _, c := range row.Components {
			if c.CustomID == "answer" && strings.TrimSpace(c.Value) != "" {
				return truncateRunesStrict(strings.TrimSpace(c.Value), maxModalAnswerRunes)
			}
		}
	}
	return ""
}

func (s *Server) handleInteraction(ctx context.Context, in notify.Interaction) {
	if in.Type != notify.InteractionTypeMessageComponent && in.Type != notify.InteractionTypeModalSubmit {
		return
	}
	if in.ChannelID != "" && s.bot.ChannelID() != "" && in.ChannelID != s.bot.ChannelID() {
		return
	}
	reqID, action, ok := parseCustomID(in.Data.CustomID)
	if !ok {
		return
	}
	if in.Message != nil && in.Message.ID != "" {
		s.mu.Lock()
		mapped := s.byMessage[in.Message.ID]
		_, known := s.requests[reqID]
		s.mu.Unlock()
		if mapped != "" && mapped != reqID {
			s.respondNotice(ctx, in, "既に処理済みです")
			return
		}
		if mapped == "" && !known {
			s.respondNotice(ctx, in, "既に処理済みです")
			return
		}
	}
	if in.Type == notify.InteractionTypeMessageComponent {
		switch action {
		case "a", "s", "w", "d":
			s.handleDecisionButton(ctx, in, reqID, action)
		case "q":
			s.handleQuestionButton(ctx, in, reqID)
		case "f":
			s.handleNoticeFormButton(ctx, in, reqID)
		case "v":
			s.handleNoticeSelect(ctx, in, reqID)
		}
		return
	}
	if action == "m" {
		s.mu.Lock()
		rec := s.requests[reqID]
		isNotice := rec != nil && rec.Kind == "notice"
		s.mu.Unlock()
		if isNotice {
			s.handleNoticeModalSubmit(ctx, in, reqID)
		} else {
			s.handleModalSubmit(ctx, in, reqID)
		}
	}
}

func (s *Server) handleDecisionButton(ctx context.Context, in notify.Interaction, reqID, action string) {
	s.mu.Lock()
	rec := s.requests[reqID]
	if rec == nil || rec.State != statePending {
		s.mu.Unlock()
		s.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	if s.now().After(rec.Deadline) {
		delivery, sessID, seq := s.expireLocked(rec)
		s.mu.Unlock()
		if delivery {
			s.deliverResult(sessID, seq)
		}
		s.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	apply, ok := decisionForButton(rec.Kind, rec.Msg.ID, action, rec.Revision)
	if !ok {
		s.mu.Unlock()
		s.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	rec.State = stateResolved
	rec.ResolvedBy = "hub"
	rec.Decision = apply
	settle := console.Msg{Type: settledKind(rec.Kind), ID: rec.Msg.ID, Status: apply.Status, Kind: apply.Kind, Question: apply.Question}
	rec.SettleMsg = settle
	rec.dirty = true
	rec.attempts = 0
	rec.retryAt = time.Time{}
	rec.gen++
	sessID, seq, delivery := s.enqueueLocked(rec.SessionID, rec.ID, rec.Key, apply)
	s.saveLocked()
	s.signal()
	s.mu.Unlock()
	if delivery {
		s.deliverResult(sessID, seq)
	}
	s.respond(ctx, in, map[string]any{"type": 6})
}

func (s *Server) handleQuestionButton(ctx context.Context, in notify.Interaction, reqID string) {
	s.mu.Lock()
	rec := s.requests[reqID]
	if rec == nil || rec.State != statePending {
		s.mu.Unlock()
		s.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	if s.now().After(rec.Deadline) {
		delivery, sessID, seq := s.expireLocked(rec)
		s.mu.Unlock()
		if delivery {
			s.deliverResult(sessID, seq)
		}
		s.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	if !supportsQuestion(rec.Kind) {
		s.mu.Unlock()
		s.respondNotice(ctx, in, "この承認には質問できません")
		return
	}
	s.mu.Unlock()
	s.respond(ctx, in, map[string]any{
		"type": 9,
		"data": map[string]any{
			"custom_id": customID(reqID, "m"),
			"title":     "質問を返す",
			"components": []any{map[string]any{
				"type": 1,
				"components": []any{map[string]any{
					"type":       4,
					"custom_id":  "answer",
					"label":      "エージェントへの質問",
					"style":      1,
					"required":   true,
					"max_length": maxModalAnswerRunes,
				}},
			}},
		},
	})
}

func (s *Server) handleModalSubmit(ctx context.Context, in notify.Interaction, reqID string) {
	answer := modalAnswer(in)
	if answer == "" {
		s.respondNotice(ctx, in, "回答が空です")
		return
	}
	s.mu.Lock()
	rec := s.requests[reqID]
	if rec == nil || rec.State != statePending {
		s.mu.Unlock()
		s.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	if s.now().After(rec.Deadline) {
		delivery, sessID, seq := s.expireLocked(rec)
		s.mu.Unlock()
		if delivery {
			s.deliverResult(sessID, seq)
		}
		s.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	apply, ok := decisionForQuestion(rec.Kind, rec.Msg.ID, answer)
	if !ok {
		s.mu.Unlock()
		s.respondNotice(ctx, in, "この承認には質問できません")
		return
	}
	rec.State = stateResolved
	rec.ResolvedBy = "hub"
	rec.Decision = apply
	rec.SettleMsg = console.Msg{Type: settledKind(rec.Kind), ID: rec.Msg.ID, Status: access.Question, Question: answer}
	rec.dirty = true
	rec.attempts = 0
	rec.retryAt = time.Time{}
	rec.gen++
	sessID, seq, delivery := s.enqueueLocked(rec.SessionID, rec.ID, rec.Key, apply)
	s.saveLocked()
	s.signal()
	s.mu.Unlock()
	if delivery {
		s.deliverResult(sessID, seq)
	}
	s.respondNotice(ctx, in, "質問を送信しました")
}

// expireLocked は期限切れの未確定リクエストを時間切れとして確定し、結果配信を
// 積む。呼び出し側で mu を解放してから deliverResult する。
func (s *Server) expireLocked(rec *requestRecord) (delivery bool, sessID string, seq uint64) {
	apply, ok := applyMsgForKind(rec.Kind, rec.Msg.ID, access.TimedOut, "", "", rec.Revision)
	rec.State = stateResolved
	rec.ResolvedBy = "timeout"
	if rec.Kind == "notice" {
		rec.SettleMsg = console.Msg{Type: "noticesettled", NoticeKind: rec.Msg.NoticeKind, NoticeStatus: "期限切れ", Status: access.TimedOut}
	} else {
		rec.SettleMsg = console.Msg{Type: settledKind(rec.Kind), ID: rec.Msg.ID, Status: access.TimedOut}
	}
	rec.Decision = apply
	rec.dirty = rec.MessageID != ""
	rec.attempts = 0
	rec.retryAt = time.Time{}
	rec.gen++
	if ok {
		if sess := s.sessions[rec.SessionID]; sess != nil {
			r := s.enqueueResultLocked(sess, rec.ID, rec.Key, apply)
			delivery, sessID, seq = true, rec.SessionID, r.Seq
		}
	}
	s.saveLocked()
	s.signal()
	return delivery, sessID, seq
}

func (s *Server) enqueueLocked(sessID, requestID, key string, apply console.Msg) (string, uint64, bool) {
	sess := s.sessions[sessID]
	if sess == nil {
		return "", 0, false
	}
	r := s.enqueueResultLocked(sess, requestID, key, apply)
	return sessID, r.Seq, true
}

func (s *Server) respond(ctx context.Context, in notify.Interaction, payload any) {
	rctx, cancel := context.WithTimeout(ctx, hubHTTPTimeout)
	defer cancel()
	if err := s.bot.InteractionCallback(rctx, in.ID, in.Token, payload); err != nil {
		s.logf("Discord の interaction 応答を送れない: " + err.Error())
	}
}

func (s *Server) respondNotice(ctx context.Context, in notify.Interaction, text string) {
	s.respond(ctx, in, map[string]any{
		"type": 4,
		"data": map[string]any{
			"content":          truncateRunesStrict(console.Sanitize(text), 1900),
			"flags":            64,
			"allowed_mentions": map[string]any{"parse": []any{}},
		},
	})
}

// ---- ワーカー ----

type workItem struct {
	recID        string
	action       string
	msg          console.Msg
	kind         string
	requestID    string
	settled      bool
	settleMsg    console.Msg
	messageID    string
	extraIDs     []string
	gen          uint64
	repo         string
	sessionID    string
	deadlineUnix int64
}

func (s *Server) workerLoop(ctx context.Context) {
	tick := time.NewTicker(hubHeartbeatTick)
	defer tick.Stop()
	for {
		s.expireDue()
		item, wait := s.nextWork()
		if item == nil {
			if wait <= 0 {
				select {
				case <-ctx.Done():
					return
				case <-s.wake:
					continue
				case <-tick.C:
					continue
				}
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-s.wake:
				timer.Stop()
			case <-timer.C:
			case <-tick.C:
				timer.Stop()
			}
			continue
		}
		s.runWork(ctx, item)
	}
}

func (s *Server) expireDue() {
	now := s.now()
	type delivery struct {
		sessID string
		seq    uint64
	}
	var deliveries []delivery
	s.mu.Lock()
	for _, rec := range s.requests {
		if rec.State != statePending || rec.Deadline.IsZero() || !now.After(rec.Deadline) {
			continue
		}
		if ok, sessID, seq := s.expireLocked(rec); ok {
			deliveries = append(deliveries, delivery{sessID, seq})
		}
	}
	s.mu.Unlock()
	for _, d := range deliveries {
		s.deliverResult(d.sessID, d.seq)
	}
}

func (s *Server) nextWork() (*workItem, time.Duration) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	var (
		item    *workItem
		minWait time.Duration
	)
	consider := func(d time.Duration) {
		if d < 0 {
			d = 0
		}
		if minWait == 0 || d < minWait {
			minWait = d
		}
	}
	for _, rec := range s.requests {
		if rec.State == statePending && !rec.Deadline.IsZero() {
			consider(rec.Deadline.Sub(now))
		}
		if rec.retryAt.After(now) {
			consider(rec.retryAt.Sub(now))
			continue
		}
		action := ""
		switch {
		case rec.MessageID == "" && rec.State == statePending:
			action = "post"
		case rec.MessageID == "" && rec.State == stateResolved && rec.ResolvedBy == "run":
			action = "post"
		case rec.MessageID != "" && rec.dirty && rec.ResolvedBy != "stale":
			action = "patch"
		}
		if action == "" {
			continue
		}
		item = &workItem{
			recID: rec.ID, action: action, msg: rec.Msg, kind: rec.Kind,
			requestID: rec.ID, settled: rec.State == stateResolved,
			settleMsg: rec.SettleMsg, messageID: rec.MessageID,
			extraIDs: append([]string(nil), rec.ExtraMessageIDs...), gen: rec.gen,
			repo: sessionRepoLocked(s, rec.SessionID), sessionID: rec.SessionID,
			deadlineUnix: cardDeadlineUnix(rec),
		}
		break
	}
	return item, minWait
}

// sessionRepoLocked はセッションに登録されたリポジトリを返す (s.mu 保持中)。
func sessionRepoLocked(s *Server, sessionID string) string {
	if sess := s.sessions[sessionID]; sess != nil {
		return sess.Repo
	}
	return ""
}

// cardDeadlineUnix はカードに出す期限の UNIX 秒を返す。run から届いた
// Msg の値を優先し、古い run や再起動で欠けている場合は hub が記録した
// Deadline (既存のデータ) を期限の算出元にする。
func cardDeadlineUnix(rec *requestRecord) int64 {
	if rec.Msg.DeadlineUnix != 0 {
		return rec.Msg.DeadlineUnix
	}
	if !rec.Deadline.IsZero() {
		return rec.Deadline.Unix()
	}
	return 0
}

func (s *Server) runWork(ctx context.Context, item *workItem) {
	meta := approvalCardMeta{
		Repo: item.repo, SessionID: item.sessionID,
		DeadlineUnix: item.deadlineUnix, Settled: item.settled,
	}
	payloads := buildMessagePayloadsWithMeta(item.kind, item.msg, item.requestID,
		item.settled, item.settleMsg, meta, s.splitCards)
	callCtx, cancel := context.WithTimeout(ctx, hubHTTPTimeout)
	defer cancel()
	var err error
	messageID := item.messageID
	extraIDs := append([]string(nil), item.extraIDs...)
	if item.action == "post" {
		messageID, err = s.bot.CreateMessage(callCtx, payloads[0])
		if err == nil {
			// 本文が収まらないときの続きを順に投稿する。
			for i := 1; i < len(payloads); i++ {
				id, cerr := s.bot.CreateMessage(callCtx, payloads[i])
				if cerr != nil {
					err = cerr
					break
				}
				extraIDs = append(extraIDs, id)
			}
		}
	} else {
		err = s.bot.EditMessage(callCtx, item.messageID, payloads[0])
		if err == nil {
			err = s.reconcileExtras(callCtx, &extraIDs, payloads[1:])
		}
	}
	s.finishWork(item, messageID, extraIDs, err)
}

// reconcileExtras は本文を分割した続きのメッセージを、望ましい通数と内容へ
// 揃える。編集で足りない分は投稿し、余った分は削除する。
func (s *Server) reconcileExtras(ctx context.Context, ids *[]string, want []discordMessagePayload) error {
	for i := 0; i < len(want) || i < len(*ids); i++ {
		switch {
		case i < len(want) && i < len(*ids):
			if err := s.bot.EditMessage(ctx, (*ids)[i], want[i]); err != nil {
				return err
			}
		case i < len(want):
			id, err := s.bot.CreateMessage(ctx, want[i])
			if err != nil {
				return err
			}
			*ids = append(*ids, id)
		default:
			if err := s.bot.DeleteMessage(ctx, (*ids)[i]); err != nil {
				return err
			}
			*ids = (*ids)[:i]
		}
	}
	return nil
}

func (s *Server) finishWork(item *workItem, messageID string, extraIDs []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.requests[item.recID]
	if rec == nil {
		return
	}
	// 途中まで投稿できた分は失敗しても記録し、再試行で二重投稿しないようにする。
	rec.ExtraMessageIDs = extraIDs
	if err != nil {
		if item.action == "post" && messageID != "" && rec.MessageID == "" {
			rec.MessageID = messageID
			s.byMessage[messageID] = rec.ID
			// 続きが残っているので、再試行では編集として揃える。
			rec.dirty = true
		}
		rec.attempts++
		if rec.attempts < hubMaxAttempts {
			rec.retryAt = s.now().Add(time.Duration(rec.attempts) * 500 * time.Millisecond)
			s.saveLocked()
			s.signal()
			return
		}
		s.logf(fmt.Sprintf("Discord の承認メッセージを更新できない (%s): %v", rec.Key, err))
		if item.action == "post" && rec.MessageID == "" {
			delete(s.requests, rec.ID)
			k := sessionKey(rec.SessionID, rec.Key)
			if s.byKey[k] == rec.ID {
				delete(s.byKey, k)
			}
			if rec.MessageID != "" && s.byMessage[rec.MessageID] == rec.ID {
				delete(s.byMessage, rec.MessageID)
			}
			s.saveLocked()
			return
		}
		// 投稿済みの更新に失敗しても、次の更新 (決着など) はまた試せるようにする。
		rec.dirty = false
		rec.attempts = 0
		rec.retryAt = time.Time{}
		s.saveLocked()
		return
	}
	rec.attempts = 0
	rec.retryAt = time.Time{}
	if rec.ResolvedBy == "stale" {
		rec.dirty = false
		s.saveLocked()
		return
	}
	if item.action == "post" {
		if rec.MessageID == "" {
			rec.MessageID = messageID
			if messageID != "" {
				s.byMessage[messageID] = rec.ID
			}
		}
		// 投稿中に内容が変わっていたら、続けて最新状態を編集する。
		rec.dirty = rec.gen != item.gen
		s.saveLocked()
		return
	}
	rec.dirty = rec.gen != item.gen
	s.saveLocked()
}
