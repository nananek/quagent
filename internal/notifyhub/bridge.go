package notifyhub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/randutil"
)

const (
	bridgeMaxStates = 128
)

// BridgeConfig は run 側の Discord 承認クライアントの設定。
type BridgeConfig struct {
	// Socket は discord-hub の Unix domain socket。
	Socket string
	// SessionID / Secret は run ごとに発行する認証情報。空なら自動生成する。
	SessionID string
	Secret    string
	// Repo はこの run が開いているリポジトリの表示名 (origin の URL など)。
	// 承認カードの冒頭に出す任意項目で、空でも登録できる。
	Repo string
	// ReconnectMin / ReconnectMax は再接続の待ち時間。
	ReconnectMin time.Duration
	ReconnectMax time.Duration
}

// DecisionApplier は Discord からの判断を受け取る側。console.Server が
// 実装し、hub の MCP 中継のようにコンソールを持たない送り手も使える。
type DecisionApplier interface {
	ApplyDecision(console.Msg) (bool, error)
}

// Bridge は承認の申請を discord-hub へ送り、hub からの判断を
// DecisionApplier へ渡す。Bot トークンも Gateway も持たない。
type Bridge struct {
	socket    string
	sessionID string
	secret    string
	repo      string
	srv       DecisionApplier
	logf      func(string)
	recMin    time.Duration
	recMax    time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once
	wg     sync.WaitGroup

	mu        sync.Mutex
	states    map[string]*approvalState
	updateSeq uint64
	wake      chan struct{}
}

type approvalState struct {
	key       string
	kind      string
	id        int
	msg       console.Msg
	settled   bool
	settleMsg console.Msg

	requestID string

	dirty          bool
	inflight       bool
	inflightSeq    uint64
	inflightChange uint64
	changeSeq      uint64
}

