package notify

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
)

const (
	bridgeMaxStates     = 128
	bridgeMaxAttempts   = 3
	bridgeActionPost    = "post"
	bridgeActionPatch   = "patch"
	customIDPrefix      = "qg:"
	maxEmbedTitleRunes  = 250
	maxEmbedDescription = 3900
	maxModalAnswerRunes = 500
)

// Discord の埋め込み色。
const (
	colorPending = 0x3498db
	colorApprove = 0x2ecc71
	colorDeny    = 0xe74c3c
	colorAsk     = 0xf1c40f
	colorTimeout = 0x95a5a6
)

// discordMessagePayload は Bot が投稿・編集するメッセージ。
// components は空でも常に明示する (省略すると編集時にボタンが残る)。
type discordMessagePayload struct {
	Embeds          []approvalEmbed         `json:"embeds"`
	Components      []discordActionRow      `json:"components"`
	AllowedMentions *discordAllowedMentions `json:"allowed_mentions,omitempty"`
}

type approvalEmbed struct {
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	URL         string `json:"url,omitempty"`
	Color       int    `json:"color,omitempty"`
}

type discordActionRow struct {
	Type       int             `json:"type"`
	Components []discordButton `json:"components"`
}

type discordButton struct {
	Type     int    `json:"type"`
	Style    int    `json:"style"`
	Label    string `json:"label"`
	CustomID string `json:"custom_id,omitempty"`
	URL      string `json:"url,omitempty"`
}

type discordAllowedMentions struct {
	Parse []string `json:"parse"`
}

// Bridge は承認コンソールの申請を Discord Bot で投稿し、ボタン・モーダルの
// 判断をコンソール本体へ戻す。Bot が未設定なら作らない。
type Bridge struct {
	bot  *Bot
	srv  *console.Server
	logf func(string)

	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once
	wg     sync.WaitGroup

	mu      sync.Mutex
	states  map[string]*approvalState
	byNonce map[string]*approvalState
	wake    chan struct{}
}

type approvalState struct {
	key       string
	kind      string // console.Msg.Type: request / relaxrequest / ...
	id        int
	nonce     string
	revision  int
	msg       console.Msg
	settled   bool
	settleMsg console.Msg
	messageID string
	dirty     bool
	attempts  int
	retryAt   time.Time
}

type workItem struct {
	st        *approvalState
	action    string
	nonce     string
	msg       console.Msg
	settled   bool
	settleMsg console.Msg
	messageID string
	id        string
}

