package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/paths"
)

// mcpTestServer は MCP のテスト用 hub と、発行済みトークンの平文を返す。
func mcpTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	s := newPasskeyTestServer(t)
	s.mcpTokensPath = filepath.Join(t.TempDir(), "hub-mcp-tokens.json")
	store, err := s.loadMCPTokenStore()
	if err != nil {
		t.Fatalf("MCP トークンストアを開けない: %v", err)
	}
	token, _, err := store.issue("mcp-test")
	if err != nil {
		t.Fatalf("MCP トークンを発行できない: %v", err)
	}
	return s, token
}

// bearerTransport はすべてのリクエストに Authorization: Bearer を付ける。
type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c := r.Clone(r.Context())
	c.Header.Set("Authorization", "Bearer "+b.token)
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(c)
}

// connectMCP はテスト用の MCP クライアントで hub の /mcp に繋ぐ。
func connectMCP(t *testing.T, baseURL, token string) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	client := mcp.NewClient(&mcp.Implementation{Name: "hub-test", Version: "0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             baseURL + "/mcp",
		HTTPClient:           &http.Client{Transport: bearerTransport{token: token}},
		DisableStandaloneSSE: true,
	}
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("MCP クライアントを繋げない: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// callMCPTool はツールを呼ぶ。プロトコル上の失敗はテストを止める。
func callMCPTool(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s の呼び出しが失敗した: %v", name, err)
	}
	return res
}

// mcpStructured は構造化出力を取り出す。ツールがエラーを返していたら止める。
func mcpStructured(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	if res.IsError {
		t.Fatalf("ツールがエラーを返した: %v", res.Content)
	}
	m, ok := res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("構造化出力を読めない: %#v", res.StructuredContent)
	}
	return m
}

// shortenMCPApprovalWait はツール呼び出しの待ち時間を短くする。
func shortenMCPApprovalWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := mcpApprovalWait
	mcpApprovalWait = d
	t.Cleanup(func() { mcpApprovalWait = old })
}

// shortenMCPStartupWait は wait_startup の待ち時間を短くする。
func shortenMCPStartupWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := mcpStartupWait
	mcpStartupWait = d
	t.Cleanup(func() { mcpStartupWait = old })
}

// shortenMCPOpenCodeWait は wait_opencode_turn の待ち時間を短くする。
func shortenMCPOpenCodeWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := mcpOpenCodeWait
	mcpOpenCodeWait = d
	t.Cleanup(func() { mcpOpenCodeWait = old })
}

// shortenOpenCodeTurnPoll は opencode の観察間隔を短くする。
func shortenOpenCodeTurnPoll(t *testing.T, d time.Duration) {
	t.Helper()
	old := openCodeTurnPollInterval
	openCodeTurnPollInterval = d
	t.Cleanup(func() { openCodeTurnPollInterval = old })
}

// waitMCPApproval は承認待ちの一覧に現れた MCP の依頼を 1 件返す。
func waitMCPApproval(t *testing.T, s *Server) approvalView {
	t.Helper()
	var view approvalView
	waitRegistered(t, "MCP の承認依頼", func() bool {
		for _, v := range s.approvals.list() {
			if v.Source == approvalSourceMCP {
				view = v
				return true
			}
		}
		return false
	})
	return view
}

// postMCP は MCP の initialize を生の HTTP で送る。
func postMCP(t *testing.T, c *http.Client, base string, headers map[string]string) (*http.Response, string) {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":` +
		`{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"raw","version":"0"}}}`
	req, err := http.NewRequest(http.MethodPost, base+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// TestMCPRequiresBearerToken は /mcp が Bearer トークンだけを受け付け、運用者の
// Cookie では入れないこと、逆に MCP のトークンでは Web の API に入れないことを
// 確かめる。
func TestMCPRequiresBearerToken(t *testing.T) {
	s, token := mcpTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	for _, tc := range []struct {
		name   string
		header string
	}{
		{"トークンなし", ""},
		{"壊れたトークン", "Bearer quagent-mcp-garbage"},
		{"別のスキーム", "Basic " + token},
		{"空の Bearer", "Bearer "},
		{"余分な語", "Bearer " + token + " extra"},
	} {
		headers := map[string]string{}
		if tc.header != "" {
			headers["Authorization"] = tc.header
		}
		resp, body := postMCP(t, http.DefaultClient, ts.URL, headers)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s = %d, want 401: %s", tc.name, resp.StatusCode, body)
		}
		if got := resp.Header.Get("WWW-Authenticate"); got != "Bearer" {
			t.Errorf("%s の WWW-Authenticate = %q, want Bearer", tc.name, got)
		}
	}

	// 正しいトークンなら initialize が通る。
	resp, body := postMCP(t, http.DefaultClient, ts.URL, map[string]string{"Authorization": "Bearer " + token})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("正しいトークン = %d, want 200: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "protocolVersion") {
		t.Errorf("initialize の応答に protocolVersion が無い: %s", body)
	}

	// 運用者のログイン Cookie では /mcp に入れない。
	oc := newJarClient(t)
	if resp, loginBody := loginWithPassword(t, oc, ts.URL, testOperatorUsername, testOperatorPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, loginBody)
	}
	if resp, _ := postMCP(t, oc, ts.URL, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("運用者 Cookie での /mcp = %d, want 401", resp.StatusCode)
	}

	// 逆向き: MCP のトークンは Web の API では認証にならない。
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/approvals", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	wresp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	wresp.Body.Close()
	if wresp.StatusCode != http.StatusUnauthorized {
		t.Errorf("MCP トークンでの /api/approvals = %d, want 401", wresp.StatusCode)
	}
}

// TestMCPTokenStoreOpenError はストアを開けないとき /mcp が 500 を返すことを
// 確かめる。
func TestMCPTokenStoreOpenError(t *testing.T) {
	s := newPasskeyTestServer(t)
	path := filepath.Join(t.TempDir(), "hub-mcp-tokens.json")
	if err := os.WriteFile(path, []byte("{壊れた JSON"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.mcpTokensPath = path
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	resp, body := postMCP(t, http.DefaultClient, ts.URL, map[string]string{"Authorization": "Bearer quagent-mcp-anything"})
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("壊れたストア = %d, want 500: %s", resp.StatusCode, body)
	}
}

// TestMCPToolsAndReadTools はツールの一覧と、読み取り系のツールの
// 振る舞い・注釈を確かめる。
func TestMCPToolsAndReadTools(t *testing.T) {
	s, token := mcpTestServer(t)
	beta := mustTestSession(t, "r2", "beta", "/repo/b", "codex")
	alpha := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	// 名前順に並ぶことを見るため、わざと逆順に登録する。
	if err := s.reg.add(beta); err != nil {
		t.Fatal(err)
	}
	if err := s.reg.add(alpha); err != nil {
		t.Fatal(err)
	}
	s.BeginStartupLog("r2", "beta")
	s.AppendStartupLog("r2", []byte("cloning repo b\n"))

	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	toolsRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("tools/list が失敗した: %v", err)
	}
	want := []string{
		"create_opencode_session", "delete_opencode_session",
		"get_opencode_messages", "get_opencode_state", "get_resources", "get_session", "get_startup_log",
		"interrupt_opencode_session", "launch_run", "list_agents", "list_dir", "list_external_tools",
		"list_opencode_sessions", "list_opencode_skills", "list_sessions", "prompt_opencode_session",
		"pull_file", "read_file",
		"terminate_session", "wait_approval", "wait_opencode_turn", "wait_session_ready", "wait_startup",
	}
	got := make([]string, 0, len(toolsRes.Tools))
	byName := map[string]*mcp.Tool{}
	for _, tool := range toolsRes.Tools {
		got = append(got, tool.Name)
		byName[tool.Name] = tool
	}
	if len(got) != len(want) {
		t.Fatalf("ツールの数 = %d (%v), want %d", len(got), got, len(want))
	}
	for _, name := range want {
		if byName[name] == nil {
			t.Errorf("ツール %q が無い (一覧: %v)", name, got)
		}
	}

	// 注釈: 読み取り系は read-only、terminate_session は破壊的、launch_run は
	// どちらも付けない。
	for _, name := range []string{
		"list_sessions", "get_session", "get_startup_log", "wait_startup", "wait_session_ready", "wait_approval",
		"list_agents", "list_external_tools", "get_resources",
		"list_opencode_sessions", "get_opencode_state", "get_opencode_messages", "list_opencode_skills",
		"wait_opencode_turn", "read_file", "list_dir", "pull_file",
	} {
		tool := byName[name]
		if tool == nil {
			continue
		}
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("%s に readOnlyHint が無い: %+v", name, tool.Annotations)
		}
	}
	if tool := byName["terminate_session"]; tool != nil {
		if tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint {
			t.Errorf("terminate_session に destructiveHint が無い: %+v", tool.Annotations)
		}
		if tool.Annotations.ReadOnlyHint {
			t.Error("terminate_session が readOnlyHint になっている")
		}
	}
	if tool := byName["delete_opencode_session"]; tool != nil {
		if tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint {
			t.Errorf("delete_opencode_session に destructiveHint が無い: %+v", tool.Annotations)
		}
		if tool.Annotations.ReadOnlyHint {
			t.Error("delete_opencode_session が readOnlyHint になっている")
		}
	}
	for _, name := range []string{"create_opencode_session", "prompt_opencode_session", "interrupt_opencode_session"} {
		if tool := byName[name]; tool != nil && tool.Annotations != nil && tool.Annotations.ReadOnlyHint {
			t.Errorf("%s が readOnlyHint になっている: %+v", name, tool.Annotations)
		}
	}
	if tool := byName["launch_run"]; tool != nil {
		if tool.Annotations != nil && (tool.Annotations.ReadOnlyHint || tool.Annotations.DestructiveHint != nil) {
			t.Errorf("launch_run に注釈が付いている: %+v", tool.Annotations)
		}
	}

	// launch_run の入力は launchRequest の JSON 項目名から remote を除いたもの
	// (と MCP 専用の note) で、urls だけが必須。remote は hub が自動で決める。
	if tool := byName["launch_run"]; tool != nil {
		schema, ok := tool.InputSchema.(map[string]any)
		if !ok {
			t.Fatalf("launch_run の入力スキーマが読めない: %#v", tool.InputSchema)
		}
		props, _ := schema["properties"].(map[string]any)
		wantFields := launchRequestJSONFields(t)
		delete(wantFields, "remote")
		for name := range wantFields {
			if props[name] == nil {
				t.Errorf("launch_run の入力に %q が無い (schema: %v)", name, props)
			}
		}
		for name := range props {
			if !wantFields[name] && name != "note" {
				t.Errorf("launch_run の入力に余計な項目 %q がある", name)
			}
		}
		if props["remote"] != nil {
			t.Errorf("launch_run の入力に remote がある (schema: %v)", props)
		}
		required := map[string]bool{}
		switch rs := schema["required"].(type) {
		case []any:
			for _, r := range rs {
				if s, ok := r.(string); ok {
					required[s] = true
				}
			}
		case []string:
			for _, s := range rs {
				required[s] = true
			}
		}
		if !required["urls"] {
			t.Errorf("urls が必須になっていない: %v", schema["required"])
		}
		if len(required) != 1 {
			t.Errorf("urls 以外も必須になっている: %v", schema["required"])
		}
	}

	// list_sessions は名前順で、セッション画面と同じ形を返す。
	list := mcpStructured(t, callMCPTool(t, session, "list_sessions", nil))
	sessions, ok := list["sessions"].([]any)
	if !ok || len(sessions) != 2 {
		t.Fatalf("list_sessions = %v, want 2 件", list)
	}
	first, _ := sessions[0].(map[string]any)
	second, _ := sessions[1].(map[string]any)
	if first["name"] != "alpha" || second["name"] != "beta" {
		t.Errorf("並び順 = %v, %v, want alpha, beta", first["name"], second["name"])
	}
	if first["id"] != "r1" || first["repo"] != "/repo/a" || first["agent"] != "opencode" {
		t.Errorf("alpha の情報が不正: %v", first)
	}
	if first["state"] == "" || first["started_at"] == "" || first["hub_version"] == "" {
		t.Errorf("alpha の項目が足りない: %v", first)
	}

	// get_session は 1 件の詳細を返し、未知の ID はエラー。
	detail := mcpStructured(t, callMCPTool(t, session, "get_session", map[string]any{"id": "r2"}))
	if detail["id"] != "r2" || detail["name"] != "beta" || detail["repo"] != "/repo/b" {
		t.Errorf("get_session = %v", detail)
	}
	if res := callMCPTool(t, session, "get_session", map[string]any{"id": "nope"}); !res.IsError {
		t.Errorf("未知の ID の get_session がエラーにならない: %#v", res.StructuredContent)
	}

	// get_startup_log は起動ログを返し、未知の ID は unavailable。
	log := mcpStructured(t, callMCPTool(t, session, "get_startup_log", map[string]any{"id": "r2"}))
	if log["status"] != StartupStateStarting {
		t.Errorf("get_startup_log の status = %v, want starting", log["status"])
	}
	if text, _ := log["log"].(string); !strings.Contains(text, "cloning repo b") {
		t.Errorf("get_startup_log の log = %q", log["log"])
	}
	if log["session_id"] != "r2" || log["name"] != "beta" {
		t.Errorf("get_startup_log の付帯情報 = %v", log)
	}
	unknown := mcpStructured(t, callMCPTool(t, session, "get_startup_log", map[string]any{"id": "unknown-id"}))
	if unknown["status"] != StartupStateUnavailable {
		t.Errorf("未知の ID の get_startup_log = %v, want unavailable", unknown)
	}
	if v, ok := unknown["log"]; ok && v != "" {
		t.Errorf("未知の ID にログが付いている: %v", unknown)
	}
}

