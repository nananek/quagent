//go:build e2e

// Package e2e は本物の Discord には結合できない承認フローを、Discord 互換
// サービスの noticord 実物 (テスト用 DB・テスト用 Bot トークン) と通しで確かめる。
// 通常の go test ./... には含めない。-tags=e2e と scripts/e2e-noticord.sh で実行する。
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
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
	"github.com/nananek/quagent/internal/notifyhub"
)

type e2eApply struct{}

func (e2eApply) SetGrants([]netns.Grant) error                         { return nil }
func (e2eApply) SetRelaxations(map[string]headerpolicy.HostRule) error { return nil }

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < 128<<10 {
		_, _ = b.buf.Write(p)
	}
	return len(p), nil
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "qg-nc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

type noticordMessage struct {
	ID         int64  `json:"id"`
	ChannelID  string `json:"channel_id"`
	Content    string `json:"content"`
	Embeds     string `json:"embeds"`
	Components string `json:"components"`
	EditedAt   int64  `json:"edited_at"`
}

type noticordEmbed struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	Color       int    `json:"color"`
}

type noticordButton struct {
	Type     int    `json:"type"`
	Style    int    `json:"style"`
	Label    string `json:"label"`
	CustomID string `json:"custom_id"`
}

type noticordRow struct {
	Type       int              `json:"type"`
	Components []noticordButton `json:"components"`
}

type noticordEnv struct {
	t         *testing.T
	baseURL   string
	channelID string
	botToken  string
	cookie    string
	hc        *http.Client
	logs      *lockedBuffer
	tmp       string
}

func startNoticord(t *testing.T) *noticordEnv {
	t.Helper()
	bin := os.Getenv("NOTICORD_BIN")
	if bin == "" {
		t.Skip("NOTICORD_BIN に noticord のビルド済みバイナリを指定して実行する (scripts/e2e-noticord.sh 参照)")
	}
	if _, err := os.Stat(bin); err != nil {
		t.Fatalf("NOTICORD_BIN が見つからない: %v", err)
	}

	tmp := shortTempDir(t)
	// テスト用の管理パスワードハッシュを noticord 自身で作る。
	hashCmd := exec.Command(bin, "hash-password")
	hashCmd.Stdin = strings.NewReader("e2e-password\n")
	hashOut, err := hashCmd.Output()
	if err != nil {
		t.Fatalf("hash-password が失敗した: %v", err)
	}
	hash := parsePasswordHash(t, string(hashOut))

	// 空いているポートを 1 つ確保する。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	baseURL := "http://" + addr

	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "NOTICORD_") || strings.HasPrefix(kv, "TS_AUTHKEY") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"NOTICORD_LISTEN="+addr,
		"NOTICORD_DB="+filepath.Join(tmp, "noticord.db"),
		"NOTICORD_INGEST_SOCKET="+filepath.Join(tmp, "ingest.sock"),
		"NOTICORD_ADMIN_USERNAME=admin",
		"NOTICORD_ADMIN_PASSWORD_HASH="+hash,
		"NOTICORD_LANG=en",
		"NOTICORD_VAPID_SUBJECT=mailto:e2e@example.com",
	)
	logs := &lockedBuffer{}
	cmd := exec.Command(bin)
	cmd.Env = env
	cmd.Dir = tmp
	cmd.Stdout = logs
	cmd.Stderr = logs
	if err := cmd.Start(); err != nil {
		t.Fatalf("noticord を起動できない: %v", err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	})

	// 起動待ち (healthz)。途中で落ちたらログを出す。
	hc := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(15 * time.Second)
	for {
		select {
		case <-done:
			t.Fatalf("noticord が起動前に終了した:\n%s", logs.String())
		default:
		}
		resp, err := hc.Get(baseURL + "/healthz")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("noticord の healthz が応答しない:\n%s", logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	n := &noticordEnv{t: t, baseURL: baseURL, hc: hc, logs: logs, tmp: tmp}
	n.login()
	n.channelID = n.createChannel("quagent-e2e")
	n.botToken = n.issueBotToken()
	return n
}

func parsePasswordHash(t *testing.T, out string) string {
	t.Helper()
	const prefix = "NOTICORD_ADMIN_PASSWORD_HASH="
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		v := strings.TrimSpace(strings.TrimPrefix(line, prefix))
		if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
			v = v[1 : len(v)-1]
		}
		if v != "" {
			return v
		}
	}
	t.Fatalf("hash-password の出力を解釈できない: %q", out)
	return ""
}

