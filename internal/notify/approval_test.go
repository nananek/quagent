package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/headerpolicy"
	"github.com/nananek/quagent/internal/netns"
	"github.com/nananek/quagent/internal/ws"
)

type notifyTestApply struct{}

func (notifyTestApply) SetGrants([]netns.Grant) error                         { return nil }
func (notifyTestApply) SetRelaxations(map[string]headerpolicy.HostRule) error { return nil }

type fakeCallback struct {
	InteractionID string
	Auth          string
	Payload       map[string]any
}

type postedMessage struct {
	ID      string
	Payload discordMessagePayload
}

// fakeDiscord は Discord API v10 と Gateway のうち、quagent の Bot が使う範囲を
// 模倣するテスト用サーバー。
type fakeDiscord struct {
	t         *testing.T
	srv       *httptest.Server
	token     string
	channelID string

	mu        sync.Mutex
	seq       int64
	messages  map[string]discordMessagePayload
	created   []string
	edits     map[string][]discordMessagePayload
	callbacks []fakeCallback
	identify  map[string]any
	ready     bool
	gwConn    *ws.Conn
	errs      []string
}

func newFakeDiscord(t *testing.T, token, channelID string) *fakeDiscord {
	t.Helper()
	f := &fakeDiscord{
		t: t, token: token, channelID: channelID,
		messages: map[string]discordMessagePayload{},
		edits:    map[string][]discordMessagePayload{},
	}
	f.srv = httptest.NewServer(f)
	t.Cleanup(func() {
		f.srv.Close()
		f.mu.Lock()
		errs := append([]string(nil), f.errs...)
		f.mu.Unlock()
		for _, e := range errs {
			t.Errorf("fake Discord: %s", e)
		}
	})
	return f
}

func (f *fakeDiscord) recordErr(format string, args ...any) {
	f.mu.Lock()
	f.errs = append(f.errs, fmt.Sprintf(format, args...))
	f.mu.Unlock()
}

func (f *fakeDiscord) wsURL() string {
	return "ws" + strings.TrimPrefix(f.srv.URL, "http")
}

func (f *fakeDiscord) nextSeqLocked() int64 {
	f.seq++
	return f.seq
}

func (f *fakeDiscord) writeGateway(c *ws.Conn, ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.Write(ctx, ws.MessageText, b)
}

func (f *fakeDiscord) handleGateway(w http.ResponseWriter, r *http.Request) {
	c, err := ws.Accept(w, r)
	if err != nil {
		return
	}
	defer c.CloseNow()
	f.mu.Lock()
	f.gwConn = c
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		if f.gwConn == c {
			f.gwConn = nil
		}
		f.ready = false
		f.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := f.writeGateway(c, ctx, map[string]any{
		"op": 10,
		"d":  map[string]any{"heartbeat_interval": 45000},
	}); err != nil {
		return
	}
	for {
		_, data, err := c.Read(r.Context())
		if err != nil {
			return
		}
		var env struct {
			Op int             `json:"op"`
			D  json.RawMessage `json:"d"`
		}
		if err := json.Unmarshal(data, &env); err != nil {
			continue
		}
		switch env.Op {
		case 1: // Heartbeat
			_ = f.writeGateway(c, ctx, map[string]any{"op": 11, "d": nil})
		case 2: // Identify
			var d map[string]any
			if err := json.Unmarshal(env.D, &d); err != nil {
				f.recordErr("identify の JSON が壊れている: %v", err)
				return
			}
			f.mu.Lock()
			f.identify = d
			f.mu.Unlock()
			if got, _ := d["token"].(string); got != f.token {
				f.recordErr("identify の token が違う")
				return
			}
			f.mu.Lock()
			readySeq := f.nextSeqLocked()
			f.mu.Unlock()
			if err := f.writeGateway(c, ctx, map[string]any{
				"op": 0, "s": readySeq, "t": "READY",
				"d": map[string]any{
					"session_id":         "sess-1",
					"resume_gateway_url": f.wsURL() + "/gateway",
					"user":               map[string]any{"id": "bot-user", "username": "quagent"},
				},
			}); err != nil {
				return
			}
			f.mu.Lock()
			guildSeq := f.nextSeqLocked()
			f.mu.Unlock()
			if err := f.writeGateway(c, ctx, map[string]any{
				"op": 0, "s": guildSeq, "t": "GUILD_CREATE",
				"d": map[string]any{"id": "guild-1", "channels": []any{}},
			}); err != nil {
				return
			}
			f.mu.Lock()
			f.ready = true
			f.mu.Unlock()
		case 6: // Resume
			f.mu.Lock()
			seq := f.nextSeqLocked()
			f.mu.Unlock()
			_ = f.writeGateway(c, ctx, map[string]any{
				"op": 0, "s": seq, "t": "RESUMED", "d": map[string]any{},
			})
		}
	}
}