// TestMCPOpenCodeReadTools は opencode の読み取りツールが unix socket 越しに
// 情報を返し、切り詰め・ページング・エラー処理を行うことを確かめる。
func TestMCPOpenCodeReadTools(t *testing.T) {
	s, token := mcpTestServer(t)
	sock := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r1"))
	startFakeOpenCodeUpstream(t, sock)
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.OpenCode = sock
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	noOpenCode := mustTestSession(t, "r2", "beta", "/repo/b", "opencode")
	if err := s.reg.add(noOpenCode); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	// list_opencode_sessions は opencode のセッション一覧を返す。
	out := mcpStructured(t, callMCPTool(t, session, "list_opencode_sessions", map[string]any{"session_id": "r1"}))
	sessions, ok := out["sessions"].([]any)
	if !ok || len(sessions) != 2 {
		t.Fatalf("list_opencode_sessions = %v, want 2 件", out)
	}
	busy, _ := sessions[0].(map[string]any)
	if busy["id"] != "ses_busy" || busy["title"] != "実行中のセッション" ||
		busy["directory"] != "/work/busy" || busy["busy"] != true || busy["updated_at"] != "2023-11-14T22:13:25Z" {
		t.Errorf("busy セッション = %v", busy)
	}
	idle, _ := sessions[1].(map[string]any)
	if idle["id"] != "ses_idle" || idle["busy"] != false || idle["updated_at"] != "2023-11-14T22:13:24Z" {
		t.Errorf("idle セッション = %v", idle)
	}

	// get_opencode_state は busy/idle/outcome/updated/tokens を返す。
	state := mcpStructured(t, callMCPTool(t, session, "get_opencode_state", map[string]any{
		"session_id": "r1", "session": "ses_busy",
	}))
	if state["busy"] != true || state["idle"] != "2023-11-14T22:13:29Z" ||
		state["outcome"] != "succeeded" || state["updated"] != "2023-11-14T22:13:25Z" {
		t.Errorf("get_opencode_state = %v", state)
	}
	tokens, _ := state["tokens"].(map[string]any)
	if fmt.Sprint(tokens["input"]) != "123" || fmt.Sprint(tokens["output"]) != "45" || fmt.Sprint(tokens["reasoning"]) != "6" {
		t.Errorf("tokens = %v", tokens)
	}
	cache, _ := tokens["cache"].(map[string]any)
	if fmt.Sprint(cache["read"]) != "7" || fmt.Sprint(cache["write"]) != "8" {
		t.Errorf("tokens.cache = %v", cache)
	}

	// get_opencode_messages は既定 20 件・新しい順で、本文を切り詰める。
	msgsOut := mcpStructured(t, callMCPTool(t, session, "get_opencode_messages", map[string]any{
		"session_id": "r1", "session": "ses_busy",
	}))
	msgs, ok := msgsOut["messages"].([]any)
	if !ok || len(msgs) != 5 {
		t.Fatalf("get_opencode_messages = %v, want 5 件", msgsOut)
	}
	first, _ := msgs[0].(map[string]any)
	if first["id"] != "msg_005" || first["type"] != "idle" || first["time"] != "2023-11-14T22:13:25Z" || first["truncated"] != false {
		t.Errorf("先頭メッセージ = %v", first)
	}
	second, _ := msgs[1].(map[string]any)
	if second["id"] != "msg_004" || second["type"] != "shell" || second["text"] != "ls -la" || second["truncated"] != false {
		t.Errorf("shell メッセージ = %v", second)
	}
	assistant, _ := msgs[3].(map[string]any)
	if assistant["id"] != "msg_002" || assistant["type"] != "assistant" || assistant["truncated"] != true {
		t.Errorf("assistant メッセージ = %v", assistant)
	}
	text, _ := assistant["text"].(string)
	if utf8.RuneCountInString(text) > openCodeMessageTextMaxRunes+1 || !strings.HasSuffix(text, "…") {
		t.Errorf("assistant の本文が切り詰められていない: %d ルーン", utf8.RuneCountInString(text))
	}
	tools, _ := assistant["tools"].([]any)
	if len(tools) != 2 || tools[0] != "read" || tools[1] != "edit" {
		t.Errorf("assistant の tools = %v", assistant["tools"])
	}

	// max_text を指定するとその長さで切り詰める。上限を超える値はクランプされる。
	shorter := mcpStructured(t, callMCPTool(t, session, "get_opencode_messages", map[string]any{
		"session_id": "r1", "session": "ses_busy", "limit": 4, "max_text": 5,
	}))
	shorterMsgs, _ := shorter["messages"].([]any)
	if len(shorterMsgs) != 4 {
		t.Fatalf("max_text=5 のメッセージ = %v", shorter)
	}
	shortAssistant, _ := shorterMsgs[3].(map[string]any)
	shortText, _ := shortAssistant["text"].(string)
	if shortAssistant["truncated"] != true || utf8.RuneCountInString(shortText) > 6 || !strings.HasSuffix(shortText, "…") {
		t.Errorf("max_text=5 の assistant = %v", shortAssistant)
	}
	clamped := mcpStructured(t, callMCPTool(t, session, "get_opencode_messages", map[string]any{
		"session_id": "r1", "session": "ses_busy", "limit": 4, "max_text": openCodeMessageTextMaxRunes + 500,
	}))
	clampedMsgs, _ := clamped["messages"].([]any)
	clampedAssistant, _ := clampedMsgs[3].(map[string]any)
	clampedText, _ := clampedAssistant["text"].(string)
	if clampedAssistant["truncated"] != true || utf8.RuneCountInString(clampedText) > openCodeMessageTextMaxRunes+1 {
		t.Errorf("max_text クランプ後の assistant = %v", clampedAssistant)
	}

	// limit と before で古いメッセージへページングできる。
	page := mcpStructured(t, callMCPTool(t, session, "get_opencode_messages", map[string]any{
		"session_id": "r1", "session": "ses_busy", "limit": 2,
	}))
	pageMsgs, _ := page["messages"].([]any)
	if len(pageMsgs) != 2 || pageMsgs[0].(map[string]any)["id"] != "msg_005" ||
		pageMsgs[1].(map[string]any)["id"] != "msg_004" {
		t.Errorf("limit=2 のメッセージ = %v", page)
	}
	older := mcpStructured(t, callMCPTool(t, session, "get_opencode_messages", map[string]any{
		"session_id": "r1", "session": "ses_busy", "limit": 2, "before": "msg_004",
	}))
	olderMsgs, _ := older["messages"].([]any)
	if len(olderMsgs) != 2 || olderMsgs[0].(map[string]any)["id"] != "msg_003" ||
		olderMsgs[1].(map[string]any)["id"] != "msg_002" {
		t.Errorf("before=msg_004 のメッセージ = %v", older)
	}

	// list_opencode_skills は x-opencode-directory: /work で取得し、説明を切り詰める。
	skillsOut := mcpStructured(t, callMCPTool(t, session, "list_opencode_skills", map[string]any{"session_id": "r1"}))
	skills, ok := skillsOut["skills"].([]any)
	if !ok || len(skills) != 2 {
		t.Fatalf("list_opencode_skills = %v, want 2 件", skillsOut)
	}
	skill, _ := skills[0].(map[string]any)
	if skill["id"] != "skill-demo" || skill["name"] != "Demo" || skill["description"] != "デモ用のスキル" {
		t.Errorf("skill = %v", skill)
	}
	longSkill, _ := skills[1].(map[string]any)
	longDesc, _ := longSkill["description"].(string)
	if utf8.RuneCountInString(longDesc) > openCodeSkillDescriptionRunes+1 || !strings.HasSuffix(longDesc, "…") {
		t.Errorf("skill の説明が切り詰められていない: %d ルーン", utf8.RuneCountInString(longDesc))
	}
	fullSkillsOut := mcpStructured(t, callMCPTool(t, session, "list_opencode_skills", map[string]any{
		"session_id": "r1", "full": true,
	}))
	fullSkills, _ := fullSkillsOut["skills"].([]any)
	if len(fullSkills) != 2 {
		t.Fatalf("full=true の list_opencode_skills = %v", fullSkillsOut)
	}
	fullLongSkill, _ := fullSkills[1].(map[string]any)
	fullDesc, _ := fullLongSkill["description"].(string)
	if fullDesc != strings.Repeat("長", 1200) {
		t.Errorf("full=true の説明が全文でない: %d ルーン", utf8.RuneCountInString(fullDesc))
	}

	// 未知の hub セッション・opencode を使わないセッション・不正な入力はエラー。
	for _, tc := range []struct {
		name string
		tool string
		args map[string]any
	}{
		{"list の未知セッション", "list_opencode_sessions", map[string]any{"session_id": "nope"}},
		{"state の未知セッション", "get_opencode_state", map[string]any{"session_id": "nope", "session": "ses_busy"}},
		{"skills の未知セッション", "list_opencode_skills", map[string]any{"session_id": "nope"}},
		{"list の OpenCode 無し", "list_opencode_sessions", map[string]any{"session_id": "r2"}},
		{"state の OpenCode 無し", "get_opencode_state", map[string]any{"session_id": "r2", "session": "ses_busy"}},
		{"messages の OpenCode 無し", "get_opencode_messages", map[string]any{"session_id": "r2", "session": "ses_busy"}},
		{"skills の OpenCode 無し", "list_opencode_skills", map[string]any{"session_id": "r2"}},
		{"messages の session なし", "get_opencode_messages", map[string]any{"session_id": "r1", "session": " "}},
		{"messages の負の limit", "get_opencode_messages", map[string]any{"session_id": "r1", "session": "ses_busy", "limit": -1}},
		{"messages の負の max_text", "get_opencode_messages", map[string]any{"session_id": "r1", "session": "ses_busy", "max_text": -1}},
		{"messages の未知 before", "get_opencode_messages", map[string]any{"session_id": "r1", "session": "ses_busy", "before": "msg_nope"}},
	} {
		if res := callMCPTool(t, session, tc.tool, tc.args); !res.IsError {
			t.Errorf("%s: エラーにならなかった: %#v", tc.name, res.StructuredContent)
		}
	}
}