// StartBridge は Discord Bot の Gateway と承認投稿のワーカーを開始する。
// 返した Bridge を console.Server.SetApprovalObserver に設定する。
func StartBridge(bot *Bot, srv *console.Server, logf func(string)) *Bridge {
	if logf == nil {
		logf = func(string) {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &Bridge{
		bot: bot, srv: srv, logf: logf,
		ctx: ctx, cancel: cancel,
		states:  map[string]*approvalState{},
		byNonce: map[string]*approvalState{},
		wake:    make(chan struct{}, 1),
	}
	b.wg.Add(2)
	go func() {
		defer b.wg.Done()
		b.worker(ctx)
	}()
	go func() {
		defer b.wg.Done()
		bot.RunGateway(ctx, b.handleInteraction, logf)
	}()
	return b
}

// Close は Gateway とワーカーを止めて待つ。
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

func settledKind(t string) string {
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
	}
	return ""
}

// Observe は console.ApprovalObserver の実装。pending の投稿・更新と、
// 決着結果の編集をキューに積む。呼び出し元 (console の broadcast) を止めない。
func (b *Bridge) Observe(msg console.Msg) {
	select {
	case <-b.ctx.Done():
		return
	default:
	}
	if kind := settledKind(msg.Type); kind != "" {
		b.observeSettled(kind, msg)
		return
	}
	switch msg.Type {
	case "request", "relaxrequest", "clip", "prrequest", "dockerrequest", "batchrequest":
		b.observePending(msg)
	}
}

func (b *Bridge) observePending(msg console.Msg) {
	key := pendingKey(msg.Type, msg.ID)
	b.mu.Lock()
	defer b.mu.Unlock()
	if st := b.states[key]; st != nil {
		if st.settled {
			return
		}
		changed := false
		if msg.Type == "batchrequest" && msg.BatchRevision != st.revision {
			delete(b.byNonce, st.nonce)
			st.nonce = newNonce()
			b.byNonce[st.nonce] = st
			st.revision = msg.BatchRevision
			changed = true
		}
		if !reflect.DeepEqual(st.msg, msg) {
			st.msg = msg
			changed = true
		}
		if changed {
			st.dirty = true
			st.attempts = 0
			st.retryAt = time.Time{}
			b.signal()
		}
		return
	}
	if len(b.states) >= bridgeMaxStates {
		b.logf("Discord 承認の同時待ちが上限に達したので投稿しない: " + key)
		return
	}
	st := &approvalState{
		key: key, kind: msg.Type, id: msg.ID,
		nonce: newNonce(), revision: msg.BatchRevision,
		msg: msg, dirty: true,
	}
	b.states[key] = st
	b.byNonce[st.nonce] = st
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
	if st.settled && st.settleMsg.Status == msg.Status && st.settleMsg.Kind == msg.Kind &&
		st.settleMsg.Question == msg.Question && st.settleMsg.Text == msg.Text {
		return
	}
	st.settled = true
	st.settleMsg = msg
	if st.nonce != "" {
		delete(b.byNonce, st.nonce)
		st.nonce = ""
	}
	st.dirty = true
	st.attempts = 0
	st.retryAt = time.Time{}
	b.signal()
}

func (b *Bridge) worker(ctx context.Context) {
	for {
		item, wait := b.nextWork()
		if item == nil {
			if wait <= 0 {
				select {
				case <-ctx.Done():
					return
				case <-b.wake:
					continue
				}
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-b.wake:
				timer.Stop()
			case <-timer.C:
			}
			continue
		}
		b.runWork(ctx, item)
	}
}

func (b *Bridge) nextWork() (*workItem, time.Duration) {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	var (
		item    *workItem
		minWait time.Duration
	)
	for _, st := range b.states {
		if st.retryAt.After(now) {
			d := st.retryAt.Sub(now)
			if minWait == 0 || d < minWait {
				minWait = d
			}
			continue
		}
		action := ""
		switch {
		case st.messageID == "":
			action = bridgeActionPost
		case st.dirty:
			action = bridgeActionPatch
		}
		if action == "" {
			continue
		}
		item = &workItem{
			st: st, action: action, nonce: st.nonce, msg: st.msg,
			settled: st.settled, settleMsg: st.settleMsg, messageID: st.messageID,
			id: st.key,
		}
		break
	}
	return item, minWait
}

func (b *Bridge) runWork(ctx context.Context, item *workItem) {
	payload := buildMessagePayload(item)
	callCtx, cancel := context.WithTimeout(ctx, botHTTPTimeout+time.Second)
	defer cancel()
	var err error
	messageID := item.messageID
	if item.action == bridgeActionPost {
		messageID, err = b.bot.CreateMessage(callCtx, payload)
	} else {
		err = b.bot.EditMessage(callCtx, item.messageID, payload)
	}
	b.finishWork(item, messageID, err)
}

func (b *Bridge) finishWork(item *workItem, messageID string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.states[item.st.key]
	if st != item.st {
		return
	}
	if err != nil {
		st.attempts++
		if st.attempts >= bridgeMaxAttempts {
			b.logf(fmt.Sprintf("Discord の承認メッセージを更新できない (%s): %v", st.key, err))
			if st.messageID == "" || st.settled {
				delete(b.byNonce, st.nonce)
				delete(b.states, st.key)
			} else {
				// 投稿済みの更新に失敗しても、決着時の編集はまた試せるようにする。
				st.dirty = false
				st.attempts = 0
			}
			return
		}
		st.retryAt = time.Now().Add(time.Duration(st.attempts) * 500 * time.Millisecond)
		b.signal()
		return
	}
	st.attempts = 0
	st.retryAt = time.Time{}
	if item.action == bridgeActionPost {
		st.messageID = messageID
		if st.settled && item.settled && st.nonce == item.nonce &&
			reflect.DeepEqual(st.settleMsg, item.settleMsg) {
			// 決着済みの内容で投稿できたので、これ以上編集することはない。
			delete(b.states, st.key)
			return
		}
		if st.nonce == item.nonce && !st.settled && reflect.DeepEqual(st.msg, item.msg) {
			st.dirty = false
		} else {
			st.dirty = true
		}
		return
	}
	if st.settled && item.settled && st.nonce == item.nonce &&
		reflect.DeepEqual(st.settleMsg, item.settleMsg) {
		// 結果を反映できたので状態を消す (遅れて届いた操作は既に決着済みになる)。
		delete(b.states, st.key)
		return
	}
	if !st.settled && st.nonce == item.nonce && reflect.DeepEqual(st.msg, item.msg) {
		st.dirty = false
	}
}

func buildMessagePayload(item *workItem) discordMessagePayload {
	title := approvalTitle(item.msg.Type)
	color := colorPending
	body := console.Sanitize(renderApprovalBody(item.msg))
	var components []discordActionRow
	if item.settled {
		components = []discordActionRow{}
		result, c := settledResult(item.msg.Type, item.settleMsg)
		suffix := "\n\n**結果:** " + console.Sanitize(result)
		// 結果が本文の切り詰めで消えないよう、本文側を先に収める。
		maxBase := maxEmbedDescription - utf8.RuneCountInString(suffix)
		if maxBase < 1 {
			maxBase = 1
		}
		body = strings.TrimRight(truncateRunesStrict(body, maxBase), "\n")
		body = truncateRunesStrict(body+suffix, maxEmbedDescription)
		color = c
	} else {
		components = buildButtons(item.msg.Type, item.nonce)
		body = truncateRunesStrict(body, maxEmbedDescription)
	}
	return discordMessagePayload{
		Embeds: []approvalEmbed{{
			Title:       truncateRunesStrict(title, maxEmbedTitleRunes),
			Description: body,
			Color:       color,
		}},
		Components:      components,
		AllowedMentions: &discordAllowedMentions{Parse: []string{}},
	}
}

// truncateRunesStrict は s を最大 n ルーンに収める (省略記号を含めて n 以内)。
func truncateRunesStrict(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	if n == 1 {
		return string(r[:1])
	}
	return string(r[:n-1]) + "…"
}

func approvalTitle(kind string) string {
	switch kind {
	case "request":
		return "quagent: 接続先の申請"
	case "relaxrequest":
		return "quagent: ヘッダ緩和の申請"
	case "prrequest":
		return "quagent: PR 作成の承認"
	case "dockerrequest":
		return "quagent: Docker イメージの取得"
	case "batchrequest":
		return "quagent: パッケージ取得の承認"
	case "clip":
		return "quagent: クリップボードへの書き込み"
	default:
		return "quagent: 承認"
	}
}

func renderApprovalBody(m console.Msg) string {
	var b strings.Builder
	switch m.Type {
	case "request":
		fmt.Fprintf(&b, "ドメイン: %s\n理由: %s\n期限: %s", strings.Join(m.Domains, ", "), m.Reason, m.Deadline)
	case "relaxrequest":
		fmt.Fprintf(&b, "ホスト: %s\n", m.RelaxHost)
		if len(m.RelaxHeaders) > 0 {
			fmt.Fprintf(&b, "ヘッダ: %s\n", strings.Join(m.RelaxHeaders, ", "))
		}
		if len(m.RelaxMethods) > 0 {
			fmt.Fprintf(&b, "メソッド: %s\n", strings.Join(m.RelaxMethods, ", "))
		}
		if m.AllowBody {
			b.WriteString("リクエスト本文: 許可\n")
		}
		fmt.Fprintf(&b, "理由: %s\n期限: %s", m.Reason, m.Deadline)
	case "prrequest":
		if m.Repo != "" {
			fmt.Fprintf(&b, "リポジトリ: %s\n", m.Repo)
		}
		fmt.Fprintf(&b, "ブランチ: %s → %s\nタイトル: %s", m.Branch, m.Base, m.Title)
		if m.Draft != nil {
			if *m.Draft {
				b.WriteString("\nドラフトとして作成・維持")
			} else {
				b.WriteString("\nドラフトを解除")
			}
		}
		if strings.TrimSpace(m.Body) != "" {
			fmt.Fprintf(&b, "\n本文:\n%s", m.Body)
		}
		fmt.Fprintf(&b, "\n期限: %s", m.Deadline)
	case "dockerrequest":
		fmt.Fprintf(&b, "イメージ: %s/%s:%s\n期限: %s", m.DockerRegistry, m.DockerRepository, m.DockerReference, m.Deadline)
	case "batchrequest":
		if m.BatchMetadata {
			fmt.Fprintf(&b, "[%s] メタデータ参照\n期限: %s", m.BatchEcosystem, m.Deadline)
		} else {
			fmt.Fprintf(&b, "[%s] %d 件\n", m.BatchEcosystem, len(m.BatchItems))
			for _, it := range m.BatchItems {
				fmt.Fprintf(&b, "- %s %s %s\n", it.Ecosystem, it.Name, it.Version)
			}
			fmt.Fprintf(&b, "期限: %s", m.Deadline)
		}
	case "clip":
		fmt.Fprintf(&b, "サイズ: %d バイト\nプレビュー:\n%s", m.Size, m.Text)
	default:
		b.WriteString(m.Text)
	}
	return b.String()
}

func supportsQuestion(kind string) bool {
	return kind == "request" || kind == "relaxrequest"
}

func buildButtons(kind, nonce string) []discordActionRow {
	buttons := []discordButton{
		{Type: 2, Style: 3, Label: "承認", CustomID: customID(nonce, "a")},
		{Type: 2, Style: 4, Label: "拒否", CustomID: customID(nonce, "d")},
	}
	if supportsQuestion(kind) {
		buttons = append(buttons, discordButton{Type: 2, Style: 2, Label: "質問", CustomID: customID(nonce, "q")})
	}
	return []discordActionRow{{Type: 1, Components: buttons}}
}

func customID(nonce, action string) string {
	return customIDPrefix + nonce + ":" + action
}

func settledResult(kind string, m console.Msg) (string, int) {
	switch m.Status {
	case access.Approved:
		switch kind {
		case "request", "relaxrequest":
			return "承認 (" + kindLabel(m.Kind) + ")", colorApprove
		case "batchrequest":
			if m.Kind == access.Session {
				return "承認 (この run 中まとめて許可)", colorApprove
			}
			return "承認", colorApprove
		case "clip":
			if m.Text != "" {
				return m.Text, colorApprove
			}
			return "承認", colorApprove
		default:
			return "承認", colorApprove
		}
	case access.Question:
		if m.Question != "" {
			return "質問を返した: " + m.Question, colorAsk
		}
		return "質問を返した", colorAsk
	case access.TimedOut:
		return "時間切れ (拒否扱い)", colorTimeout
	case access.Denied:
		if kind == "clip" && m.Text != "" {
			return m.Text, colorDeny
		}
		return "拒否", colorDeny
	default:
		if m.Text != "" {
			return m.Text, colorDeny
		}
		return "決着", colorDeny
	}
}

func kindLabel(k access.Kind) string {
	switch k {
	case access.Once:
		return "今回のみ"
	case access.Session:
		return "このセッション"
	case access.Always:
		return "以後確認しない"
	default:
		return string(k)
	}
}

func newNonce() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return strconv.FormatInt(time.Now().UnixNano(), 16)
}