func (f *fakeDiscord) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeDiscord) requireAuth(w http.ResponseWriter, r *http.Request) bool {
	if got := r.Header.Get("Authorization"); got != "Bot "+f.token {
		f.recordErr("Authorization = %q", got)
		f.writeJSON(w, http.StatusUnauthorized, map[string]any{"message": "401: Unauthorized", "code": 0})
		return false
	}
	if got := r.Header.Get("User-Agent"); got != discordUserAgent {
		f.recordErr("User-Agent = %q, want %q", got, discordUserAgent)
	}
	return true
}

func (f *fakeDiscord) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/gateway" {
		f.handleGateway(w, r)
		return
	}
	const prefix = "/api/v10"
	if !strings.HasPrefix(r.URL.Path, prefix+"/") {
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, prefix)
	switch {
	case r.Method == http.MethodGet && rest == "/gateway/bot":
		if !f.requireAuth(w, r) {
			return
		}
		f.writeJSON(w, http.StatusOK, map[string]any{"url": f.wsURL() + "/gateway"})
	case r.Method == http.MethodPost && rest == "/channels/"+f.channelID+"/messages":
		if !f.requireAuth(w, r) {
			return
		}
		var p discordMessagePayload
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			f.recordErr("create message の JSON が壊れている: %v", err)
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		id := fmt.Sprintf("msg-%d", len(f.created)+1)
		f.created = append(f.created, id)
		f.messages[id] = p
		f.mu.Unlock()
		f.writeJSON(w, http.StatusOK, map[string]any{"id": id, "channel_id": f.channelID})
	case r.Method == http.MethodPatch && strings.HasPrefix(rest, "/channels/"+f.channelID+"/messages/"):
		if !f.requireAuth(w, r) {
			return
		}
		id := strings.TrimPrefix(rest, "/channels/"+f.channelID+"/messages/")
		var p discordMessagePayload
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			f.recordErr("edit message の JSON が壊れている: %v", err)
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.messages[id] = p
		f.edits[id] = append(f.edits[id], p)
		f.mu.Unlock()
		f.writeJSON(w, http.StatusOK, map[string]any{"id": id, "channel_id": f.channelID})
	case r.Method == http.MethodPost && strings.HasPrefix(rest, "/interactions/") && strings.HasSuffix(rest, "/callback"):
		parts := strings.Split(strings.Trim(rest, "/"), "/")
		if len(parts) != 4 || parts[0] != "interactions" || parts[3] != "callback" {
			http.NotFound(w, r)
			return
		}
		var p map[string]any
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			f.recordErr("interaction callback の JSON が壊れている: %v", err)
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.callbacks = append(f.callbacks, fakeCallback{
			InteractionID: parts[1], Auth: r.Header.Get("Authorization"), Payload: p,
		})
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		f.recordErr("unexpected request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

func (f *fakeDiscord) pushInteraction(t *testing.T, id, token string, typ int, data map[string]any, messageID string) {
	t.Helper()
	f.mu.Lock()
	c := f.gwConn
	if c == nil || !f.ready {
		f.mu.Unlock()
		t.Fatal("Gateway がまだ READY ではない")
	}
	seq := f.nextSeqLocked()
	f.mu.Unlock()
	payload := map[string]any{
		"id": id, "application_id": "app-1", "type": typ, "token": token,
		"guild_id": "guild-1", "channel_id": f.channelID,
		"data":    data,
		"message": map[string]any{"id": messageID, "channel_id": f.channelID},
	}
	frame, err := json.Marshal(map[string]any{"op": 0, "s": seq, "t": "INTERACTION_CREATE", "d": payload})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.Write(ctx, ws.MessageText, frame); err != nil {
		t.Fatalf("INTERACTION_CREATE を送れない: %v", err)
	}
}

func (f *fakeDiscord) button(t *testing.T, id, token, messageID, customID string) {
	t.Helper()
	f.pushInteraction(t, id, token, InteractionTypeMessageComponent, map[string]any{
		"custom_id": customID, "component_type": 2,
	}, messageID)
}

func (f *fakeDiscord) modalSubmit(t *testing.T, id, token, messageID, modalID, answer string) {
	t.Helper()
	f.pushInteraction(t, id, token, InteractionTypeModalSubmit, map[string]any{
		"custom_id": modalID,
		"components": []any{map[string]any{
			"type": 1,
			"components": []any{map[string]any{
				"type": 4, "custom_id": "answer", "value": answer,
			}},
		}},
	}, messageID)
}

func (f *fakeDiscord) waitReady(t *testing.T) map[string]any {
	t.Helper()
	waitUntil(t, "Gateway READY", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.ready && f.identify != nil
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.identify
}

func (f *fakeDiscord) postedMessages() []postedMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]postedMessage, 0, len(f.created))
	for _, id := range f.created {
		out = append(out, postedMessage{ID: id, Payload: f.messages[id]})
	}
	return out
}