// TestMCPOpenCodeWriteTools は opencode の書き込み系ツールが unix socket 越しに
// セッションの作成・プロンプト送信・中断・削除を行い、入力を検証することを確かめる。
func TestMCPOpenCodeWriteTools(t *testing.T) {
	s, token := mcpTestServer(t)
	sock := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r1"))
	startFakeOpenCodeUpstream(t, sock)
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.OpenCode = sock
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	noOpenCode := mustTestSession(t, "r2", "beta", "/repo/b", "opencode")
	if err := s.reg.add(noOpenCode); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	created := mcpStructured(t, callMCPTool(t, session, "create_opencode_session", map[string]any{
		"session_id": "r1", "title": "新しいセッション",
	}))
	if created["id"] != "ses_new" {
		t.Errorf("create_opencode_session = %v", created)
	}

	prompted := mcpStructured(t, callMCPTool(t, session, "prompt_opencode_session", map[string]any{
		"session_id": "r1", "session": "ses_busy", "text": "こんにちは",
		"skills": []map[string]any{{"id": "skill-demo"}},
	}))
	if prompted["message_id"] != "msg_new" {
		t.Errorf("prompt_opencode_session = %v", prompted)
	}

	interrupted := mcpStructured(t, callMCPTool(t, session, "interrupt_opencode_session", map[string]any{
		"session_id": "r1", "session": "ses_busy",
	}))
	if interrupted["interrupted"] != true {
		t.Errorf("interrupt_opencode_session = %v", interrupted)
	}

	deleted := mcpStructured(t, callMCPTool(t, session, "delete_opencode_session", map[string]any{
		"session_id": "r1", "session": "ses_busy",
	}))
	if deleted["deleted"] != true {
		t.Errorf("delete_opencode_session = %v", deleted)
	}

	for _, tc := range []struct {
		name string
		tool string
		args map[string]any
	}{
		{"create の未知セッション", "create_opencode_session", map[string]any{"session_id": "nope", "title": "x"}},
		{"prompt の未知セッション", "prompt_opencode_session", map[string]any{"session_id": "nope", "session": "ses_busy", "text": "x"}},
		{"interrupt の未知セッション", "interrupt_opencode_session", map[string]any{"session_id": "nope", "session": "ses_busy"}},
		{"delete の未知セッション", "delete_opencode_session", map[string]any{"session_id": "nope", "session": "ses_busy"}},
		{"create の OpenCode 無し", "create_opencode_session", map[string]any{"session_id": "r2", "title": "x"}},
		{"prompt の OpenCode 無し", "prompt_opencode_session", map[string]any{"session_id": "r2", "session": "ses_busy", "text": "x"}},
		{"interrupt の OpenCode 無し", "interrupt_opencode_session", map[string]any{"session_id": "r2", "session": "ses_busy"}},
		{"delete の OpenCode 無し", "delete_opencode_session", map[string]any{"session_id": "r2", "session": "ses_busy"}},
		{"prompt の session なし", "prompt_opencode_session", map[string]any{"session_id": "r1", "session": " ", "text": "x"}},
		{"interrupt の session なし", "interrupt_opencode_session", map[string]any{"session_id": "r1", "session": " "}},
		{"delete の session なし", "delete_opencode_session", map[string]any{"session_id": "r1", "session": " "}},
		{"prompt の未知 opencode セッション", "prompt_opencode_session", map[string]any{"session_id": "r1", "session": "ses_unknown", "text": "x"}},
		{"interrupt の未知 opencode セッション", "interrupt_opencode_session", map[string]any{"session_id": "r1", "session": "ses_unknown"}},
		{"delete の未知 opencode セッション", "delete_opencode_session", map[string]any{"session_id": "r1", "session": "ses_unknown"}},
		{"prompt の空 text", "prompt_opencode_session", map[string]any{"session_id": "r1", "session": "ses_busy", "text": ""}},
		{"prompt の空白だけの text", "prompt_opencode_session", map[string]any{"session_id": "r1", "session": "ses_busy", "text": "  \n\t "}},
		{"prompt の長すぎる text", "prompt_opencode_session", map[string]any{"session_id": "r1", "session": "ses_busy", "text": strings.Repeat("あ", openCodePromptTextMaxRunes+1)}},
		{"prompt の空 skill id", "prompt_opencode_session", map[string]any{"session_id": "r1", "session": "ses_busy", "text": "x", "skills": []map[string]any{{"id": " "}}}},
	} {
		if res := callMCPTool(t, session, tc.tool, tc.args); !res.IsError {
			t.Errorf("%s: エラーにならなかった: %#v", tc.name, res.StructuredContent)
		}
	}
}

// TestMCPWaitStartupRunning は starting の間は待ち、running になったら
// ログ付きで返すことを確かめる。
func TestMCPWaitStartupRunning(t *testing.T) {
	shortenMCPStartupWait(t, 5*time.Second)
	s, token := mcpTestServer(t)
	s.BeginStartupLog("wait-ok", "gamma")
	s.AppendStartupLog("wait-ok", []byte("cloning\n"))
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	result := make(chan *mcp.CallToolResult, 1)
	go func() {
		result <- callMCPTool(t, session, "wait_startup", map[string]any{"id": "wait-ok"})
	}()
	s.AppendStartupLog("wait-ok", []byte("building\n"))
	select {
	case res := <-result:
		t.Fatalf("running 前に返った: %#v", res.StructuredContent)
	case <-time.After(50 * time.Millisecond):
	}
	s.FinishStartupLog("wait-ok")
	out := mcpStructured(t, <-result)
	if out["status"] != StartupStateRunning {
		t.Fatalf("status = %v, want running", out["status"])
	}
	text, _ := out["log"].(string)
	if !strings.Contains(text, "cloning") || !strings.Contains(text, "building") {
		t.Errorf("log = %q", text)
	}
	if out["name"] != "gamma" || out["launch_id"] != "wait-ok" {
		t.Errorf("付帯情報 = %v", out)
	}
}

// TestMCPWaitStartupFailed は失敗になったらエラーとログを返すことを確かめる。
func TestMCPWaitStartupFailed(t *testing.T) {
	shortenMCPStartupWait(t, 5*time.Second)
	s, token := mcpTestServer(t)
	s.BeginStartupLog("wait-fail", "delta")
	s.AppendStartupLog("wait-fail", []byte("pulling image\n"))
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	result := make(chan *mcp.CallToolResult, 1)
	go func() {
		result <- callMCPTool(t, session, "wait_startup", map[string]any{"id": "wait-fail"})
	}()
	time.Sleep(50 * time.Millisecond)
	select {
	case res := <-result:
		t.Fatalf("failed 前に返った: %#v", res.StructuredContent)
	default:
	}
	s.FailStartupLog("wait-fail", "docker が失敗した")
	out := mcpStructured(t, <-result)
	if out["status"] != StartupStateFailed {
		t.Fatalf("status = %v, want failed", out["status"])
	}
	if out["error"] != "docker が失敗した" {
		t.Errorf("error = %v", out["error"])
	}
	if text, _ := out["log"].(string); !strings.Contains(text, "pulling image") {
		t.Errorf("log = %q", text)
	}
}

// TestMCPWaitStartupTimeout は待ち時間内に terminal にならなければ starting の
// スナップショットを返し、再呼び出しで続きを待てることを確かめる。
func TestMCPWaitStartupTimeout(t *testing.T) {
	shortenMCPStartupWait(t, 80*time.Millisecond)
	s, token := mcpTestServer(t)
	s.BeginStartupLog("wait-slow", "epsilon")
	s.AppendStartupLog("wait-slow", []byte("still going\n"))
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	out := mcpStructured(t, callMCPTool(t, session, "wait_startup", map[string]any{"id": "wait-slow"}))
	if out["status"] != StartupStateStarting {
		t.Fatalf("timeout の status = %v, want starting", out["status"])
	}
	if text, _ := out["log"].(string); !strings.Contains(text, "still going") {
		t.Errorf("timeout の log = %q", text)
	}

	// timeout_s を指定した場合はその時間で区切る。
	start := time.Now()
	shortenMCPStartupWait(t, 5*time.Second)
	out = mcpStructured(t, callMCPTool(t, session, "wait_startup", map[string]any{"id": "wait-slow", "timeout_s": 1}))
	if out["status"] != StartupStateStarting {
		t.Fatalf("timeout_s 指定の status = %v, want starting", out["status"])
	}
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond || elapsed > 3*time.Second {
		t.Errorf("timeout_s=1 の待ち時間 = %v", elapsed)
	}

	// 再呼び出し中に running になれば結果を返す。
	result := make(chan *mcp.CallToolResult, 1)
	go func() {
		result <- callMCPTool(t, session, "wait_startup", map[string]any{"id": "wait-slow"})
	}()
	time.Sleep(50 * time.Millisecond)
	s.FinishStartupLog("wait-slow")
	out = mcpStructured(t, <-result)
	if out["status"] != StartupStateRunning {
		t.Fatalf("再呼び出しの status = %v, want running", out["status"])
	}

	// ログの無い ID はすぐ unavailable。
	out = mcpStructured(t, callMCPTool(t, session, "wait_startup", map[string]any{"id": "unknown-id"}))
	if out["status"] != StartupStateUnavailable {
		t.Errorf("未知の ID = %v, want unavailable", out)
	}

	// 負の timeout_s はエラー。
	if res := callMCPTool(t, session, "wait_startup", map[string]any{"id": "wait-slow", "timeout_s": -1}); !res.IsError {
		t.Errorf("負の timeout_s がエラーにならない: %#v", res.StructuredContent)
	}
}