// handleInteraction は Gateway から届いた INTERACTION_CREATE を処理する。
func (b *Bridge) handleInteraction(ctx context.Context, in Interaction) {
	if in.Type != InteractionTypeMessageComponent && in.Type != InteractionTypeModalSubmit {
		return
	}
	if in.ChannelID != "" && b.bot.ChannelID() != "" && in.ChannelID != b.bot.ChannelID() {
		return
	}
	nonce, action, ok := parseCustomID(in.Data.CustomID)
	if !ok {
		return
	}
	if in.Type == InteractionTypeMessageComponent {
		switch action {
		case "a", "d":
			b.handleButton(ctx, in, nonce, action)
		case "q":
			b.handleQuestionButton(ctx, in, nonce)
		}
		return
	}
	if action == "m" {
		b.handleModalSubmit(ctx, in, nonce)
	}
}

func parseCustomID(id string) (nonce, action string, ok bool) {
	if !strings.HasPrefix(id, customIDPrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(id, customIDPrefix)
	parts := strings.Split(rest, ":")
	if len(parts) != 2 || parts[0] == "" || len(parts[1]) != 1 {
		return "", "", false
	}
	switch parts[1] {
	case "a", "d", "q", "m":
		return parts[0], parts[1], true
	default:
		return "", "", false
	}
}

func (b *Bridge) lookupPending(nonce string) (st *approvalState, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st = b.byNonce[nonce]
	if st == nil || st.settled || st.key == "" {
		return nil, false
	}
	return st, true
}

func (b *Bridge) respond(ctx context.Context, in Interaction, payload any) {
	rctx, cancel := context.WithTimeout(ctx, botHTTPTimeout+time.Second)
	defer cancel()
	if err := b.bot.InteractionCallback(rctx, in.ID, in.Token, payload); err != nil {
		b.logf("Discord の interaction 応答を送れない: " + err.Error())
	}
}

func (b *Bridge) respondNotice(ctx context.Context, in Interaction, text string) {
	b.respond(ctx, in, map[string]any{
		"type": 4,
		"data": map[string]any{
			"content":          truncateRunesStrict(console.Sanitize(text), 1900),
			"flags":            64,
			"allowed_mentions": map[string]any{"parse": []any{}},
		},
	})
}

func (b *Bridge) handleButton(ctx context.Context, in Interaction, nonce, action string) {
	st, ok := b.lookupPending(nonce)
	if !ok {
		b.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	b.mu.Lock()
	kind, id, revision := st.kind, st.id, st.revision
	metadata := st.msg.BatchMetadata
	b.mu.Unlock()

	var msg console.Msg
	approve := action == "a"
	switch kind {
	case "request":
		msg = console.Msg{Type: "decide", ID: id, Status: access.Denied}
		if approve {
			msg.Status, msg.Kind = access.Approved, access.Once
		}
	case "relaxrequest":
		msg = console.Msg{Type: "relaxdecide", ID: id, Status: access.Denied}
		if approve {
			msg.Status, msg.Kind = access.Approved, access.Once
		}
	case "prrequest":
		msg = console.Msg{Type: "prdecide", ID: id, Status: access.Denied}
		if approve {
			msg.Status = access.Approved
		}
	case "dockerrequest":
		msg = console.Msg{Type: "dockerdecide", ID: id, Status: access.Denied}
		if approve {
			msg.Status = access.Approved
		}
	case "clip":
		msg = console.Msg{Type: "clipdecide", ID: id, Status: access.Denied}
		if approve {
			msg.Status = access.Approved
		}
	case "batchrequest":
		msg = console.Msg{Type: "batchdecide", ID: id, Status: access.Denied, BatchRevision: revision}
		if approve {
			msg.Status, msg.Kind = access.Approved, access.Once
			if metadata {
				msg.Kind = access.Session
			}
		}
	default:
		b.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	applied, err := b.srv.ApplyDecision(msg)
	if err != nil || !applied {
		b.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	// 元メッセージの編集は Observer 経由で行う。ここでは interaction を
	// 遅延応答 (DEFERRED_UPDATE_MESSAGE) で受領だけ返す。
	b.respond(ctx, in, map[string]any{"type": 6})
}

func (b *Bridge) handleQuestionButton(ctx context.Context, in Interaction, nonce string) {
	st, ok := b.lookupPending(nonce)
	if !ok {
		b.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	b.mu.Lock()
	kind := st.kind
	b.mu.Unlock()
	if !supportsQuestion(kind) {
		b.respondNotice(ctx, in, "この承認には質問できません")
		return
	}
	b.respond(ctx, in, map[string]any{
		"type": 9,
		"data": map[string]any{
			"custom_id": customID(nonce, "m"),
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

func (b *Bridge) handleModalSubmit(ctx context.Context, in Interaction, nonce string) {
	st, ok := b.lookupPending(nonce)
	if !ok {
		b.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	b.mu.Lock()
	kind, id := st.kind, st.id
	b.mu.Unlock()
	if !supportsQuestion(kind) {
		b.respondNotice(ctx, in, "この承認には質問できません")
		return
	}
	answer := modalAnswer(in)
	if answer == "" {
		b.respondNotice(ctx, in, "回答が空です")
		return
	}
	var msg console.Msg
	switch kind {
	case "request":
		msg = console.Msg{Type: "decide", ID: id, Status: access.Question, Question: answer}
	case "relaxrequest":
		msg = console.Msg{Type: "relaxdecide", ID: id, Status: access.Question, Question: answer}
	default:
		b.respondNotice(ctx, in, "この承認には質問できません")
		return
	}
	applied, err := b.srv.ApplyDecision(msg)
	if err != nil || !applied {
		b.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	b.respondNotice(ctx, in, "質問を送信しました")
}

// modalAnswer はモーダルの text input (custom_id "answer") の値を取り出す。
// Discord は modal submit の入力を data.components の各 action row に返す。
func modalAnswer(in Interaction) string {
	for _, row := range in.Data.Components {
		for _, c := range row.Components {
			if c.CustomID == "answer" && strings.TrimSpace(c.Value) != "" {
				return truncateRunesStrict(strings.TrimSpace(c.Value), maxModalAnswerRunes)
			}
		}
	}
	return ""
}