func (f *fakeDiscord) waitPosted(t *testing.T, n int) []postedMessage {
	t.Helper()
	waitUntil(t, fmt.Sprintf("メッセージ投稿 %d 件", n), func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.created) >= n
	})
	return f.postedMessages()
}

func (f *fakeDiscord) waitEdit(t *testing.T, messageID string, pred func(discordMessagePayload) bool) discordMessagePayload {
	t.Helper()
	var got discordMessagePayload
	waitUntil(t, "メッセージ編集 "+messageID, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, e := range f.edits[messageID] {
			if pred(e) {
				got = e
				return true
			}
		}
		return false
	})
	return got
}

func (f *fakeDiscord) editsFor(messageID string) []discordMessagePayload {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]discordMessagePayload(nil), f.edits[messageID]...)
}

func (f *fakeDiscord) waitCallback(t *testing.T, interactionID string) fakeCallback {
	t.Helper()
	var got fakeCallback
	waitUntil(t, "interaction callback "+interactionID, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, c := range f.callbacks {
			if c.InteractionID == interactionID {
				got = c
				return true
			}
		}
		return false
	})
	return got
}

func callbackType(t *testing.T, cb fakeCallback) int {
	t.Helper()
	v, ok := cb.Payload["type"].(float64)
	if !ok {
		t.Fatalf("callback payload に type が無い: %+v", cb.Payload)
	}
	return int(v)
}

func callbackData(t *testing.T, cb fakeCallback) map[string]any {
	t.Helper()
	d, ok := cb.Payload["data"].(map[string]any)
	if !ok {
		t.Fatalf("callback payload に data が無い: %+v", cb.Payload)
	}
	return d
}

type logBuffer struct {
	mu    sync.Mutex
	lines []string
}