// TestMCPWaitOpenCodeTurnTransition は busy → idle の遷移と、idle から始まる
// ターンでも busy を一度見てから idle になったら返すことを確かめる。
func TestMCPWaitOpenCodeTurnTransition(t *testing.T) {
	shortenMCPOpenCodeWait(t, 5*time.Second)
	shortenOpenCodeTurnPoll(t, 10*time.Millisecond)
	s, token := mcpTestServer(t)
	sock := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r1"))
	upstream := startFakeOpenCodeTurnUpstream(t, sock)
	upstream.set(1700000020000, 1700000010000, 1700000015000, "running")
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.OpenCode = sock
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	// 最初から busy なら、baseline で busy を見たことにして idle を待つ。
	result := make(chan *mcp.CallToolResult, 1)
	go func() {
		result <- callMCPTool(t, session, "wait_opencode_turn", map[string]any{
			"session_id": "r1", "session": "ses_turn",
		})
	}()
	waitRegistered(t, "wait_opencode_turn の baseline 読み取り", func() bool {
		return upstream.readCount() >= 2
	})
	upstream.set(1700000020000, 1700000030000, 1700000025000, "succeeded")
	out := mcpStructured(t, <-result)
	if out["state"] != openCodeTurnStateIdle || out["busy"] != false || out["outcome"] != "succeeded" {
		t.Fatalf("busy からの待機結果 = %v", out)
	}
	if out["idle"] != "2023-11-14T22:13:50Z" || out["updated"] != "2023-11-14T22:13:45Z" {
		t.Errorf("時刻 = %v", out)
	}
	if tokens, _ := out["tokens"].(map[string]any); fmt.Sprint(tokens["input"]) != "10" || fmt.Sprint(tokens["output"]) != "20" {
		t.Errorf("tokens = %v", out["tokens"])
	}
	if got, ok := out["descendants_running"]; !ok || fmt.Sprint(got) != "0" {
		t.Errorf("子孫なしの descendants_running = %v (present=%v), want 0", got, ok)
	}

	// idle の baseline ではすぐ返らず、busy を一度見てから idle で返す。
	upstream.set(1700000020000, 1700000030000, 1700000025000, "succeeded")
	result = make(chan *mcp.CallToolResult, 1)
	go func() {
		result <- callMCPTool(t, session, "wait_opencode_turn", map[string]any{
			"session_id": "r1", "session": "ses_turn",
		})
	}()
	time.Sleep(40 * time.Millisecond)
	select {
	case res := <-result:
		t.Fatalf("idle の baseline で即座に返った: %#v", res.StructuredContent)
	default:
	}
	upstream.set(1700000040000, 1700000030000, 1700000035000, "running")
	time.Sleep(40 * time.Millisecond)
	select {
	case res := <-result:
		t.Fatalf("busy 中に返った: %#v", res.StructuredContent)
	default:
	}
	upstream.set(1700000040000, 1700000050000, 1700000045000, "succeeded")
	out = mcpStructured(t, <-result)
	if out["state"] != openCodeTurnStateIdle || out["busy"] != false || out["outcome"] != "succeeded" {
		t.Fatalf("idle から busy→idle の結果 = %v", out)
	}
}

// TestMCPWaitOpenCodeTurnTimeout は終わらないと現在のスナップショットを
// state=busy で返し、負の timeout_s はエラーにすることを確かめる。
func TestMCPWaitOpenCodeTurnTimeout(t *testing.T) {
	shortenMCPOpenCodeWait(t, 80*time.Millisecond)
	shortenOpenCodeTurnPoll(t, 10*time.Millisecond)
	s, token := mcpTestServer(t)
	sock := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r1"))
	upstream := startFakeOpenCodeTurnUpstream(t, sock)
	upstream.set(1700000020000, 1700000010000, 1700000015000, "running")
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.OpenCode = sock
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	noOpenCode := mustTestSession(t, "r2", "beta", "/repo/b", "opencode")
	if err := s.reg.add(noOpenCode); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	out := mcpStructured(t, callMCPTool(t, session, "wait_opencode_turn", map[string]any{
		"session_id": "r1", "session": "ses_turn",
	}))
	if out["state"] != openCodeTurnStateBusy || out["busy"] != true || out["outcome"] != "running" {
		t.Fatalf("timeout の結果 = %v", out)
	}
	// ターンが起きていない (idle) セッションの timeout は busy:false と整合する
	// state=idle を返す。
	upstream.set(1700000020000, 1700000030000, 1700000025000, "succeeded")
	out = mcpStructured(t, callMCPTool(t, session, "wait_opencode_turn", map[string]any{
		"session_id": "r1", "session": "ses_turn",
	}))
	if out["state"] != openCodeTurnStateIdle || out["busy"] != false || out["outcome"] != "succeeded" {
		t.Fatalf("idle タイムアウトの結果 = %v", out)
	}
	if res := callMCPTool(t, session, "wait_opencode_turn", map[string]any{
		"session_id": "r1", "session": "ses_turn", "timeout_s": -1,
	}); !res.IsError {
		t.Errorf("負の timeout_s がエラーにならない: %#v", res.StructuredContent)
	}
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"未知セッション", map[string]any{"session_id": "nope", "session": "ses_turn"}},
		{"OpenCode 無し", map[string]any{"session_id": "r2", "session": "ses_turn"}},
		{"session なし", map[string]any{"session_id": "r1", "session": " "}},
		{"未知 opencode セッション", map[string]any{"session_id": "r1", "session": "ses_unknown"}},
	} {
		if res := callMCPTool(t, session, "wait_opencode_turn", tc.args); !res.IsError {
			t.Errorf("%s: エラーにならなかった: %#v", tc.name, res.StructuredContent)
		}
	}
}

// TestMCPWaitOpenCodeTurnDescendants は実行中の子・孫セッションを数え、
// timeout と idle の応答に descendants_running を付けることを確かめる。
func TestMCPWaitOpenCodeTurnDescendants(t *testing.T) {
	shortenMCPOpenCodeWait(t, 150*time.Millisecond)
	shortenOpenCodeTurnPoll(t, 10*time.Millisecond)
	s, token := mcpTestServer(t)
	sock := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r1"))
	upstream := startFakeOpenCodeTurnUpstream(t, sock)
	upstream.set(1700000020000, 1700000010000, 1700000015000, "running")
	upstream.setDescendants("ses_turn", "ses_child_busy", "ses_child_idle")
	upstream.setDescendants("ses_child_busy", "ses_grand_busy")
	upstream.setDescendants("ses_child_idle", "ses_grand_idle")
	upstream.setActive("ses_child_busy", "ses_grand_busy", "ses_unrelated")
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.OpenCode = sock
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	// timeout で busy のまま返っても子孫の件数を添える。
	out := mcpStructured(t, callMCPTool(t, session, "wait_opencode_turn", map[string]any{
		"session_id": "r1", "session": "ses_turn",
	}))
	if out["state"] != openCodeTurnStateBusy || out["busy"] != true {
		t.Fatalf("timeout の結果 = %v", out)
	}
	if got := out["descendants_running"]; fmt.Sprint(got) != "2" {
		t.Errorf("timeout の descendants_running = %v, want 2", got)
	}

	// busy → idle の遷移で返るときにも件数を添える。
	before := upstream.readCount()
	result := make(chan *mcp.CallToolResult, 1)
	go func() {
		result <- callMCPTool(t, session, "wait_opencode_turn", map[string]any{
			"session_id": "r1", "session": "ses_turn",
		})
	}()
	waitRegistered(t, "wait_opencode_turn の baseline 読み取り", func() bool {
		return upstream.readCount() >= before+2
	})
	upstream.set(1700000020000, 1700000030000, 1700000025000, "succeeded")
	out = mcpStructured(t, <-result)
	if out["state"] != openCodeTurnStateIdle || out["busy"] != false {
		t.Fatalf("idle の結果 = %v", out)
	}
	if got := out["descendants_running"]; fmt.Sprint(got) != "2" {
		t.Errorf("idle の descendants_running = %v, want 2", got)
	}

	// 子孫の取得に失敗しても待ち本体は返り、descendants_running は省く。
	upstream.setDescendantsFailure(true)
	out = mcpStructured(t, callMCPTool(t, session, "wait_opencode_turn", map[string]any{
		"session_id": "r1", "session": "ses_turn",
	}))
	if out["state"] != openCodeTurnStateIdle {
		t.Fatalf("取得失敗時の state = %v", out["state"])
	}
	if _, ok := out["descendants_running"]; ok {
		t.Errorf("取得失敗時に descendants_running が入った: %v", out["descendants_running"])
	}
	if errText, _ := out["descendants_error"].(string); errText == "" {
		t.Errorf("取得失敗時に descendants_error が無い: %v", out)
	}
}

