package notifyhub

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
	"github.com/nananek/quagent/internal/notify"
	"github.com/nananek/quagent/internal/ws"
)

type hubTestApply struct{}

func (hubTestApply) SetGrants([]netns.Grant) error                         { return nil }
func (hubTestApply) SetRelaxations(map[string]headerpolicy.HostRule) error { return nil }

type fakeCallback struct {
	InteractionID string
	Auth          string
	Payload       map[string]any
}

type postedMessage struct {
	ID      string
	Payload discordMessagePayload
}

type fakeDiscord struct {
	t         *testing.T
	srv       *httptest.Server
	token     string
	channelID string

	mu        sync.Mutex
	seq       int64
	messages  map[string]discordMessagePayload
	created   []string
	deleted   []string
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
			f.ready = false
		}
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
		case 1:
			_ = f.writeGateway(c, ctx, map[string]any{"op": 11, "d": nil})
		case 2:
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
		case 6:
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
	if got := r.Header.Get("User-Agent"); !strings.HasPrefix(got, "DiscordBot ") {
		f.recordErr("User-Agent = %q", got)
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
	case r.Method == http.MethodDelete && strings.HasPrefix(rest, "/channels/"+f.channelID+"/messages/"):
		if !f.requireAuth(w, r) {
			return
		}
		id := strings.TrimPrefix(rest, "/channels/"+f.channelID+"/messages/")
		f.mu.Lock()
		delete(f.messages, id)
		f.deleted = append(f.deleted, id)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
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
	f.pushInteraction(t, id, token, notify.InteractionTypeMessageComponent, map[string]any{
		"custom_id": customID, "component_type": 2,
	}, messageID)
}

func (f *fakeDiscord) modalSubmit(t *testing.T, id, token, messageID, modalID, answer string) {
	t.Helper()
	f.pushInteraction(t, id, token, notify.InteractionTypeModalSubmit, map[string]any{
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

func (f *fakeDiscord) message(messageID string) discordMessagePayload {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.messages[messageID]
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

type hubTestEnv struct {
	f      *fakeDiscord
	hub    *Server
	srv    *console.Server
	mgr    *access.Manager
	bridge *Bridge
	logs   *logBuffer
	sock   string
	token  string
}

type hubSession struct {
	srv    *console.Server
	mgr    *access.Manager
	bridge *Bridge
	sock   string
}

func startHubEnv(t *testing.T) *hubTestEnv {
	t.Helper()
	env, _ := startHubEnvWithSessions(t, 1)
	return env
}

func startHubEnvWithSessions(t *testing.T, n int) (*hubTestEnv, []*hubSession) {
	t.Helper()
	return startHubEnvWithSessionRepos(t, n, nil)
}

func startHubEnvWithSessionRepos(t *testing.T, n int, repos []string) (*hubTestEnv, []*hubSession) {
	t.Helper()
	return startHubEnvWithConfig(t, n, repos, Config{})
}

// startHubEnvSplit は本文を複数メッセージへ分割する設定で hub を起動する。
func startHubEnvSplit(t *testing.T, n int) (*hubTestEnv, []*hubSession) {
	t.Helper()
	return startHubEnvWithConfig(t, n, nil, Config{SplitLongCards: true})
}

func startHubEnvWithConfig(t *testing.T, n int, repos []string, cfg Config) (*hubTestEnv, []*hubSession) {
	t.Helper()
	const token = "test-bot-token-secret"
	const channel = "chan-1"
	f := newFakeDiscord(t, token, channel)
	dir := t.TempDir()
	bot, err := notify.NewBot(notify.BotConfig{
		Token: token, ChannelID: channel,
		BaseURL:    f.srv.URL + "/api/v10",
		HTTPClient: &http.Client{Timeout: 5 * time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	logs := &logBuffer{}
	sock := filepath.Join(dir, "discord-hub.sock")
	cfg.Socket = sock
	cfg.StateFile = filepath.Join(dir, "discord-hub.state")
	cfg.Bot = bot
	cfg.Logger = logs.logf
	hub, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		hub.Close()
		if strings.Contains(logs.String(), token) {
			t.Errorf("ログに Bot トークンが出ている: %s", logs.String())
		}
	})
	f.waitReady(t)

	var sessions []*hubSession
	for i := 0; i < n; i++ {
		repo := ""
		if i < len(repos) {
			repo = repos[i]
		}
		sr, mg, br, cs := newRunSessionWithRepo(t, sock,
			fmt.Sprintf("sess-%d", i+1), fmt.Sprintf("secret-%d-0123456789abcdef", i+1), repo, logs)
		sessions = append(sessions, &hubSession{srv: sr, mgr: mg, bridge: br, sock: cs})
	}
	return &hubTestEnv{f: f, hub: hub, srv: sessions[0].srv, mgr: sessions[0].mgr, bridge: sessions[0].bridge, logs: logs, sock: sessions[0].sock, token: token}, sessions
}

func newRunSession(t *testing.T, hubSock, sessionID, secret string, logs *logBuffer) (*console.Server, *access.Manager, *Bridge, string) {
	t.Helper()
	return newRunSessionWithRepo(t, hubSock, sessionID, secret, "", logs)
}

func newRunSessionWithRepo(t *testing.T, hubSock, sessionID, secret, repo string, logs *logBuffer) (*console.Server, *access.Manager, *Bridge, string) {
	t.Helper()
	dir := t.TempDir()
	mgr, err := access.NewManager(hubTestApply{}, filepath.Join(dir, "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "console.sock")
	srv, err := console.NewServer(mgr, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	bridge := StartBridge(BridgeConfig{
		Socket: hubSock, SessionID: sessionID, Secret: secret, Repo: repo,
		ReconnectMin: 150 * time.Millisecond, ReconnectMax: time.Second,
	}, srv, logs.logf)
	t.Cleanup(bridge.Close)
	srv.SetApprovalObserver(bridge)
	return srv, mgr, bridge, sock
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
		_, action, ok := parseCustomID(c.CustomID)
		if !ok {
			t.Fatalf("custom_id を解釈できない: %q", c.CustomID)
		}
		out[action] = c.CustomID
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