func (l *logBuffer) logf(s string) {
	l.mu.Lock()
	l.lines = append(l.lines, s)
	l.mu.Unlock()
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

type bridgeTestEnv struct {
	f      *fakeDiscord
	srv    *console.Server
	mgr    *access.Manager
	bridge *Bridge
	logs   *logBuffer
	sock   string
	token  string
}

func newBridgeTestEnv(t *testing.T, setObserver bool) *bridgeTestEnv {
	t.Helper()
	const token = "test-bot-token-secret"
	const channel = "chan-1"
	f := newFakeDiscord(t, token, channel)
	dir := t.TempDir()
	mgr, err := access.NewManager(notifyTestApply{}, filepath.Join(dir, "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "console.sock")
	srv, err := console.NewServer(mgr, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	bot, err := NewBot(BotConfig{
		Token: token, ChannelID: channel,
		BaseURL:    f.srv.URL + "/api/v10",
		HTTPClient: &http.Client{Timeout: 5 * time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	logs := &logBuffer{}
	bridge := StartBridge(bot, srv, logs.logf)
	t.Cleanup(func() {
		bridge.Close()
		if strings.Contains(logs.String(), token) {
			t.Errorf("ログに Bot トークンが出ている: %s", logs.String())
		}
	})
	if setObserver {
		srv.SetApprovalObserver(bridge)
	}
	return &bridgeTestEnv{f: f, srv: srv, mgr: mgr, bridge: bridge, logs: logs, sock: sock, token: token}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s を待っているがタイムアウト", what)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func waitSettled(t *testing.T, m *access.Manager, id int, want access.Status) access.Result {
	t.Helper()
	var got access.Result
	waitUntil(t, fmt.Sprintf("申請 %d の決着 %s", id, want), func() bool {
		res, ok := m.Settled(id)
		if !ok {
			return false
		}
		got = res
		return true
	})
	if got.Status != want {
		t.Fatalf("申請 %d の結果 = %+v, want %s", id, got, want)
	}
	return got
}

func buttonCustomIDs(t *testing.T, p discordMessagePayload) map[string]string {
	t.Helper()
	if len(p.Components) == 0 {
		t.Fatalf("ボタンが無い: %+v", p)
	}
	out := map[string]string{}
	for _, c := range p.Components[0].Components {
		nonce, action, ok := parseCustomID(c.CustomID)
		if !ok {
			t.Fatalf("custom_id を解釈できない: %q", c.CustomID)
		}
		out[action] = customID(nonce, action)
	}
	return out
}

func embedDescription(t *testing.T, p discordMessagePayload) string {
	t.Helper()
	if len(p.Embeds) != 1 {
		t.Fatalf("embeds が 1 件でない: %+v", p.Embeds)
	}
	return p.Embeds[0].Description
}

// TestBridgeApproveDenyQuestion は承認依頼の投稿、承認・拒否・質問モーダルの
// 往復、結果の編集反映、決着後の遅延操作の無効化を通しで確かめる。
func TestBridgeApproveDenyQuestion(t *testing.T) {
	env := newBridgeTestEnv(t, false)
	// オブザーバ設定前に申請を積み、設定時に流れることも確かめる。
	req1, err := env.mgr.Submit([]string{"example.com"}, "取得のため\x1b[2J")
	if err != nil {
		t.Fatal(err)
	}
	env.srv.SetApprovalObserver(env.bridge)

	identify := env.f.waitReady(t)
	if got, _ := identify["token"].(string); got != env.token {
		t.Errorf("Identify token = %q", got)
	}
	if got, ok := identify["intents"].(float64); !ok || got != 0 {
		t.Errorf("Identify intents = %v", identify["intents"])
	}
	if _, ok := identify["properties"].(map[string]any); !ok {
		t.Errorf("Identify properties が無い: %v", identify["properties"])
	}

	msgs := env.f.waitPosted(t, 1)
	// 同じ申請で重複投稿しない。
	time.Sleep(150 * time.Millisecond)
	if n := len(env.f.postedMessages()); n != 1 {
		t.Fatalf("初回の申請が %d 件投稿された", n)
	}
	m1 := msgs[0]
	if m1.Payload.Embeds[0].Title != "quagent: 接続先の申請" {
		t.Errorf("title = %q", m1.Payload.Embeds[0].Title)
	}
	if desc := embedDescription(t, m1.Payload); strings.ContainsRune(desc, 0x1b) || !strings.Contains(desc, `\u001b`) {
		t.Errorf("理由の制御文字が無害化されていない: %q", desc)
	}
	if !strings.Contains(embedDescription(t, m1.Payload), "example.com") {
		t.Errorf("ドメインが本文に無い: %q", embedDescription(t, m1.Payload))
	}
	buttons1 := buttonCustomIDs(t, m1.Payload)
	for _, action := range []string{"a", "d", "q"} {
		if buttons1[action] == "" {
			t.Errorf("ボタン %q が無い: %+v", action, m1.Payload.Components)
		}
	}

	// 承認ボタン
	env.f.button(t, "int-approve", "itok-approve", m1.ID, buttons1["a"])
	cb := env.f.waitCallback(t, "int-approve")
	if cb.Auth != "" {
		t.Errorf("interaction callback に Authorization が付いている: %q", cb.Auth)
	}
	if got := callbackType(t, cb); got != 6 {
		t.Fatalf("承認ボタンの応答 type = %d, want 6 (DEFERRED_UPDATE_MESSAGE)", got)
	}
	res := waitSettled(t, env.mgr, req1.ID, access.Approved)
	if res.Kind != access.Once {
		t.Errorf("承認の kind = %q, want once", res.Kind)
	}
	edited1 := env.f.waitEdit(t, m1.ID, func(p discordMessagePayload) bool {
		return len(p.Components) == 0 && strings.Contains(embedDescription(t, p), "**結果:**")
	})
	if !strings.Contains(embedDescription(t, edited1), "承認") {
		t.Errorf("編集結果に承認が無い: %q", embedDescription(t, edited1))
	}
	if len(edited1.Components) != 0 {
		t.Errorf("決着後もボタンが残っている: %+v", edited1.Components)
	}

	// 決着後に同じボタンが押されても二重に決着しない。
	env.f.button(t, "int-late", "itok-late", m1.ID, buttons1["a"])
	late := env.f.waitCallback(t, "int-late")
	if got := callbackType(t, late); got != 4 {
		t.Fatalf("遅延操作の応答 type = %d, want 4", got)
	}
	lateData := callbackData(t, late)
	if s, _ := lateData["content"].(string); !strings.Contains(s, "既に処理済み") {
		t.Errorf("遅延操作のメッセージ = %q", s)
	}
	if flags, _ := lateData["flags"].(float64); flags != 64 {
		t.Errorf("遅延操作の flags = %v, want 64 (ephemeral)", lateData["flags"])
	}
	if res2, _ := env.mgr.Settled(req1.ID); res2.Status != access.Approved {
		t.Errorf("遅延操作で結果が変わった: %+v", res2)
	}

	// 拒否
	req2, err := env.mgr.Submit([]string{"deny.example.com"}, "拒否の確認")
	if err != nil {
		t.Fatal(err)
	}
	msgs = env.f.waitPosted(t, 2)
	m2 := msgs[1]
	buttons2 := buttonCustomIDs(t, m2.Payload)
	env.f.button(t, "int-deny", "itok-deny", m2.ID, buttons2["d"])
	if cb := env.f.waitCallback(t, "int-deny"); callbackType(t, cb) != 6 {
		t.Fatalf("拒否ボタンの応答 type = %d", callbackType(t, cb))
	}
	waitSettled(t, env.mgr, req2.ID, access.Denied)
	edited2 := env.f.waitEdit(t, m2.ID, func(p discordMessagePayload) bool {
		return len(p.Components) == 0 && strings.Contains(embedDescription(t, p), "**結果:** 拒否")
	})
	if edited2.Embeds[0].Color != colorDeny {
		t.Errorf("拒否の色 = %#x", edited2.Embeds[0].Color)
	}

	// 質問ボタン → モーダル → 回答
	req3, err := env.mgr.Submit([]string{"question.example.com"}, "質問の確認")
	if err != nil {
		t.Fatal(err)
	}
	msgs = env.f.waitPosted(t, 3)
	m3 := msgs[2]
	buttons3 := buttonCustomIDs(t, m3.Payload)
	env.f.button(t, "int-question", "itok-question", m3.ID, buttons3["q"])
	modalCB := env.f.waitCallback(t, "int-question")
	if got := callbackType(t, modalCB); got != 9 {
		t.Fatalf("質問ボタンの応答 type = %d, want 9 (MODAL)", got)
	}
	modalData := callbackData(t, modalCB)
	nonce, action, _ := parseCustomID(buttons3["q"])
	modalID := customID(nonce, "m")
	if got, _ := modalData["custom_id"].(string); got != modalID || action != "q" {
		t.Fatalf("モーダルの custom_id = %q, want %q", got, modalID)
	}
	if title, _ := modalData["title"].(string); title == "" {
		t.Errorf("モーダルの title が空")
	}
	rows, ok := modalData["components"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("モーダルの components が不正: %+v", modalData["components"])
	}
	row, _ := rows[0].(map[string]any)
	inputs, _ := row["components"].([]any)
	if len(inputs) != 1 {
		t.Fatalf("モーダルの入力欄が 1 個でない: %+v", row)
	}
	input, _ := inputs[0].(map[string]any)
	if input["custom_id"] != "answer" || input["type"] != float64(4) {
		t.Errorf("モーダルの入力欄 = %+v", input)
	}

	answer := "本番環境ですか？\x1b[2J"
	env.f.modalSubmit(t, "int-modal", "itok-modal", m3.ID, modalID, answer)
	modalResCB := env.f.waitCallback(t, "int-modal")
	if got := callbackType(t, modalResCB); got != 4 {
		t.Fatalf("モーダル送信の応答 type = %d, want 4", got)
	}
	if s, _ := callbackData(t, modalResCB)["content"].(string); !strings.Contains(s, "質問を送信しました") {
		t.Errorf("モーダル送信の応答 = %q", s)
	}
	res3 := waitSettled(t, env.mgr, req3.ID, access.Question)
	if res3.Question != answer {
		t.Errorf("質問の内容 = %q, want %q", res3.Question, answer)
	}
	edited3 := env.f.waitEdit(t, m3.ID, func(p discordMessagePayload) bool {
		return len(p.Components) == 0 && strings.Contains(embedDescription(t, p), "**結果:**")
	})
	desc3 := embedDescription(t, edited3)
	if !strings.Contains(desc3, "質問を返した") || !strings.Contains(desc3, "本番環境ですか？") {
		t.Errorf("質問結果の編集が不正: %q", desc3)
	}
	if strings.ContainsRune(desc3, 0x1b) || !strings.Contains(desc3, `\u001b`) {
		t.Errorf("質問の制御文字が無害化されていない: %q", desc3)
	}
	if edited3.Embeds[0].Color != colorAsk {
		t.Errorf("質問の色 = %#x", edited3.Embeds[0].Color)
	}
}

func dialConsoleUI(t *testing.T, sock string) (net.Conn, *json.Encoder, *json.Decoder) {
	t.Helper()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	enc, dec := json.NewEncoder(c), json.NewDecoder(c)
	if err := enc.Encode(console.Msg{Type: "ui"}); err != nil {
		t.Fatal(err)
	}
	return c, enc, dec
}

// TestBridgeConsoleFirstWins はコンソールが先に決着させた場合、後から届いた
// Discord の操作が採用されず「既に処理済み」になることを確かめる。
func TestBridgeConsoleFirstWins(t *testing.T) {
	env := newBridgeTestEnv(t, true)
	env.f.waitReady(t)

	req, err := env.mgr.Submit([]string{"console-first.example.com"}, "理由")
	if err != nil {
		t.Fatal(err)
	}
	msgs := env.f.waitPosted(t, 1)
	m := msgs[0]
	buttons := buttonCustomIDs(t, m.Payload)

	// コンソール (UI ソケット) から拒否する。
	_, enc, _ := dialConsoleUI(t, env.sock)
	if err := enc.Encode(console.Msg{Type: "decide", ID: req.ID, Status: access.Denied}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, env.mgr, req.ID, access.Denied)
	env.f.waitEdit(t, m.ID, func(p discordMessagePayload) bool {
		return len(p.Components) == 0 && strings.Contains(embedDescription(t, p), "**結果:** 拒否")
	})

	// 編集後に押された旧ボタンは無効 (quagent 側でも後着を拒否する)。
	env.f.button(t, "int-console-late", "itok-console-late", m.ID, buttons["a"])
	late := env.f.waitCallback(t, "int-console-late")
	if got := callbackType(t, late); got != 4 {
		t.Fatalf("後着ボタンの応答 type = %d, want 4", got)
	}
	if s, _ := callbackData(t, late)["content"].(string); !strings.Contains(s, "既に処理済み") {
		t.Errorf("後着ボタンの応答 = %q", s)
	}
	if res, _ := env.mgr.Settled(req.ID); res.Status != access.Denied {
		t.Errorf("結果が承認に変わった: %+v", res)
	}
	for _, e := range env.f.editsFor(m.ID) {
		if strings.Contains(embedDescription(t, e), "**結果:** 承認") {
			t.Errorf("後着操作で承認の編集がされた: %q", embedDescription(t, e))
		}
	}
}

// TestBridgeDiscordFirstWins は Discord が先に決着させた場合、後から届いた
// コンソールの判断が無効になることを確かめる。
func TestBridgeDiscordFirstWins(t *testing.T) {
	env := newBridgeTestEnv(t, true)
	env.f.waitReady(t)

	req, err := env.mgr.Submit([]string{"discord-first.example.com"}, "理由")
	if err != nil {
		t.Fatal(err)
	}
	msgs := env.f.waitPosted(t, 1)
	m := msgs[0]
	buttons := buttonCustomIDs(t, m.Payload)

	env.f.button(t, "int-first", "itok-first", m.ID, buttons["d"])
	if cb := env.f.waitCallback(t, "int-first"); callbackType(t, cb) != 6 {
		t.Fatalf("応答 type = %d", callbackType(t, cb))
	}
	waitSettled(t, env.mgr, req.ID, access.Denied)

	// 後からコンソールから承認を送っても反映されず、ログに残る。
	c, enc, dec := dialConsoleUI(t, env.sock)
	if err := enc.Encode(console.Msg{Type: "decide", ID: req.ID, Status: access.Approved, Kind: access.Once}); err != nil {
		t.Fatal(err)
	}
	found := false
	for !found {
		if err := c.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		var msg console.Msg
		if err := dec.Decode(&msg); err != nil {
			t.Fatalf("コンソールの応答を読めない: %v", err)
		}
		if msg.Type == "log" && strings.Contains(msg.Text, "判断を反映できない") {
			found = true
		}
	}
	if res, _ := env.mgr.Settled(req.ID); res.Status != access.Denied {
		t.Errorf("後着のコンソール判断で結果が変わった: %+v", res)
	}
}