// TestMCPWaitOpenCodeTurnWaitingInput は relay の未回答フォームが console.sock
// 経由で hub に届くと、wait_opencode_turn が waiting_input と pending を返す
// ことを確かめる。
func TestMCPWaitOpenCodeTurnWaitingInput(t *testing.T) {
	shortenMCPOpenCodeWait(t, 5*time.Second)
	shortenOpenCodeTurnPoll(t, 10*time.Millisecond)
	s, token := mcpTestServer(t)
	sock := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r1"))
	upstream := startFakeOpenCodeTurnUpstream(t, sock)
	upstream.set(1700000020000, 1700000010000, 1700000015000, "running")
	upstream.setDescendants("ses_turn", "ses_child")
	upstream.setActive("ses_child")
	consolePath := testConsolePath(t, "r1")
	fc := newApprovalsConsole(t, consolePath)
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.Console = consolePath
	sess.OpenCode = sock
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	s.startTracker(sess)
	t.Cleanup(func() { s.stopTracker(sess) })
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	// 別の opencode セッションのフォームは混ざらない。
	fc.send(t, console.Msg{Type: "opencodeforms", OpenCodeForms: []console.OpenCodeForm{
		{ID: "frm_other", SessionID: "ses_other", Title: "Other", Summary: "other"},
		{ID: "frm_turn", SessionID: "ses_turn", Title: "Questions", Summary: "q0: フレームワークを選ぶ"},
	}})
	waitRegistered(t, "未回答フォームの反映", func() bool {
		pending, _ := s.openCodeFormsSnapshot("r1", "ses_turn")
		return len(pending) == 1
	})

	out := mcpStructured(t, callMCPTool(t, session, "wait_opencode_turn", map[string]any{
		"session_id": "r1", "session": "ses_turn",
	}))
	if out["state"] != openCodeTurnStateWaitingInput {
		t.Fatalf("waiting_input の state = %v", out["state"])
	}
	if got := out["descendants_running"]; fmt.Sprint(got) != "1" {
		t.Errorf("waiting_input の descendants_running = %v, want 1", got)
	}
	pending, ok := out["pending"].([]any)
	if !ok || len(pending) != 1 {
		t.Fatalf("pending = %v", out["pending"])
	}
	item, _ := pending[0].(map[string]any)
	if item["kind"] != "form" || item["id"] != "frm_turn" ||
		item["title"] != "Questions" || item["summary"] != "q0: フレームワークを選ぶ" {
		t.Errorf("pending[0] = %v", item)
	}

	// 待機中にフォームが届いたら timeout を待たずに waiting_input で返る。
	fc.send(t, console.Msg{Type: "opencodeforms", OpenCodeForms: []console.OpenCodeForm{}})
	waitRegistered(t, "フォームの消滅", func() bool {
		p, _ := s.openCodeFormsSnapshot("r1", "ses_turn")
		return len(p) == 0
	})
	result := make(chan *mcp.CallToolResult, 1)
	go func() {
		result <- callMCPTool(t, session, "wait_opencode_turn", map[string]any{
			"session_id": "r1", "session": "ses_turn",
		})
	}()
	waitRegistered(t, "待機中の snapshot 読み取り", func() bool {
		return upstream.readCount() >= 2
	})
	fc.send(t, console.Msg{Type: "opencodeforms", OpenCodeForms: []console.OpenCodeForm{
		{ID: "frm_mid", SessionID: "ses_turn", Title: "許可", Summary: "q0: allow"},
	}})
	out = mcpStructured(t, <-result)
	if out["state"] != openCodeTurnStateWaitingInput {
		t.Fatalf("待機中のフォームの state = %v", out["state"])
	}
	pending, _ = out["pending"].([]any)
	if len(pending) != 1 || pending[0].(map[string]any)["id"] != "frm_mid" {
		t.Errorf("待機中の pending = %v", out["pending"])
	}
}

// TestMCPListOpenCodeSessionsWaitingInput は未回答フォームがある OpenCode セッションに
// list_opencode_sessions が waiting_input を付けることを確かめる。
func TestMCPListOpenCodeSessionsWaitingInput(t *testing.T) {
	s, token := mcpTestServer(t)
	sock := paths.OpenCodeSocket(filepath.Join(paths.RunsDir(), "r1"))
	startFakeOpenCodeUpstream(t, sock)
	consolePath := testConsolePath(t, "r1")
	fc := newApprovalsConsole(t, consolePath)
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.Console = consolePath
	sess.OpenCode = sock
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	s.startTracker(sess)
	t.Cleanup(func() { s.stopTracker(sess) })
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	fc.send(t, console.Msg{Type: "opencodeforms", OpenCodeForms: []console.OpenCodeForm{
		{ID: "frm_wait", SessionID: "ses_busy", Title: "Questions", Summary: "q0: 選ぶ"},
		{ID: "frm_other", SessionID: "ses_other", Title: "Other", Summary: "other"},
	}})
	waitRegistered(t, "未回答フォームの反映", func() bool {
		pending, _ := s.openCodeFormsSnapshot("r1", "")
		return len(pending) == 2
	})

	load := func() map[string]map[string]any {
		t.Helper()
		out := mcpStructured(t, callMCPTool(t, session, "list_opencode_sessions", map[string]any{"session_id": "r1"}))
		sessions, ok := out["sessions"].([]any)
		if !ok || len(sessions) != 2 {
			t.Fatalf("list_opencode_sessions = %v, want 2 件", out)
		}
		got := map[string]map[string]any{}
		for _, raw := range sessions {
			item, _ := raw.(map[string]any)
			id, _ := item["id"].(string)
			got[id] = item
		}
		return got
	}
	got := load()
	if got["ses_busy"]["waiting_input"] != true || got["ses_busy"]["busy"] != true {
		t.Errorf("フォームのあるセッション = %v", got["ses_busy"])
	}
	if v, ok := got["ses_idle"]["waiting_input"]; ok && v != false {
		t.Errorf("フォームの無いセッション = %v", got["ses_idle"])
	}

	fc.send(t, console.Msg{Type: "opencodeforms", OpenCodeForms: []console.OpenCodeForm{}})
	waitRegistered(t, "フォームの消滅", func() bool {
		pending, _ := s.openCodeFormsSnapshot("r1", "")
		return len(pending) == 0
	})
	got = load()
	if v, ok := got["ses_busy"]["waiting_input"]; ok && v != false {
		t.Errorf("フォーム消滅後のセッション = %v", got["ses_busy"])
	}
}

// launchRequestJSONFields は launchRequest の JSON 項目名の集合を返す。
func launchRequestJSONFields(t *testing.T) map[string]bool {
	t.Helper()
	typ := reflect.TypeOf(launchRequest{})
	out := map[string]bool{}
	for i := 0; i < typ.NumField(); i++ {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		out[name] = true
	}
	return out
}

// mcpLaunchTestServer は起動ツール用に、許可ホストと偽の子プロセス起動を
// 仕込んだ hub を作る。
func mcpLaunchTestServer(t *testing.T) (*Server, string, *fakeLaunchProcess) {
	t.Helper()
	s, token := mcpTestServer(t)
	s.cfg.RemoteRepos = &config.RemoteReposPolicy{AllowedHosts: []string{"github.com"}}
	s.cfg.Remote = &config.RemotePolicy{AuthKeyEnv: "QUAGENT_TEST_MISSING_TS_AUTHKEY"}
	fake := &fakeLaunchProcess{}
	s.cfg.LaunchProcess = fake.start
	return s, token, fake
}

// TestMCPLaunchRunRejectsInvalidInput は入力の検証が承認より先に行われ、
// 承認待ちが作られないことを確かめる。
func TestMCPLaunchRunRejectsInvalidInput(t *testing.T) {
	s, token, fake := mcpLaunchTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"URL なし", map[string]any{"urls": []string{}}},
		{"許可されていないホスト", map[string]any{"urls": []string{"https://evil.example.com/org/repo.git"}}},
		{"壊れた URL", map[string]any{"urls": []string{"https://github.com/org/repo.git?token=1"}}},
		{"agent が不正", map[string]any{"urls": []string{"https://github.com/org/repo.git"}, "agent": "bad agent"}},
		{"agent の remote 廃止", map[string]any{"urls": []string{"https://github.com/org/repo.git"}, "agent": "remote"}},
		{"none で authkey なし", map[string]any{"urls": []string{"https://github.com/org/repo.git"}, "agent": "none"}},
		{"remote は渡せない", map[string]any{"urls": []string{"https://github.com/org/repo.git"}, "remote": true}},
		{"cpus が範囲外", map[string]any{"urls": []string{"https://github.com/org/repo.git"}, "cpus": 999}},
	} {
		res := callMCPTool(t, session, "launch_run", tc.args)
		if !res.IsError {
			t.Errorf("%s: エラーにならなかった: %#v", tc.name, res.StructuredContent)
		}
		if list := s.approvals.list(); len(list) != 0 {
			t.Errorf("%s: 承認待ちが作られた: %+v", tc.name, list)
		}
	}
	if fake.calls.Load() != 0 {
		t.Errorf("起動が呼ばれた: %d 回", fake.calls.Load())
	}
}

// TestMCPLaunchRunRejectsRemoteArg は launch_run に remote を渡せないことを
// 確かめる。remote は hub が設定から自動で決める。
func TestMCPLaunchRunRejectsRemoteArg(t *testing.T) {
	s, token, fake := mcpLaunchTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	for _, remote := range []bool{true, false} {
		res := callMCPTool(t, session, "launch_run", map[string]any{
			"urls":   []string{"https://github.com/org/repo.git"},
			"remote": remote,
		})
		if !res.IsError {
			t.Errorf("remote=%v が受け付けられた: %#v", remote, res.StructuredContent)
		}
	}
	if list := s.approvals.list(); len(list) != 0 {
		t.Errorf("remote 指定で承認待ちが作られた: %+v", list)
	}
	if fake.calls.Load() != 0 {
		t.Errorf("remote 指定で起動が呼ばれた: %d 回", fake.calls.Load())
	}
}

// TestMCPLaunchRunAutoRemote は launch_run の remote login が Tailscale の
// auth key を取得できるかどうかで自動的に決まり、agent=none の検証にも
// その結果が使われることを確かめる。
func TestMCPLaunchRunAutoRemote(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	shortenMCPApprovalWait(t, 200*time.Millisecond)

	t.Run("auth key なしは remote 無効", func(t *testing.T) {
		s, token, fake := mcpLaunchTestServer(t)
		s.cfg.Remote = &config.RemotePolicy{AuthKeyEnv: "QUAGENT_TEST_MISSING_TS_AUTHKEY"}
		ts := httptest.NewServer(s.routes())
		defer ts.Close()
		session := connectMCP(t, ts.URL, token)

		out := mcpStructured(t, callMCPTool(t, session, "launch_run", map[string]any{
			"urls":  []string{"https://github.com/org/repo.git"},
			"agent": "claude",
		}))
		if out["status"] != mcpStatusPending {
			t.Fatalf("結果 = %v, want pending", out)
		}
		approvalID, _ := out["approval_id"].(string)
		view := waitMCPApproval(t, s)
		detail, _ := view.Summary["detail"].(map[string]any)
		if detail["remote"] != false {
			t.Errorf("承認詳細の remote = %v, want false", detail["remote"])
		}
		if !s.approvals.decideMCP(approvalID, approvalDecidedByWeb, true) {
			t.Fatal("許可の判断が通らない")
		}
		waitRegistered(t, "偽の起動", func() bool { return fake.calls.Load() == 1 })
		if fake.lastOpts.Remote {
			t.Errorf("auth key がないのに remote login が有効になった: %+v", fake.lastOpts)
		}
	})

	t.Run("auth key ありは remote 有効で none も起動できる", func(t *testing.T) {
		s, token, fake := mcpLaunchTestServer(t)
		keyPath := filepath.Join(t.TempDir(), "ts-authkey")
		if err := os.WriteFile(keyPath, []byte("tskey-auth-test\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		s.cfg.Remote = &config.RemotePolicy{AuthKeyFile: keyPath}
		ts := httptest.NewServer(s.routes())
		defer ts.Close()
		session := connectMCP(t, ts.URL, token)

		out := mcpStructured(t, callMCPTool(t, session, "launch_run", map[string]any{
			"urls":  []string{"https://github.com/org/repo.git"},
			"agent": "none",
		}))
		if out["status"] != mcpStatusPending {
			t.Fatalf("結果 = %v, want pending", out)
		}
		approvalID, _ := out["approval_id"].(string)
		view := waitMCPApproval(t, s)
		detail, _ := view.Summary["detail"].(map[string]any)
		if detail["remote"] != true {
			t.Errorf("承認詳細の remote = %v, want true", detail["remote"])
		}
		if !s.approvals.decideMCP(approvalID, approvalDecidedByWeb, true) {
			t.Fatal("許可の判断が通らない")
		}
		waitRegistered(t, "偽の起動", func() bool { return fake.calls.Load() == 1 })
		if fake.lastOpts.Agent != "none" || !fake.lastOpts.Remote {
			t.Errorf("none + remote login が渡っていない: %+v", fake.lastOpts)
		}
	})

	t.Run("none で auth key なしは理由が分かるエラー", func(t *testing.T) {
		s, token, fake := mcpLaunchTestServer(t)
		s.cfg.Remote = &config.RemotePolicy{AuthKeyEnv: "QUAGENT_TEST_MISSING_TS_AUTHKEY"}
		ts := httptest.NewServer(s.routes())
		defer ts.Close()
		session := connectMCP(t, ts.URL, token)

		res := callMCPTool(t, session, "launch_run", map[string]any{
			"urls":  []string{"https://github.com/org/repo.git"},
			"agent": "none",
		})
		if !res.IsError {
			t.Fatalf("エラーにならなかった: %#v", res.StructuredContent)
		}
		var text strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text.WriteString(tc.Text)
			}
		}
		got := text.String()
		if !strings.Contains(got, "remote login") || !strings.Contains(got, "auth key") ||
			!strings.Contains(got, "QUAGENT_TEST_MISSING_TS_AUTHKEY") {
			t.Errorf("エラー文に理由が無い: %q", got)
		}
		if list := s.approvals.list(); len(list) != 0 {
			t.Errorf("承認待ちが作られた: %+v", list)
		}
		if fake.calls.Load() != 0 {
			t.Errorf("起動が呼ばれた: %d 回", fake.calls.Load())
		}
	})
}