func (n *noticordEnv) do(method, path string, body any) (int, []byte) {
	n.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			n.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, n.baseURL+path, rd)
	if err != nil {
		n.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if n.cookie != "" {
		req.Header.Set("Cookie", n.cookie)
	}
	resp, err := n.hc.Do(req)
	if err != nil {
		n.t.Fatalf("noticord %s %s: %v", method, path, err)
	}
	rb, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	resp.Body.Close()
	if readErr != nil {
		n.t.Fatalf("noticord %s %s の応答を読めない: %v", method, path, readErr)
	}
	return resp.StatusCode, rb
}

func (n *noticordEnv) expectOK(what string, status int, body []byte) {
	n.t.Helper()
	if status < 200 || status >= 300 {
		n.t.Fatalf("%s: status=%d body=%s", what, status, body)
	}
}

func (n *noticordEnv) login() {
	n.t.Helper()
	body, err := json.Marshal(map[string]string{"username": "admin", "password": "e2e-password"})
	if err != nil {
		n.t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, n.baseURL+"/api/login", bytes.NewReader(body))
	if err != nil {
		n.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.hc.Do(req)
	if err != nil {
		n.t.Fatalf("noticord login: %v", err)
	}
	rb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		n.t.Fatalf("noticord login: status=%d body=%s", resp.StatusCode, rb)
	}
	for _, c := range resp.Cookies() {
		if c.Name == "__Host-noticord_session" && c.Value != "" {
			n.cookie = c.Name + "=" + c.Value
			return
		}
	}
	n.t.Fatalf("noticord login の Set-Cookie が無い: %v", resp.Header)
}

func (n *noticordEnv) createChannel(name string) string {
	n.t.Helper()
	status, body := n.do(http.MethodPost, "/api/channels", map[string]string{"name": name, "topic": "quagent approval e2e"})
	n.expectOK("channel 作成", status, body)
	var out struct {
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Channel.ID == "" {
		n.t.Fatalf("channel 作成の応答が不正: %s (%v)", body, err)
	}
	return out.Channel.ID
}

func (n *noticordEnv) issueBotToken() string {
	n.t.Helper()
	status, body := n.do(http.MethodPost, "/api/bot/token", nil)
	n.expectOK("Bot トークン発行", status, body)
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Token == "" {
		n.t.Fatalf("Bot トークン発行の応答が不正: %s (%v)", body, err)
	}
	return out.Token
}

func (n *noticordEnv) messages() []noticordMessage {
	n.t.Helper()
	status, body := n.do(http.MethodGet, "/api/channels/"+n.channelID+"/messages?limit=100", nil)
	n.expectOK("メッセージ一覧", status, body)
	var ms []noticordMessage
	if err := json.Unmarshal(body, &ms); err != nil {
		n.t.Fatalf("メッセージ一覧の JSON が壊れている: %v: %s", err, body)
	}
	return ms
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s を待っているがタイムアウト", what)
		}
		time.Sleep(30 * time.Millisecond)
	}
}

func (n *noticordEnv) waitMessage(what string, pred func(noticordMessage) bool) noticordMessage {
	n.t.Helper()
	var got noticordMessage
	waitUntil(n.t, what, func() bool {
		for _, m := range n.messages() {
			if pred(m) {
				got = m
				return true
			}
		}
		return false
	})
	return got
}

func parseEmbeds(t *testing.T, raw string) []noticordEmbed {
	t.Helper()
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []noticordEmbed
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("embeds を解釈できない: %v: %q", err, raw)
	}
	return out
}

func parseComponents(t *testing.T, raw string) []noticordRow {
	t.Helper()
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []noticordRow
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("components を解釈できない: %v: %q", err, raw)
	}
	return out
}