// StartBridge は discord-hub への接続ループを開始し、返した Bridge を
// console.Server.SetApprovalObserver に設定する。hub が居なくても Gateway への
// フォールバックはせず、再接続を試み続ける。
func StartBridge(cfg BridgeConfig, srv DecisionApplier, logf func(string)) *Bridge {
	if logf == nil {
		logf = func(string) {}
	}
	sessionID := strings.TrimSpace(cfg.SessionID)
	if sessionID == "" {
		sessionID = randutil.RandomHex(16)
	}
	secret := cfg.Secret
	if secret == "" {
		secret = randutil.RandomHex(32)
	}
	recMin := cfg.ReconnectMin
	if recMin <= 0 {
		recMin = 300 * time.Millisecond
	}
	recMax := cfg.ReconnectMax
	if recMax < recMin {
		recMax = 10 * time.Second
		if recMax < recMin {
			recMax = recMin
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &Bridge{
		socket: strings.TrimSpace(cfg.Socket), sessionID: sessionID, secret: secret,
		repo: strings.TrimSpace(cfg.Repo),
		srv:  srv, logf: logf, recMin: recMin, recMax: recMax,
		ctx: ctx, cancel: cancel,
		states: map[string]*approvalState{},
		wake:   make(chan struct{}, 1),
	}
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.run(ctx)
	}()
	return b
}

// SessionID はこの run に割り当てたセッション ID を返す。
func (b *Bridge) SessionID() string { return b.sessionID }

// Close は接続ループを止めて待つ。
func (b *Bridge) Close() {
	if b == nil {
		return
	}
	b.once.Do(func() {
		b.cancel()
		b.wg.Wait()
	})
}

func (b *Bridge) signal() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

func pendingKey(kind string, id int) string {
	return kind + ":" + strconv.Itoa(id)
}

func pendingKindFromSettled(t string) string {
	switch t {
	case "settled":
		return "request"
	case "clipsettled":
		return "clip"
	case "prsettled":
		return "prrequest"
	case "relaxsettled":
		return "relaxrequest"
	case "dockersettled":
		return "dockerrequest"
	case "batchsettled":
		return "batchrequest"
	case "mcplaunchsettled":
		return "mcplaunch"
	case "mcpterminatesettled":
		return "mcpterminate"
	case "noticesettled":
		return "notice"
	}
	return ""
}

// Observe は console.ApprovalObserver の実装。呼び出し元 (console の broadcast) を
// 止めないよう、状態を更新して接続ループに合図するだけ。
func (b *Bridge) Observe(msg console.Msg) {
	select {
	case <-b.ctx.Done():
		return
	default:
	}
	if kind := pendingKindFromSettled(msg.Type); kind != "" {
		b.observeSettled(kind, msg)
		return
	}
	switch msg.Type {
	case "request", "relaxrequest", "clip", "prrequest", "dockerrequest", "batchrequest", "mcplaunch", "mcpterminate":
		b.observePending(msg)
	}
}

// Notify は承認を求めない一方向の通知を discord-hub へ送る。key は同じ通知の
// 更新・決着で共通に使う (run 内で一意)。msg.Type は "notice" を渡す。
func (b *Bridge) Notify(key string, msg console.Msg) {
	if b == nil {
		return
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	select {
	case <-b.ctx.Done():
		return
	default:
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if st := b.states[key]; st != nil {
		if st.settled {
			return
		}
		if !reflect.DeepEqual(st.msg, msg) {
			st.msg = msg
			st.changeSeq++
			st.dirty = true
			b.signal()
		}
		return
	}
	pendingCount := 0
	for _, st := range b.states {
		if !st.settled {
			pendingCount++
		}
	}
	if pendingCount >= bridgeMaxStates {
		b.logf("Discord 通知の同時待ちが上限に達したので送らない: " + key)
		return
	}
	b.states[key] = &approvalState{
		key: key, kind: "notice", msg: msg,
		dirty: true, changeSeq: 1,
	}
	b.signal()
}

// NotifySettled は Notify で送った通知を決着・更新する。既に決着済みなら
// 最新の結果で上書きする (discord-hub が編集できるあいだは反映させる)。
func (b *Bridge) NotifySettled(key string, settle console.Msg) {
	if b == nil {
		return
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	select {
	case <-b.ctx.Done():
		return
	default:
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.states[key]
	if st == nil {
		return
	}
	if st.settled && reflect.DeepEqual(st.settleMsg, settle) {
		return
	}
	st.settled = true
	st.settleMsg = settle
	st.changeSeq++
	st.dirty = true
	b.signal()
}

func (b *Bridge) observePending(msg console.Msg) {
	key := pendingKey(msg.Type, msg.ID)
	b.mu.Lock()
	defer b.mu.Unlock()
	if st := b.states[key]; st != nil {
		if st.settled {
			return
		}
		if !reflect.DeepEqual(st.msg, msg) {
			st.msg = msg
			st.changeSeq++
			st.dirty = true
			b.signal()
		}
		return
	}
	pendingCount := 0
	for _, st := range b.states {
		if !st.settled {
			pendingCount++
		}
	}
	if pendingCount >= bridgeMaxStates {
		b.logf("Discord 承認の同時待ちが上限に達したので送らない: " + key)
		return
	}
	st := &approvalState{
		key: key, kind: msg.Type, id: msg.ID, msg: msg,
		dirty: true, changeSeq: 1,
	}
	b.states[key] = st
	b.signal()
}

func (b *Bridge) observeSettled(kind string, msg console.Msg) {
	key := pendingKey(kind, msg.ID)
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.states[key]
	if st == nil {
		return
	}
	if st.settled && reflect.DeepEqual(st.settleMsg, msg) {
		return
	}
	st.settled = true
	st.settleMsg = msg
	st.changeSeq++
	st.dirty = true
	b.signal()
}

func (b *Bridge) run(ctx context.Context) {
	backoff := b.recMin
	lastErr := ""
	for {
		if ctx.Err() != nil {
			return
		}
		conn, dec, err := b.connect(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if s := err.Error(); s != lastErr {
				b.logf("Discord hub に接続できない: " + s)
				lastErr = s
			}
			if !bridgeSleep(ctx, backoff) {
				return
			}
			backoff *= 2
			if backoff > b.recMax {
				backoff = b.recMax
			}
			continue
		}
		backoff = b.recMin
		lastErr = ""
		b.serveConn(ctx, conn, dec)
		if ctx.Err() != nil {
			return
		}
		if !bridgeSleep(ctx, b.recMin) {
			return
		}
	}
}

func bridgeSleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (b *Bridge) connect(ctx context.Context) (net.Conn, *json.Decoder, error) {
	if b.socket == "" {
		return nil, nil, errors.New("discord-hub の socket パスが空")
	}
	dialer := net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", b.socket)
	if err != nil {
		return nil, nil, err
	}
	dec := json.NewDecoder(conn)
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := writeClientMessage(conn, clientMessage{
		Type: "register", SessionID: b.sessionID, Secret: b.secret, Repo: b.repo,
	}); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	var reply serverMessage
	if err := dec.Decode(&reply); err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("discord-hub の応答を読めない: %w", err)
	}
	_ = conn.SetDeadline(time.Time{})
	if reply.Type != "registered" {
		_ = conn.Close()
		if reply.Error != "" {
			return nil, nil, errors.New(reply.Error)
		}
		return nil, nil, errors.New("discord-hub が登録を拒否した")
	}
	// 接続し直したら保留中の状態をすべて送り直す。
	b.mu.Lock()
	for _, st := range b.states {
		st.inflight = false
		st.dirty = true
	}
	b.mu.Unlock()
	b.signal()
	return conn, dec, nil
}

func writeClientMessage(conn net.Conn, msg clientMessage) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err = conn.Write(data)
	return err
}

func (b *Bridge) serveConn(ctx context.Context, conn net.Conn, dec *json.Decoder) {
	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer conn.Close()

	incoming := make(chan serverMessage, 64)
	readErr := make(chan error, 1)
	go func() {
		for {
			var m serverMessage
			if err := dec.Decode(&m); err != nil {
				select {
				case readErr <- err:
				default:
				}
				return
			}
			select {
			case incoming <- m:
			case <-connCtx.Done():
				return
			}
		}
	}()

	for {
		if connCtx.Err() != nil {
			return
		}
		if update, ok := b.nextUpdate(); ok {
			if err := writeClientMessage(conn, update); err != nil {
				return
			}
			continue
		}
		select {
		case <-connCtx.Done():
			return
		case <-readErr:
			return
		case m := <-incoming:
			if err := b.handleServerMessage(connCtx, conn, m); err != nil {
				return
			}
		case <-b.wake:
		}
	}
}

func (b *Bridge) nextUpdate() (clientMessage, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, st := range b.states {
		if !st.dirty || st.inflight {
			continue
		}
		b.updateSeq++
		st.inflight = true
		st.inflightSeq = b.updateSeq
		st.inflightChange = st.changeSeq
		msg := st.msg
		update := clientMessage{
			Type: "update", Key: st.key, Msg: &msg,
			Settled: st.settled, UpdateSeq: b.updateSeq,
		}
		if st.settled {
			settle := st.settleMsg
			update.SettleMsg = &settle
		}
		return update, true
	}
	return clientMessage{}, false
}

func (b *Bridge) handleServerMessage(ctx context.Context, conn net.Conn, m serverMessage) error {
	switch m.Type {
	case "request_ack":
		b.handleAck(m)
	case "decision":
		return b.handleDecision(ctx, conn, m)
	case "error":
		b.logf("Discord hub がエラーを返した: " + m.Error)
	}
	return nil
}

func (b *Bridge) handleAck(m serverMessage) {
	b.mu.Lock()
	st := b.states[m.Key]
	resend := false
	if st != nil && st.inflight && (m.UpdateSeq == 0 || st.inflightSeq == m.UpdateSeq) {
		st.inflight = false
		if m.RequestID != "" {
			st.requestID = m.RequestID
		}
		if st.inflightChange == st.changeSeq {
			st.dirty = false
			if st.settled {
				delete(b.states, st.key)
			}
		} else {
			st.dirty = true
			resend = true
		}
	}
	b.mu.Unlock()
	if resend {
		b.signal()
	}
}

func (b *Bridge) handleDecision(ctx context.Context, conn net.Conn, m serverMessage) error {
	if m.SessionID != "" && m.SessionID != b.sessionID {
		return nil
	}
	if m.Decision == nil {
		return nil
	}
	b.mu.Lock()
	st := b.states[m.Key]
	apply := false
	if st != nil {
		if st.requestID != "" && m.RequestID != "" && st.requestID != m.RequestID {
			b.mu.Unlock()
			return nil
		}
		if m.RequestID != "" {
			st.requestID = m.RequestID
		}
		apply = true
	}
	b.mu.Unlock()
	if apply {
		applied, err := b.srv.ApplyDecision(*m.Decision)
		if err != nil {
			b.logf("Discord の判断を反映できない: " + err.Error())
		} else if !applied {
			// コンソール側が先に決着した場合など。コンソールの結果を正とする。
			_ = ctx
		}
	}
	if m.Seq != 0 {
		if err := writeClientMessage(conn, clientMessage{Type: "ack", AckSeq: m.Seq}); err != nil {
			return err
		}
	}
	return nil
}