// TestLaunchApprovalDetailFields は承認詳細が全 14 キーを実値のまま返し、
// note を含めないこと、slice の nil (JSON null) と明示した空 (JSON []) を
// 区別することを固定する。
func TestLaunchApprovalDetailFields(t *testing.T) {
	keys := []string{
		"urls", "agent", "remote", "branch", "image", "cpus", "mem_mib",
		"tools", "with_tools", "without_tools", "allow", "local_head",
		"nested_virt", "pr_approval_off",
	}
	checkKeys := func(t *testing.T, got map[string]any) {
		t.Helper()
		if len(got) != len(keys) {
			t.Fatalf("詳細のキー数 = %d (%v), want %d", len(got), got, len(keys))
		}
		for _, k := range keys {
			if _, ok := got[k]; !ok {
				t.Errorf("詳細に %q が無い: %v", k, got)
			}
		}
		if _, ok := got["note"]; ok {
			t.Errorf("launchApprovalDetail が note を含んでいる: %v", got)
		}
	}
	rawValues := func(t *testing.T, got map[string]any) map[string]string {
		t.Helper()
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]json.RawMessage
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		res := map[string]string{}
		for k, v := range out {
			res[k] = string(v)
		}
		return res
	}

	t.Run("全項目ゼロ", func(t *testing.T) {
		got := launchApprovalDetail(launchRequest{})
		checkKeys(t, got)
		for _, k := range keys {
			v := got[k]
			switch k {
			case "urls", "with_tools", "without_tools", "allow":
				if !reflect.DeepEqual(v, []string(nil)) {
					t.Errorf("%s = %#v, want nil slice", k, v)
				}
			case "agent", "branch", "image", "tools":
				if v != "" {
					t.Errorf("%s = %#v, want 空文字", k, v)
				}
			case "remote", "local_head", "nested_virt", "pr_approval_off":
				if v != false {
					t.Errorf("%s = %#v, want false", k, v)
				}
			case "cpus", "mem_mib":
				if v != 0 {
					t.Errorf("%s = %#v, want 0", k, v)
				}
			}
		}
		raw := rawValues(t, got)
		for _, k := range []string{"urls", "with_tools", "without_tools", "allow"} {
			if raw[k] != "null" {
				t.Errorf("未指定の %s の JSON = %s, want null", k, raw[k])
			}
		}
	})

	t.Run("全項目指定とsliceの区別", func(t *testing.T) {
		req := launchRequest{
			URLs:          []string{"https://github.com/org/a.git", "https://github.com/org/b.git"},
			Agent:         "claude",
			Remote:        true,
			Branch:        "feat/x",
			Image:         "arch",
			CPUs:          4,
			MemMiB:        8192,
			Tools:         "all",
			WithTools:     []string{"github"},
			WithoutTools:  []string{},
			Allow:         []string{"example.com"},
			LocalHead:     true,
			NestedVirt:    true,
			PRApprovalOff: true,
		}
		got := launchApprovalDetail(req)
		checkKeys(t, got)
		want := map[string]any{
			"urls":            []string{"https://github.com/org/a.git", "https://github.com/org/b.git"},
			"agent":           "claude",
			"remote":          true,
			"branch":          "feat/x",
			"image":           "arch",
			"cpus":            4,
			"mem_mib":         8192,
			"tools":           "all",
			"with_tools":      []string{"github"},
			"without_tools":   []string{},
			"allow":           []string{"example.com"},
			"local_head":      true,
			"nested_virt":     true,
			"pr_approval_off": true,
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("詳細 = %#v, want %#v", got, want)
		}
		raw := rawValues(t, got)
		if raw["with_tools"] != `["github"]` {
			t.Errorf("with_tools の JSON = %s", raw["with_tools"])
		}
		if raw["without_tools"] != "[]" {
			t.Errorf("明示した空の without_tools の JSON = %s, want []", raw["without_tools"])
		}
	})
}

// TestMCPLaunchRunNoteOnlyWhenNonEmpty は MCP の note が非空のときだけ
// 承認詳細へ追加されることを固定する。
func TestMCPLaunchRunNoteOnlyWhenNonEmpty(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	shortenMCPApprovalWait(t, 2*time.Second)
	s, token, _ := mcpLaunchTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	result := make(chan *mcp.CallToolResult, 1)
	go func() {
		result <- callMCPTool(t, session, "launch_run", map[string]any{
			"urls": []string{"https://github.com/org/repo.git"},
			"note": "   ",
		})
	}()
	view := waitMCPApproval(t, s)
	detail, _ := view.Summary["detail"].(map[string]any)
	if v, ok := detail["note"]; ok {
		t.Errorf("空に正規化される note が承認詳細に追加された: %#v", v)
	}
	if !s.approvals.decideMCP(view.ID, approvalDecidedByWeb, false) {
		t.Fatal("拒否の判断が通らない")
	}
	<-result
}

// TestMCPLaunchRunDenied は拒否された起動が実行されないことを確かめる。
func TestMCPLaunchRunDenied(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	shortenMCPApprovalWait(t, 5*time.Second)
	s, token, fake := mcpLaunchTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	result := make(chan *mcp.CallToolResult, 1)
	go func() {
		result <- callMCPTool(t, session, "launch_run", map[string]any{
			"urls":  []string{"https://github.com/org/repo.git"},
			"agent": "opencode",
		})
	}()

	view := waitMCPApproval(t, s)
	if view.Kind != "mcp_launch" {
		t.Errorf("kind = %q, want mcp_launch", view.Kind)
	}
	summary, _ := view.Summary["summary"].(string)
	if !strings.Contains(summary, "github.com/org/repo") || !strings.Contains(summary, "agent=opencode") {
		t.Errorf("承認の概要が不正: %q", summary)
	}
	detail, _ := view.Summary["detail"].(map[string]any)
	if detail["agent"] != "opencode" || detail["local_head"] != false {
		t.Errorf("承認の詳細が不正: %v", detail)
	}
	if detail["urls"] == nil {
		t.Errorf("承認の詳細に urls が無い: %v", detail)
	}
	if view.Summary["token_name"] != "mcp-test" {
		t.Errorf("token_name = %v, want mcp-test", view.Summary["token_name"])
	}

	if !s.approvals.decideMCP(view.ID, approvalDecidedByWeb, false) {
		t.Fatal("拒否の判断が通らない")
	}
	out := mcpStructured(t, <-result)
	if out["status"] != mcpStatusDenied || out["approval_id"] != view.ID {
		t.Errorf("拒否の結果 = %v", out)
	}
	if fake.calls.Load() != 0 {
		t.Errorf("拒否されたのに起動が呼ばれた: %d 回", fake.calls.Load())
	}
	s.startupMu.Lock()
	entries := len(s.startups)
	s.startupMu.Unlock()
	if entries != 0 {
		t.Errorf("拒否されたのに起動ログができた: %d 件", entries)
	}
}

// TestMCPLaunchRunPendingThenApproved は、ツール呼び出しが先に pending を返し、
// あとから承認されると実行されて wait_approval が結果を返すことを確かめる。
func TestMCPLaunchRunPendingThenApproved(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	shortenMCPApprovalWait(t, 200*time.Millisecond)
	s, token, fake := mcpLaunchTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	// 判断を待たずに呼ぶと、待ち時間の後に pending が返る。
	out := mcpStructured(t, callMCPTool(t, session, "launch_run", map[string]any{
		"urls":       []string{"https://github.com/org/repo.git"},
		"mem_mib":    512,
		"local_head": true,
	}))
	if out["status"] != mcpStatusPending {
		t.Fatalf("1 回目の結果 = %v, want pending", out)
	}
	approvalID, _ := out["approval_id"].(string)
	if approvalID == "" {
		t.Fatalf("approval_id が無い: %v", out)
	}
	view := waitMCPApproval(t, s)
	if view.ID != approvalID {
		t.Fatalf("承認の ID = %q, want %q", view.ID, approvalID)
	}
	if fake.calls.Load() != 0 {
		t.Fatalf("承認前に起動が呼ばれた: %d 回", fake.calls.Load())
	}

	// あとから許可すると、待ち続けていた goroutine が実行する。
	if !s.approvals.decideMCP(approvalID, approvalDecidedByWeb, true) {
		t.Fatal("許可の判断が通らない")
	}
	waitRegistered(t, "偽の起動", func() bool { return fake.calls.Load() == 1 })

	res := mcpStructured(t, callMCPTool(t, session, "wait_approval", map[string]any{"approval_id": approvalID}))
	if res["status"] != mcpStatusStarted {
		t.Fatalf("wait_approval の結果 = %v, want started", res)
	}
	launchID, _ := res["launch_id"].(string)
	if launchID == "" || !strings.HasPrefix(launchID, launchIDPrefix) {
		t.Errorf("launch_id が不正: %v", res["launch_id"])
	}
	if res["startup_url"] != "/startup/"+launchID {
		t.Errorf("startup_url = %v, want /startup/%s", res["startup_url"], launchID)
	}
	if fake.calls.Load() != 1 {
		t.Errorf("起動の回数 = %d, want 1", fake.calls.Load())
	}
	if len(fake.lastOpts.URLs) != 1 || fake.lastOpts.URLs[0] != "https://github.com/org/repo.git" {
		t.Errorf("起動に渡した URL = %v", fake.lastOpts.URLs)
	}
	if fake.lastOpts.MemMiB != 512 || !fake.lastOpts.LocalHead {
		t.Errorf("起動に渡した選択肢 = %+v", fake.lastOpts)
	}

	// 起動ログの entry ができている (偽の子プロセスはすぐ終わるので失敗になる)。
	waitRegistered(t, "起動ログ", func() bool {
		return s.startupInfo(launchID).State != StartupStateUnavailable
	})
	if got := s.startupInfo(launchID).State; got != StartupStateFailed {
		t.Errorf("起動ログの状態 = %q, want failed (偽の子プロセスは登録前に終わる)", got)
	}
}