func componentButtons(rows []noticordRow) []noticordButton {
	var out []noticordButton
	for _, r := range rows {
		for _, c := range r.Components {
			if c.Type == 2 {
				out = append(out, c)
			}
		}
	}
	return out
}

func findButton(t *testing.T, components string, action string) noticordButton {
	t.Helper()
	for _, b := range componentButtons(parseComponents(t, components)) {
		parts := strings.Split(b.CustomID, ":")
		if len(parts) == 4 && parts[0] == "qg" && parts[1] == "v2" && parts[3] == action {
			return b
		}
	}
	t.Fatalf("action %q のボタンが無い: %s", action, components)
	return noticordButton{}
}

func embedDescriptionOf(t *testing.T, m noticordMessage) string {
	t.Helper()
	embeds := parseEmbeds(t, m.Embeds)
	if len(embeds) != 1 {
		t.Fatalf("embeds が 1 件でない: %s", m.Embeds)
	}
	return embeds[0].Description
}

func (n *noticordEnv) clickWithRetry(messageID int64, customID string) (int, []byte) {
	n.t.Helper()
	var status int
	var body []byte
	waitUntil(n.t, "noticord のボタン押下", func() bool {
		status, body = n.do(http.MethodPost, fmt.Sprintf("/api/messages/%d/interact", messageID), map[string]any{"custom_id": customID})
		if status == http.StatusServiceUnavailable && strings.Contains(string(body), "bot_not_connected") {
			time.Sleep(50 * time.Millisecond)
			return false
		}
		return true
	})
	return status, body
}

func (n *noticordEnv) click(messageID int64, customID string) (int, []byte) {
	n.t.Helper()
	return n.do(http.MethodPost, fmt.Sprintf("/api/messages/%d/interact", messageID), map[string]any{"custom_id": customID})
}

// submitModalWithRetry は noticord のクライアント API に追加したテスト用の
// MODAL_SUBMIT 経路 (e2e/noticord-modal-submit.patch) を呼ぶ。
func (n *noticordEnv) submitModalWithRetry(messageID int64, modalID, answer string) (int, []byte) {
	n.t.Helper()
	var status int
	var body []byte
	waitUntil(n.t, "noticord のモーダル送信", func() bool {
		status, body = n.do(http.MethodPost, fmt.Sprintf("/api/messages/%d/interact", messageID), map[string]any{
			"custom_id": modalID,
			"type":      5,
			"components": []any{map[string]any{
				"type": 1,
				"components": []any{map[string]any{
					"type": 4, "custom_id": "answer", "value": answer,
				}},
			}},
		})
		if status == http.StatusServiceUnavailable && strings.Contains(string(body), "bot_not_connected") {
			time.Sleep(50 * time.Millisecond)
			return false
		}
		return true
	})
	return status, body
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

func waitConsoleLog(t *testing.T, c net.Conn, dec *json.Decoder, substr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := c.SetReadDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		var msg console.Msg
		if err := dec.Decode(&msg); err != nil {
			t.Fatalf("コンソールのログ %q を待てない: %v", substr, err)
		}
		if msg.Type == "log" && strings.Contains(msg.Text, substr) {
			return
		}
	}
}

type e2eSession struct {
	mgr    *access.Manager
	srv    *console.Server
	bridge *notifyhub.Bridge
	sock   string
}

// startE2ESession は run 側の承認コンソールと discord-hub クライアントを
// 1 セッション分起動する。Bot トークンも Gateway 接続も持たない。
func startE2ESession(t *testing.T, hubSock, sessionID, secret, repo string, logs *lockedBuffer) *e2eSession {
	t.Helper()
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "console.sock")
	mgr, err := access.NewManager(e2eApply{}, filepath.Join(dir, "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := console.NewServer(mgr, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	bridge := notifyhub.StartBridge(notifyhub.BridgeConfig{
		Socket: hubSock, SessionID: sessionID, Secret: secret, Repo: repo,
		ReconnectMin: 100 * time.Millisecond, ReconnectMax: time.Second,
	}, srv, func(s string) {
		_, _ = logs.Write([]byte(sessionID + ": " + s + "\n"))
	})
	t.Cleanup(bridge.Close)
	srv.SetApprovalObserver(bridge)
	return &e2eSession{mgr: mgr, srv: srv, bridge: bridge, sock: sock}
}