// TestMCPTerminateSessionApproved は承認されたセッション終了が quit を送り、
// 結果が terminated になることを確かめる。
func TestMCPTerminateSessionApproved(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	shortenMCPApprovalWait(t, 5*time.Second)
	s, token := mcpTestServer(t)
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	ch := fakeConsole(t, sess)
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	// 未知のセッションは承認を作らずにエラー。
	if res := callMCPTool(t, session, "terminate_session", map[string]any{"id": "nope"}); !res.IsError {
		t.Errorf("未知のセッションの terminate_session がエラーにならない")
	}
	if list := s.approvals.list(); len(list) != 0 {
		t.Errorf("未知のセッションで承認待ちが作られた: %+v", list)
	}

	result := make(chan *mcp.CallToolResult, 1)
	go func() {
		result <- callMCPTool(t, session, "terminate_session", map[string]any{"id": "r1"})
	}()
	view := waitMCPApproval(t, s)
	if view.Kind != "mcp_terminate" {
		t.Errorf("kind = %q, want mcp_terminate", view.Kind)
	}
	summary, _ := view.Summary["summary"].(string)
	if !strings.Contains(summary, "alpha") || !strings.Contains(summary, "/repo/a") {
		t.Errorf("承認の概要が不正: %q", summary)
	}
	if !s.approvals.decideMCP(view.ID, approvalDecidedByWeb, true) {
		t.Fatal("許可の判断が通らない")
	}
	out := mcpStructured(t, <-result)
	if out["status"] != mcpStatusTerminated || out["session_id"] != "r1" {
		t.Errorf("終了の結果 = %v", out)
	}
	select {
	case m := <-ch:
		if m.Type != "quit" {
			t.Errorf("送られたメッセージ = %+v, want quit", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("quit が送られない")
	}
}

// TestMCPTerminateSessionAlreadyFinished は、承認が届く前にセッションが
// 消えていたら already_finished を返すことを確かめる。
func TestMCPTerminateSessionAlreadyFinished(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	s, token := mcpTestServer(t)
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	ch := fakeConsole(t, sess)
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	// 承認依頼だけを作り、セッションを先に外してから許可する。
	pending := s.beginMCPApproval(mcpActionTerminate, "mcp-test", "セッションの終了: alpha (/repo/a)", nil)
	id := pending.ID()
	o := s.newMCPOutcome(id)
	go func() {
		<-pending.Done()
		s.resolveMCPOutcome(o, s.executeTerminate("r1"))
	}()
	s.reg.remove("r1")
	if !s.approvals.decideMCP(id, approvalDecidedByWeb, true) {
		t.Fatal("許可の判断が通らない")
	}
	out := mcpStructured(t, callMCPTool(t, session, "wait_approval", map[string]any{"approval_id": id}))
	if out["status"] != mcpStatusFinished || out["session_id"] != "r1" {
		t.Errorf("結果 = %v, want already_finished", out)
	}
	select {
	case m := <-ch:
		t.Errorf("終了済みのセッションに %+v が送られた", m)
	case <-time.After(200 * time.Millisecond):
	}
}

// TestMCPWaitApprovalUnknown は、知らない承認 ID が unknown になり、一覧に
// 残っている依頼は pending になることを確かめる。
func TestMCPWaitApprovalUnknown(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	s, token := mcpTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	out := mcpStructured(t, callMCPTool(t, session, "wait_approval", map[string]any{"approval_id": "mcp:unknown"}))
	if out["status"] != mcpStatusUnknown {
		t.Errorf("知らない ID の wait_approval = %v, want unknown", out)
	}

	// 一覧に残っている依頼 (結果の入れ物が無い) は pending。
	pending := s.beginMCPApproval(mcpActionLaunch, "mcp-test", "run の起動: github.com/org/repo (agent=opencode)", nil)
	out = mcpStructured(t, callMCPTool(t, session, "wait_approval", map[string]any{"approval_id": pending.ID()}))
	if out["status"] != mcpStatusPending || out["approval_id"] != pending.ID() {
		t.Errorf("保留中の ID の wait_approval = %v, want pending", out)
	}
	s.approvals.decideMCP(pending.ID(), approvalDecidedByWeb, false)
}

// TestMCPApprovalCreatedHook は承認依頼を作るたびにフックが 1 回ずつ呼ばれ、
// 作った依頼の写しが渡ることを確かめる。
func TestMCPApprovalCreatedHook(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	s, _ := mcpTestServer(t)
	var views []approvalView
	s.mcpApprovalCreated = func(v approvalView) { views = append(views, v) }

	first := s.beginMCPApproval(mcpActionLaunch, "token-a", "run の起動: github.com/org/repo (agent=opencode)",
		map[string]any{"urls": []string{"https://github.com/org/repo.git"}})
	second := s.beginMCPApproval(mcpActionTerminate, "token-b", "セッションの終了: alpha (/repo/a)", nil)

	if len(views) != 2 {
		t.Fatalf("フックの回数 = %d, want 2", len(views))
	}
	if views[0].ID != first.ID() || views[0].Kind != "mcp_launch" || views[0].Source != approvalSourceMCP {
		t.Errorf("1 回目の写しが不正: %+v", views[0])
	}
	if views[0].Summary["token_name"] != "token-a" || views[0].Deadline == "" {
		t.Errorf("1 回目の summary が不正: %v", views[0].Summary)
	}
	if views[1].ID != second.ID() || views[1].Kind != "mcp_terminate" {
		t.Errorf("2 回目の写しが不正: %+v", views[1])
	}
	s.approvals.decideMCP(first.ID(), approvalDecidedByWeb, false)
	s.approvals.decideMCP(second.ID(), approvalDecidedByWeb, false)
}

// TestMCPListAgentsAndExternalTools は list_agents と list_external_tools が
// hub に渡された一覧をそのまま返すことを確かめる。
func TestMCPListAgentsAndExternalTools(t *testing.T) {
	s, token := mcpTestServer(t)
	s.cfg.Agents = []AgentInfo{
		{Name: "opencode", Description: "VM 内で opencode を自動起動する", Default: true},
		{Name: "remote", Description: "外部のエージェントが SSH で接続する"},
	}
	s.cfg.ExternalTools = []config.ExternalTool{
		{Name: "github", Kind: config.ExternalToolMCP, Enabled: true},
		{Name: "docs", Kind: config.ExternalToolOpenAPI, Enabled: false},
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	agents := mcpStructured(t, callMCPTool(t, session, "list_agents", map[string]any{}))
	list, ok := agents["agents"].([]any)
	if !ok || len(list) != 2 {
		t.Fatalf("list_agents = %v, want 2 件", agents)
	}
	first, _ := list[0].(map[string]any)
	second, _ := list[1].(map[string]any)
	if first["name"] != "opencode" || first["default"] != true || first["description"] == "" {
		t.Errorf("1 件目 = %v", first)
	}
	if second["name"] != "remote" || second["default"] != false {
		t.Errorf("2 件目 = %v", second)
	}

	tools := mcpStructured(t, callMCPTool(t, session, "list_external_tools", map[string]any{}))
	tlist, ok := tools["tools"].([]any)
	if !ok || len(tlist) != 2 {
		t.Fatalf("list_external_tools = %v, want 2 件", tools)
	}
	tfirst, _ := tlist[0].(map[string]any)
	tsecond, _ := tlist[1].(map[string]any)
	if tfirst["name"] != "github" || tfirst["kind"] != config.ExternalToolMCP || tfirst["enabled"] != true {
		t.Errorf("ツール 1 件目 = %v", tfirst)
	}
	if tsecond["name"] != "docs" || tsecond["kind"] != config.ExternalToolOpenAPI || tsecond["enabled"] != false {
		t.Errorf("ツール 2 件目 = %v", tsecond)
	}
}

// TestMCPLaunchRunToolDelta は with_tools / without_tools の検証と、承認後に
// 起動の選択肢へ渡ることを確かめる。
func TestMCPLaunchRunToolDelta(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	shortenMCPApprovalWait(t, 200*time.Millisecond)
	s, token, fake := mcpLaunchTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	// tools との同時指定と、壊れた名前は承認を作らずにエラーになる。
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"tools と同時", map[string]any{"urls": []string{"https://github.com/org/repo.git"}, "tools": "all", "with_tools": []string{"github"}}},
		{"名前が不正", map[string]any{"urls": []string{"https://github.com/org/repo.git"}, "without_tools": []string{"bad name"}}},
	} {
		res := callMCPTool(t, session, "launch_run", tc.args)
		if !res.IsError {
			t.Errorf("%s: エラーにならなかった: %#v", tc.name, res.StructuredContent)
		}
	}
	if list := s.approvals.list(); len(list) != 0 {
		t.Fatalf("不正な入力で承認待ちが作られた: %+v", list)
	}

	out := mcpStructured(t, callMCPTool(t, session, "launch_run", map[string]any{
		"urls":          []string{"https://github.com/org/repo.git"},
		"with_tools":    []string{"github"},
		"without_tools": []string{"docs"},
	}))
	if out["status"] != mcpStatusPending {
		t.Fatalf("結果 = %v, want pending", out)
	}
	approvalID, _ := out["approval_id"].(string)
	view := waitMCPApproval(t, s)
	if view.ID != approvalID {
		t.Fatalf("承認の ID = %q, want %q", view.ID, approvalID)
	}
	detail, _ := view.Summary["detail"].(map[string]any)
	if wt, _ := detail["with_tools"].([]string); !reflect.DeepEqual(wt, []string{"github"}) {
		t.Errorf("承認の詳細の with_tools = %v", detail["with_tools"])
	}
	if !s.approvals.decideMCP(approvalID, approvalDecidedByWeb, true) {
		t.Fatal("許可の判断が通らない")
	}
	waitRegistered(t, "偽の起動", func() bool { return fake.calls.Load() == 1 })
	if len(fake.lastOpts.WithTools) != 1 || fake.lastOpts.WithTools[0] != "github" {
		t.Errorf("起動に渡した WithTools = %v", fake.lastOpts.WithTools)
	}
	if len(fake.lastOpts.WithoutTools) != 1 || fake.lastOpts.WithoutTools[0] != "docs" {
		t.Errorf("起動に渡した WithoutTools = %v", fake.lastOpts.WithoutTools)
	}
	if fake.lastOpts.Tools != "" {
		t.Errorf("Tools は空のはず: %q", fake.lastOpts.Tools)
	}
}

// TestMCPLaunchRunBranch は branch の検証と、承認後に起動の選択肢へ渡ることを
// 確かめる。
func TestMCPLaunchRunBranch(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	shortenMCPApprovalWait(t, 200*time.Millisecond)
	s, token, fake := mcpLaunchTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	res := callMCPTool(t, session, "launch_run", map[string]any{
		"urls": []string{"https://github.com/org/repo.git"}, "branch": "bad branch",
	})
	if !res.IsError {
		t.Errorf("壊れた branch がエラーにならなかった: %#v", res.StructuredContent)
	}
	if list := s.approvals.list(); len(list) != 0 {
		t.Fatalf("不正な入力で承認待ちが作られた: %+v", list)
	}

	out := mcpStructured(t, callMCPTool(t, session, "launch_run", map[string]any{
		"urls": []string{"https://github.com/org/repo.git"}, "branch": "feat/work",
	}))
	if out["status"] != mcpStatusPending {
		t.Fatalf("結果 = %v, want pending", out)
	}
	approvalID, _ := out["approval_id"].(string)
	view := waitMCPApproval(t, s)
	detail, _ := view.Summary["detail"].(map[string]any)
	if detail["branch"] != "feat/work" {
		t.Errorf("承認の詳細の branch = %v", detail["branch"])
	}
	if !s.approvals.decideMCP(approvalID, approvalDecidedByWeb, true) {
		t.Fatal("許可の判断が通らない")
	}
	waitRegistered(t, "偽の起動", func() bool { return fake.calls.Load() == 1 })
	if fake.lastOpts.Branch != "feat/work" {
		t.Errorf("起動に渡した Branch = %q", fake.lastOpts.Branch)
	}
}

// TestMCPLaunchRunQuestion は、質問で差し戻された起動が実行されず、結果に
// status=question と質問文が返ることと、note が承認の詳細に載ることを
// 確かめる。
func TestMCPLaunchRunQuestion(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	shortenMCPApprovalWait(t, 5*time.Second)
	s, token, fake := mcpLaunchTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	result := make(chan *mcp.CallToolResult, 1)
	go func() {
		result <- callMCPTool(t, session, "launch_run", map[string]any{
			"urls":  []string{"https://github.com/org/repo.git"},
			"agent": "opencode",
			"note":  "調査用に使います",
		})
	}()

	view := waitMCPApproval(t, s)
	detail, _ := view.Summary["detail"].(map[string]any)
	if detail["note"] != "調査用に使います" {
		t.Errorf("承認の詳細に note が無い: %v", detail)
	}
	if !s.approvals.questionMCP(view.ID, approvalDecidedByWeb, "何の作業に使いますか?") {
		t.Fatal("質問の決着が通らない")
	}
	out := mcpStructured(t, <-result)
	if out["status"] != mcpStatusQuestion || out["approval_id"] != view.ID ||
		out["question"] != "何の作業に使いますか?" {
		t.Errorf("質問の結果 = %v", out)
	}
	if fake.calls.Load() != 0 {
		t.Errorf("質問で差し戻されたのに起動が呼ばれた: %d 回", fake.calls.Load())
	}
}

// TestMCPLaunchRunPendingApprovalID は pending の結果に mcp: 形式の
// approval_id が付き、一覧上の ID と一致することを確かめる。
func TestMCPLaunchRunPendingApprovalID(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	shortenMCPApprovalWait(t, 10*time.Millisecond)
	s, token, fake := mcpLaunchTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	out := mcpStructured(t, callMCPTool(t, session, "launch_run", map[string]any{
		"urls": []string{"https://github.com/org/repo.git"},
	}))
	if out["status"] != mcpStatusPending {
		t.Fatalf("結果 = %v, want pending", out)
	}
	approvalID, _ := out["approval_id"].(string)
	if !strings.HasPrefix(approvalID, "mcp:") {
		t.Fatalf("pending の approval_id = %q, want mcp: で始まる", approvalID)
	}
	view := waitMCPApproval(t, s)
	if view.ID != approvalID {
		t.Fatalf("承認一覧の ID = %q, want %q", view.ID, approvalID)
	}
	again := mcpStructured(t, callMCPTool(t, session, "wait_approval", map[string]any{"approval_id": approvalID}))
	if again["status"] != mcpStatusPending || again["approval_id"] != approvalID {
		t.Errorf("wait_approval の pending = %v", again)
	}
	if fake.calls.Load() != 0 {
		t.Errorf("保留中なのに起動が呼ばれた: %d 回", fake.calls.Load())
	}
	if !s.approvals.decideMCP(approvalID, approvalDecidedByWeb, false) {
		t.Fatal("拒否の判断が通らない")
	}
}

// TestMCPLaunchRunExpired は承認されないまま期限を過ぎた起動が status=expired
// と approval_id を返し、起動されないことを確かめる。
func TestMCPLaunchRunExpired(t *testing.T) {
	shortenMCPTimeout(t, 50*time.Millisecond)
	shortenMCPApprovalWait(t, 3*time.Second)
	s, token, fake := mcpLaunchTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	out := mcpStructured(t, callMCPTool(t, session, "launch_run", map[string]any{
		"urls": []string{"https://github.com/org/repo.git"},
	}))
	if out["status"] != mcpStatusExpired {
		t.Fatalf("期限切れの結果 = %v, want expired", out)
	}
	approvalID, _ := out["approval_id"].(string)
	if !strings.HasPrefix(approvalID, "mcp:") {
		t.Errorf("期限切れの approval_id = %q, want mcp: で始まる", approvalID)
	}
	if fake.calls.Load() != 0 {
		t.Errorf("期限切れなのに起動が呼ばれた: %d 回", fake.calls.Load())
	}
	if list := s.approvals.list(); len(list) != 0 {
		t.Errorf("期限切れの依頼が一覧に残っている: %+v", list)
	}
	again := mcpStructured(t, callMCPTool(t, session, "wait_approval", map[string]any{"approval_id": approvalID}))
	if again["status"] != mcpStatusExpired || again["approval_id"] != approvalID {
		t.Errorf("wait_approval の期限切れ = %v", again)
	}
}

// TestMCPLaunchRunSpawnFailure は承認後の実行で子プロセスを起動できないとき、
// status=error と文言を構造化結果で返すことを確かめる。
func TestMCPLaunchRunSpawnFailure(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	shortenMCPApprovalWait(t, 5*time.Second)
	s, token, _ := mcpLaunchTestServer(t)
	s.cfg.LaunchProcess = func(string, launchOptions) (io.ReadCloser, func() error, error) {
		return nil, nil, errors.New("boom")
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	result := make(chan *mcp.CallToolResult, 1)
	go func() {
		result <- callMCPTool(t, session, "launch_run", map[string]any{
			"urls": []string{"https://github.com/org/repo.git"},
		})
	}()
	view := waitMCPApproval(t, s)
	if !s.approvals.decideMCP(view.ID, approvalDecidedByWeb, true) {
		t.Fatal("許可の判断が通らない")
	}
	out := mcpStructured(t, <-result)
	if out["status"] != mcpStatusError || out["error"] != "子プロセスを起動できない" {
		t.Errorf("起動失敗の結果 = %v, want status=error", out)
	}
	if out["launch_id"] != nil {
		t.Errorf("起動失敗なのに launch_id がある: %v", out)
	}
	s.startupMu.Lock()
	entries := len(s.startups)
	s.startupMu.Unlock()
	if entries != 1 {
		t.Errorf("起動ログの件数 = %d, want 1", entries)
	}
}

// TestMCPLaunchRunCapacityError は承認後の実行で同時起動の上限に達していたら、
// status=error と文言を構造化結果で返すことを確かめる。
func TestMCPLaunchRunCapacityError(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	shortenMCPApprovalWait(t, 5*time.Second)
	s, token, fake := mcpLaunchTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	result := make(chan *mcp.CallToolResult, 1)
	go func() {
		result <- callMCPTool(t, session, "launch_run", map[string]any{
			"urls": []string{"https://github.com/org/repo.git"},
		})
	}()
	view := waitMCPApproval(t, s)
	for i := 0; i < maxPendingLaunches; i++ {
		if !s.reserveLaunch(fmt.Sprintf("launch-pending-%d", i)) {
			t.Fatalf("上限前の予約 %d 件目が通らない", i+1)
		}
	}
	if !s.approvals.decideMCP(view.ID, approvalDecidedByWeb, true) {
		t.Fatal("許可の判断が通らない")
	}
	out := mcpStructured(t, <-result)
	if out["status"] != mcpStatusError || out["error"] != "同時に起動できる件数の上限に達している" {
		t.Errorf("上限超過の結果 = %v, want status=error", out)
	}
	if fake.calls.Load() != 0 {
		t.Errorf("上限超過なのに起動が呼ばれた: %d 回", fake.calls.Load())
	}
}

// TestMCPTerminateSessionSendFailure は承認後の終了で quit を送れないとき、
// status=error と文言・session_id を構造化結果で返すことを確かめる。
func TestMCPTerminateSessionSendFailure(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	shortenMCPApprovalWait(t, 5*time.Second)
	s, token := mcpTestServer(t)
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.Console = filepath.Join(t.TempDir(), "missing.sock")
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	result := make(chan *mcp.CallToolResult, 1)
	go func() {
		result <- callMCPTool(t, session, "terminate_session", map[string]any{"id": "r1"})
	}()
	view := waitMCPApproval(t, s)
	if !s.approvals.decideMCP(view.ID, approvalDecidedByWeb, true) {
		t.Fatal("許可の判断が通らない")
	}
	out := mcpStructured(t, <-result)
	if out["status"] != mcpStatusError || out["error"] != "エージェントを終了できない" || out["session_id"] != "r1" {
		t.Errorf("終了失敗の結果 = %v, want status=error", out)
	}
}

// TestMCPTerminateSessionQuestion は終了依頼に質問で差し戻されたとき、
// status=question と質問文を返し、quit を送らないことを確かめる。
func TestMCPTerminateSessionQuestion(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	shortenMCPApprovalWait(t, 5*time.Second)
	s, token := mcpTestServer(t)
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	ch := fakeConsole(t, sess)
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	result := make(chan *mcp.CallToolResult, 1)
	go func() {
		result <- callMCPTool(t, session, "terminate_session", map[string]any{"id": "r1"})
	}()
	view := waitMCPApproval(t, s)
	if !s.approvals.questionMCP(view.ID, approvalDecidedByWeb, "本当に終了しますか?") {
		t.Fatal("質問の決着が通らない")
	}
	out := mcpStructured(t, <-result)
	if out["status"] != mcpStatusQuestion || out["approval_id"] != view.ID ||
		out["question"] != "本当に終了しますか?" {
		t.Errorf("質問の結果 = %v", out)
	}
	select {
	case m := <-ch:
		t.Errorf("質問で差し戻されたのに %+v が送られた", m)
	case <-time.After(200 * time.Millisecond):
	}
}