// gatewayCounter は noticord への HTTP/WebSocket を中継し、Gateway への
// WebSocket 接続回数を数える。hub モデルでは複数 run がいても接続は 1 本。
type gatewayCounter struct {
	srv   *httptest.Server
	proxy *httputil.ReverseProxy

	mu    sync.Mutex
	conns int
}

func newGatewayCounter(t *testing.T, target string) *gatewayCounter {
	t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	g := &gatewayCounter{proxy: httputil.NewSingleHostReverseProxy(u)}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gateway" && strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			g.mu.Lock()
			g.conns++
			g.mu.Unlock()
		}
		g.proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *gatewayCounter) baseURL() string { return g.srv.URL }

func (g *gatewayCounter) gatewayConnections() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.conns
}

// TestNoticordApprovalE2E は noticord 実物をテスト用 DB で起動し、discord-hub が
// Bot トークンと Gateway 接続を 1 本だけ持つ構成で、承認依頼の投稿 → ボタン押下
// による承認、拒否、質問モーダルの往復、コンソールとの二重回答の後着無効、
// 2 セッション同時実行の振り分けを通しで確認する。
func TestNoticordApprovalE2E(t *testing.T) {
	nc := startNoticord(t)
	gw := newGatewayCounter(t, nc.baseURL)
	logs := &lockedBuffer{}
	t.Cleanup(func() {
		if strings.Contains(logs.String(), nc.botToken) {
			t.Errorf("ログに Bot トークンが出ている")
		}
		if strings.Contains(logs.String(), "Discord の interaction 応答を送れない") {
			t.Errorf("interaction 応答に失敗したログがある:\n%s", logs.String())
		}
	})

	dir := shortTempDir(t)
	hubSock := filepath.Join(dir, "discord-hub.sock")
	bot, err := notify.NewBot(notify.BotConfig{
		Token:      nc.botToken,
		ChannelID:  nc.channelID,
		BaseURL:    gw.baseURL() + "/api/v10",
		HTTPClient: &http.Client{Timeout: 5 * time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	hub, err := notifyhub.New(notifyhub.Config{
		Socket:    hubSock,
		StateFile: filepath.Join(dir, "discord-hub.state"),
		Bot:       bot,
		Logger:    func(s string) { _, _ = logs.Write([]byte("hub: " + s + "\n")) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hub.Close)

	const repoURL = "https://github.com/nananek/quagent"
	sess := startE2ESession(t, hubSock, "e2e-session-1", "e2e-secret-0123456789abcdef-1", repoURL, logs)
	mgr, sock := sess.mgr, sess.sock

	// 1. 承認: 投稿された embed + ボタンを noticord のクライアント API で押す。
	reqApprove, err := mgr.Submit([]string{"approve.example.com"}, "E2E 承認の確認")
	if err != nil {
		t.Fatal(err)
	}
	msgApprove := nc.waitMessage("承認依頼の投稿", func(m noticordMessage) bool {
		return strings.Contains(m.Embeds, "approve.example.com") && strings.Contains(m.Components, "qg:")
	})
	embeds := parseEmbeds(t, msgApprove.Embeds)
	if len(embeds) != 1 || embeds[0].Title != "quagent: 接続先の申請" || !strings.Contains(embeds[0].Description, "E2E 承認の確認") {
		t.Fatalf("承認依頼の embed が不正: %s", msgApprove.Embeds)
	}
	for _, want := range []string{
		"**リポジトリ**\n```\n" + repoURL + "\n```\n",
		"**ドメイン**\n```\napprove.example.com\n```\n",
		"<t:",
		":R>",
	} {
		if !strings.Contains(embeds[0].Description, want) {
			t.Errorf("承認依頼の本文に %q が無い: %s", want, embeds[0].Description)
		}
	}
	buttons := componentButtons(parseComponents(t, msgApprove.Components))
	if len(buttons) != 5 {
		t.Fatalf("ボタンが 5 個でない: %s", msgApprove.Components)
	}
	labels := map[string]bool{}
	for _, b := range buttons {
		labels[b.Label] = true
	}
	for _, want := range []string{"承認（今回のみ）", "承認（このセッション）", "承認（以後確認しない）", "拒否", "質問"} {
		if !labels[want] {
			t.Errorf("ボタン %q が無い: %s", want, msgApprove.Components)
		}
	}
	approveBtn := findButton(t, msgApprove.Components, "a")
	status, body := nc.clickWithRetry(msgApprove.ID, approveBtn.CustomID)
	nc.expectOK("承認ボタンの押下", status, body)
	res := waitSettled(t, mgr, reqApprove.ID, access.Approved)
	if res.Kind != access.Once {
		t.Errorf("承認 kind = %q, want once", res.Kind)
	}
	msgApproveDone := nc.waitMessage("承認結果の編集", func(m noticordMessage) bool {
		return m.ID == msgApprove.ID && len(componentButtons(parseComponents(t, m.Components))) == 0 &&
			strings.Contains(embedDescriptionOf(t, m), "**結果:** 承認")
	})
	if msgApproveDone.EditedAt == 0 {
		t.Error("編集時刻が入っていない")
	}
	if c := parseEmbeds(t, msgApproveDone.Embeds)[0].Color; c != 0x2ecc71 {
		t.Errorf("承認の色 = %#x", c)
	}

	// 2. 拒否
	reqDeny, err := mgr.Submit([]string{"deny.example.com"}, "E2E 拒否の確認")
	if err != nil {
		t.Fatal(err)
	}
	msgDeny := nc.waitMessage("拒否依頼の投稿", func(m noticordMessage) bool {
		return strings.Contains(m.Embeds, "deny.example.com") && strings.Contains(m.Components, "qg:")
	})
	denyBtn := findButton(t, msgDeny.Components, "d")
	status, body = nc.clickWithRetry(msgDeny.ID, denyBtn.CustomID)
	nc.expectOK("拒否ボタンの押下", status, body)
	waitSettled(t, mgr, reqDeny.ID, access.Denied)
	msgDenyDone := nc.waitMessage("拒否結果の編集", func(m noticordMessage) bool {
		return m.ID == msgDeny.ID && len(componentButtons(parseComponents(t, m.Components))) == 0 &&
			strings.Contains(embedDescriptionOf(t, m), "**結果:** 拒否")
	})
	if c := parseEmbeds(t, msgDenyDone.Embeds)[0].Color; c != 0xe74c3c {
		t.Errorf("拒否の色 = %#x", c)
	}

	// 3. 質問ボタン → モーダル → 回答
	reqQuestion, err := mgr.Submit([]string{"question.example.com"}, "E2E 質問の確認")
	if err != nil {
		t.Fatal(err)
	}
	msgQuestion := nc.waitMessage("質問依頼の投稿", func(m noticordMessage) bool {
		return strings.Contains(m.Embeds, "question.example.com") && strings.Contains(m.Components, "qg:")
	})
	questionBtn := findButton(t, msgQuestion.Components, "q")
	status, body = nc.clickWithRetry(msgQuestion.ID, questionBtn.CustomID)
	nc.expectOK("質問ボタンの押下", status, body)
	// 質問ボタンだけでは決着せず、モーダルが開く (quagent は type 9 を返す)。
	time.Sleep(200 * time.Millisecond)
	if _, ok := mgr.Settled(reqQuestion.ID); ok {
		t.Fatal("質問ボタンだけで申請が決着した")
	}
	if !strings.HasSuffix(questionBtn.CustomID, ":q") {
		t.Fatalf("質問ボタンの custom_id が不正: %q", questionBtn.CustomID)
	}
	modalID := strings.TrimSuffix(questionBtn.CustomID, ":q") + ":m"
	const answer = "本番環境ですか？"
	status, body = nc.submitModalWithRetry(msgQuestion.ID, modalID, answer)
	nc.expectOK("モーダル送信", status, body)
	qres := waitSettled(t, mgr, reqQuestion.ID, access.Question)
	if qres.Question != answer {
		t.Errorf("質問の内容 = %q, want %q", qres.Question, answer)
	}
	msgQuestionDone := nc.waitMessage("質問結果の編集", func(m noticordMessage) bool {
		return m.ID == msgQuestion.ID && len(componentButtons(parseComponents(t, m.Components))) == 0 &&
			strings.Contains(embedDescriptionOf(t, m), "質問を返した") &&
			strings.Contains(embedDescriptionOf(t, m), answer)
	})
	if c := parseEmbeds(t, msgQuestionDone.Embeds)[0].Color; c != 0xf1c40f {
		t.Errorf("質問の色 = %#x", c)
	}

	// 4. コンソールとの二重回答: コンソールが先に拒否 → 後から旧ボタンを押しても無効。
	reqConsoleFirst, err := mgr.Submit([]string{"console-first.example.com"}, "コンソール先の確認")
	if err != nil {
		t.Fatal(err)
	}
	msgConsoleFirst := nc.waitMessage("コンソール先の投稿", func(m noticordMessage) bool {
		return strings.Contains(m.Embeds, "console-first.example.com") && strings.Contains(m.Components, "qg:")
	})
	approveLate := findButton(t, msgConsoleFirst.Components, "a")
	_, enc, _ := dialConsoleUI(t, sock)
	if err := enc.Encode(console.Msg{Type: "decide", ID: reqConsoleFirst.ID, Status: access.Denied}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, mgr, reqConsoleFirst.ID, access.Denied)
	// 旧ボタンは編集で消えるが、編集前に押された場合も quagent が後着として拒否する。
	status, body = nc.click(msgConsoleFirst.ID, approveLate.CustomID)
	if status == http.StatusOK {
		time.Sleep(250 * time.Millisecond)
	} else if status != http.StatusBadRequest || !strings.Contains(string(body), "unknown_component") {
		t.Fatalf("コンソール先行後の旧ボタン押下: status=%d body=%s", status, body)
	}
	if res, _ := mgr.Settled(reqConsoleFirst.ID); res.Status != access.Denied {
		t.Fatalf("後着ボタンで結果が変わった: %+v", res)
	}
	msgConsoleFirstDone := nc.waitMessage("コンソール先行の結果編集", func(m noticordMessage) bool {
		return m.ID == msgConsoleFirst.ID && len(componentButtons(parseComponents(t, m.Components))) == 0 &&
			strings.Contains(embedDescriptionOf(t, m), "**結果:** 拒否")
	})
	if strings.Contains(embedDescriptionOf(t, msgConsoleFirstDone), "**結果:** 承認") {
		t.Fatalf("後着の承認が反映された: %s", embedDescriptionOf(t, msgConsoleFirstDone))
	}

	// 5. 二重回答: Discord が先に拒否 → 後からコンソールの承認は反映されない。
	reqDiscordFirst, err := mgr.Submit([]string{"discord-first.example.com"}, "Discord 先の確認")
	if err != nil {
		t.Fatal(err)
	}
	msgDiscordFirst := nc.waitMessage("Discord 先の投稿", func(m noticordMessage) bool {
		return strings.Contains(m.Embeds, "discord-first.example.com") && strings.Contains(m.Components, "qg:")
	})
	denyFirst := findButton(t, msgDiscordFirst.Components, "d")
	status, body = nc.clickWithRetry(msgDiscordFirst.ID, denyFirst.CustomID)
	nc.expectOK("Discord 先行の拒否", status, body)
	waitSettled(t, mgr, reqDiscordFirst.ID, access.Denied)
	nc.waitMessage("Discord 先行の結果編集", func(m noticordMessage) bool {
		return m.ID == msgDiscordFirst.ID && len(componentButtons(parseComponents(t, m.Components))) == 0 &&
			strings.Contains(embedDescriptionOf(t, m), "**結果:** 拒否")
	})
	c, enc2, dec2 := dialConsoleUI(t, sock)
	if err := enc2.Encode(console.Msg{Type: "decide", ID: reqDiscordFirst.ID, Status: access.Approved, Kind: access.Once}); err != nil {
		t.Fatal(err)
	}
	waitConsoleLog(t, c, dec2, "判断を反映できない")
	if res, _ := mgr.Settled(reqDiscordFirst.ID); res.Status != access.Denied {
		t.Fatalf("後着のコンソール承認で結果が変わった: %+v", res)
	}

	// 6. 2 セッション同時実行: 別々の run からの申請が同時に未決でも混ざらず、
	// それぞれのメッセージへ振り分けられる。
	sessB := startE2ESession(t, hubSock, "e2e-session-2", "e2e-secret-0123456789abcdef-2", "https://github.com/nananek/quagent-b", logs)
	reqTwoA, err := mgr.Submit([]string{"two-a.example.com"}, "2 セッション A の確認")
	if err != nil {
		t.Fatal(err)
	}
	reqTwoB, err := sessB.mgr.Submit([]string{"two-b.example.com"}, "2 セッション B の確認")
	if err != nil {
		t.Fatal(err)
	}
	msgTwoA := nc.waitMessage("2 セッション A の投稿", func(m noticordMessage) bool {
		return strings.Contains(m.Embeds, "two-a.example.com") && strings.Contains(m.Components, "qg:")
	})
	msgTwoB := nc.waitMessage("2 セッション B の投稿", func(m noticordMessage) bool {
		return strings.Contains(m.Embeds, "two-b.example.com") && strings.Contains(m.Components, "qg:")
	})
	if msgTwoA.ID == msgTwoB.ID {
		t.Fatalf("2 セッションの申請が同じメッセージに集約された: %d", msgTwoA.ID)
	}
	approveTwoA := findButton(t, msgTwoA.Components, "a")
	denyTwoB := findButton(t, msgTwoB.Components, "d")
	if approveTwoA.CustomID == denyTwoB.CustomID {
		t.Fatalf("2 セッションの custom_id が同じ: %q", approveTwoA.CustomID)
	}
	status, body = nc.clickWithRetry(msgTwoA.ID, approveTwoA.CustomID)
	nc.expectOK("2 セッション A の承認", status, body)
	waitSettled(t, mgr, reqTwoA.ID, access.Approved)
	if _, ok := sessB.mgr.Settled(reqTwoB.ID); ok {
		t.Fatal("セッション A のボタンでセッション B が決着した")
	}
	stillB := nc.waitMessage("2 セッション B の未決メッセージ", func(m noticordMessage) bool {
		return m.ID == msgTwoB.ID
	})
	if len(componentButtons(parseComponents(t, stillB.Components))) == 0 {
		t.Fatal("セッション B のメッセージからボタンが消えた")
	}
	status, body = nc.clickWithRetry(msgTwoB.ID, denyTwoB.CustomID)
	nc.expectOK("2 セッション B の拒否", status, body)
	waitSettled(t, sessB.mgr, reqTwoB.ID, access.Denied)
	if res, _ := mgr.Settled(reqTwoA.ID); res.Status != access.Approved {
		t.Fatalf("セッション A の結果が変わった: %+v", res)
	}
	nc.waitMessage("2 セッション A の結果編集", func(m noticordMessage) bool {
		return m.ID == msgTwoA.ID && len(componentButtons(parseComponents(t, m.Components))) == 0 &&
			strings.Contains(embedDescriptionOf(t, m), "**結果:** 承認")
	})
	nc.waitMessage("2 セッション B の結果編集", func(m noticordMessage) bool {
		return m.ID == msgTwoB.ID && len(componentButtons(parseComponents(t, m.Components))) == 0 &&
			strings.Contains(embedDescriptionOf(t, m), "**結果:** 拒否")
	})

	// 7. Gateway 接続は hub が 1 本だけ持つ。2 セッションが同時に動いていても
	// noticord の Gateway への WebSocket 接続は 1 本のまま。
	waitUntil(t, "hub の Gateway 接続", func() bool {
		return gw.gatewayConnections() >= 1
	})
	time.Sleep(250 * time.Millisecond)
	if got := gw.gatewayConnections(); got != 1 {
		t.Fatalf("Gateway 接続数 = %d, want 1 (2 セッション + hub で 1 本)", got)
	}

	if strings.Contains(logs.String(), nc.botToken) {
		t.Fatal("ログに Bot トークンが出ている")
	}
}
