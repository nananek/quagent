package mcpsrv

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/exttool"
	"github.com/nananek/quagent/internal/headerpolicy"
	"github.com/nananek/quagent/internal/netns"
	"github.com/nananek/quagent/internal/pr"
)

type dummyApplier struct{}

func (dummyApplier) SetGrants([]netns.Grant) error                         { return nil }
func (dummyApplier) SetRelaxations(map[string]headerpolicy.HostRule) error { return nil }

type testPublisher struct {
	res  pr.Result
	err  error
	last *pr.Request
}

func (p testPublisher) Publish(req pr.Request) (pr.Result, error) {
	if p.last != nil {
		*p.last = req
	}
	return p.res, p.err
}

func TestDescribe(t *testing.T) {
	cases := []struct {
		res  access.Result
		want string
	}{
		{
			res:  access.Result{Status: access.Approved, Auto: true},
			want: "Approved without review",
		},
		{
			res:  access.Result{Status: access.Approved, Kind: access.Once, ExpiresAt: "12:00:00"},
			want: "Approved for new connections until 12:00:00",
		},
		{
			res:  access.Result{Status: access.Approved, Kind: access.Session},
			want: "Approved for the rest of this session",
		},
		{
			res:  access.Result{Status: access.Denied},
			want: "Denied by the reviewer",
		},
		{
			res:  access.Result{Status: access.Question},
			want: "The reviewer has a question",
		},
		{
			res:  access.Result{Status: access.TimedOut},
			want: "timeout, not an explicit denial",
		},
		{
			res:  access.Result{Status: access.Pending},
			want: "Still waiting for the reviewer",
		},
	}

	for _, c := range cases {
		out := describe(c.res)
		if !strings.Contains(out.Message, c.want) {
			t.Errorf("describe(%+v).Message = %q, want containing %q", c.res, out.Message, c.want)
		}
	}
}

// TestApprovalDescriptionsDoNotExposeTimeouts は、承認まわりの説明文に
// 設定可能な時間の値や固定の分数を含めないことを確かめる。
func TestApprovalDescriptionsDoNotExposeTimeouts(t *testing.T) {
	msgs := []string{
		describe(access.Result{Status: access.Denied}).Message,
		describe(access.Result{Status: access.TimedOut}).Message,
		describeRelaxation(access.Result{Status: access.Denied}).Message,
		describeRelaxation(access.Result{Status: access.TimedOut}).Message,
		instructions,
	}
	for _, msg := range msgs {
		for _, forbidden := range []string{"10 minutes", "10m0s", "2m0s", "30s", "10 分"} {
			if strings.Contains(msg, forbidden) {
				t.Errorf("文言に時間の値 %q が含まれている: %q", forbidden, msg)
			}
		}
	}
	if denied := describe(access.Result{Status: access.Denied}).Message; !strings.Contains(denied, "cooldown") {
		t.Errorf("拒否文言にクールダウンの案内が無い: %q", denied)
	}
	if timedOut := describe(access.Result{Status: access.TimedOut}).Message; !strings.Contains(timedOut, "did not respond in time") {
		t.Errorf("タイムアウト文言が変わっている: %q", timedOut)
	}
}

func TestNonNil(t *testing.T) {
	var nilSlice []string
	if got := nonNil(nilSlice); got == nil || len(got) != 0 {
		t.Errorf("nonNil(nil) = %#v, want empty non-nil slice", got)
	}

	nonEmpty := []int{1, 2, 3}
	if got := nonNil(nonEmpty); len(got) != 3 {
		t.Errorf("nonNil(nonEmpty) = %#v, want slice of len 3", got)
	}
}

func TestHandlerToolsIntegration(t *testing.T) {
	tmpDir := t.TempDir()
	alwaysFile := filepath.Join(tmpDir, "always.json")
	mgr, err := access.NewManager(dummyApplier{}, alwaysFile)
	if err != nil {
		t.Fatal(err)
	}

	// 自動承認のドメインを登録
	if err := mgr.Preallow([]string{"trusted.com"}); err != nil {
		t.Fatal(err)
	}

	var logs []string
	logf := func(s string) {
		logs = append(logs, s)
	}
	var lastReq pr.Request
	pub := testPublisher{
		res:  pr.Result{Created: true, Signed: 2, URL: "https://github.com/org/repo/pull/1"},
		last: &lastReq,
	}

	h := Handler(mgr, pub, logf, nil)
	srv := httptest.NewServer(h)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             srv.URL + "/mcp",
		DisableStandaloneSSE: true,
	}

	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("client.Connect failed: %v", err)
	}
	defer session.Close()

	// 1. ListTools
	toolsRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	toolNames := map[string]bool{}
	for _, tool := range toolsRes.Tools {
		toolNames[tool.Name] = true
	}
	expectedTools := []string{
		"request_network_access",
		"wait_network_access",
		"release_network_access",
		"list_network_access",
		"create_pull_request",
	}
	for _, expected := range expectedTools {
		if !toolNames[expected] {
			t.Errorf("missing tool %q", expected)
		}
	}

	// create_pull_request の入力ではタイトルと本文を必須にする。本文を渡し忘れた
	// 呼び出しが素通りして空本文の PR ができるのを、スキーマの段階で防ぐ。
	for _, tool := range toolsRes.Tools {
		if tool.Name != "create_pull_request" {
			continue
		}
		schema, ok := tool.InputSchema.(map[string]any)
		if !ok {
			t.Fatalf("create_pull_request の入力スキーマが読めない: %#v", tool.InputSchema)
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
		for _, key := range []string{"branch", "title", "body"} {
			if !required[key] {
				t.Errorf("create_pull_request の必須項目に %q が無い: %v", key, schema["required"])
			}
		}
		if required["draft"] {
			t.Errorf("draft を必須にしている: %v", schema["required"])
		}
		if required["from_branch"] {
			t.Errorf("from_branch を必須にしている: %v", schema["required"])
		}
	}

	// 2. request_network_access (auto-approved domain)
	reqCall, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "request_network_access",
		Arguments: map[string]any{
			"domains": []string{"trusted.com"},
			"reason":  "testing auto approve",
		},
	})
	if err != nil {
		t.Fatalf("CallTool request_network_access failed: %v", err)
	}
	if reqCall.IsError {
		t.Fatalf("request_network_access returned error: %v", reqCall.Content)
	}

	// 3. list_network_access
	listCall, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "list_network_access",
	})
	if err != nil {
		t.Fatalf("CallTool list_network_access failed: %v", err)
	}
	if listCall.IsError {
		t.Fatalf("list_network_access returned error: %v", listCall.Content)
	}

	// 4. release_network_access
	relCall, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "release_network_access",
		Arguments: map[string]any{
			"domains": []string{"trusted.com"},
		},
	})
	if err != nil {
		t.Fatalf("CallTool release_network_access failed: %v", err)
	}
	if relCall.IsError {
		t.Fatalf("release_network_access returned error: %v", relCall.Content)
	}

	// 5. create_pull_request
	prCall, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "create_pull_request",
		Arguments: map[string]any{
			"repo":        "api",
			"branch":      "feature/test",
			"title":       "Test PR",
			"body":        "PR body",
			"from_branch": "existing-pr",
			"draft":       true,
			"note":        "回答です",
		},
	})
	if err != nil {
		t.Fatalf("CallTool create_pull_request failed: %v", err)
	}
	if prCall.IsError {
		t.Fatalf("create_pull_request returned error: %v", prCall.Content)
	}
	if lastReq.Draft == nil || !*lastReq.Draft {
		t.Errorf("draft が Publisher に渡っていない: %+v", lastReq)
	}
	if lastReq.Repo != "api" {
		t.Errorf("repo が Publisher に渡っていない: %+v", lastReq)
	}
	if lastReq.FromBranch != "existing-pr" {
		t.Errorf("from_branch が Publisher に渡っていない: %+v", lastReq)
	}
	if lastReq.Note != "回答です" {
		t.Errorf("note が Publisher に渡っていない: %+v", lastReq)
	}
	if len(logs) == 0 || !strings.Contains(logs[0], "PR を作成") {
		t.Errorf("expected log message for PR creation, got %v", logs)
	}
}

func TestHandlerExternalTools(t *testing.T) {
	registry := exttool.NewRegistry(false, nil)
	if err := registry.Replace(&exttool.Set{Tools: []exttool.Tool{{
		Name:        "srv__echo",
		Description: "echo",
		Call: func(ctx context.Context, args json.RawMessage) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(args)}}}, nil
		},
	}}}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(Handler(nil, nil, func(string) {}, registry))
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: ts.URL + "/mcp", DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tool := range tools.Tools {
		if tool.Name == "srv__echo" {
			found = true
		}
	}
	if !found {
		t.Fatalf("外部ツールが一覧に無い: %+v", tools.Tools)
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "srv__echo", Arguments: map[string]any{"text": "hi"},
	})
	if err != nil || res.IsError {
		t.Fatalf("call = %+v, %v", res, err)
	}

	// セッションの選択を外すと MCP の一覧からも消える。
	if err := registry.Replace(&exttool.Set{}); err != nil {
		t.Fatal(err)
	}
	tools, err = session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name == "srv__echo" {
			t.Fatal("差し替え後も外部ツールが残っている")
		}
	}
}

func TestRelaxationToolsIntegration(t *testing.T) {
	tmpDir := t.TempDir()
	alwaysFile := filepath.Join(tmpDir, "always.json")
	mgr, err := access.NewManager(dummyApplier{}, alwaysFile)
	if err != nil {
		t.Fatal(err)
	}

	h := Handler(mgr, testPublisher{}, func(string) {}, nil)
	ts := httptest.NewServer(h)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             ts.URL + "/mcp",
		DisableStandaloneSSE: true,
	}
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer session.Close()

	// 非同期で承認する goroutine
	go func() {
		for {
			pending := mgr.PendingRelaxations()
			if len(pending) > 0 {
				_ = mgr.DecideRelaxation(pending[0].ID, access.Decision{Status: access.Approved, Kind: access.Once})
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	// 1. request_header_relaxation
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "request_header_relaxation",
		Arguments: map[string]any{
			"host":       "api.github.com",
			"headers":    []string{"Authorization"},
			"methods":    []string{"POST"},
			"allow_body": true,
			"reason":     "Need to push changes",
		},
	})
	if err != nil {
		t.Fatalf("CallTool request_header_relaxation failed: %v", err)
	}
	if res.IsError {
		t.Fatalf("request_header_relaxation returned error: %v", res.Content)
	}

	// 1b. wait_header_relaxation
	waitRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "wait_header_relaxation",
		Arguments: map[string]any{
			"request_id": 1,
		},
	})
	if err != nil {
		t.Fatalf("CallTool wait_header_relaxation failed: %v", err)
	}
	if waitRes.IsError {
		t.Fatalf("wait_header_relaxation returned error: %v", waitRes.Content)
	}

	// 2. list_header_relaxations
	listRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "list_header_relaxations",
	})
	if err != nil {
		t.Fatalf("CallTool list_header_relaxations failed: %v", err)
	}
	if listRes.IsError {
		t.Fatalf("list_header_relaxations returned error: %v", listRes.Content)
	}

	// 3. release_header_relaxation
	relRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "release_header_relaxation",
		Arguments: map[string]any{
			"host": "api.github.com",
		},
	})
	if err != nil {
		t.Fatalf("CallTool release_header_relaxation failed: %v", err)
	}
	if relRes.IsError {
		t.Fatalf("release_header_relaxation returned error: %v", relRes.Content)
	}

	// 4. release 後は一覧が空
	listAfter, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "list_header_relaxations",
	})
	if err != nil {
		t.Fatal(err)
	}
	if listAfter.IsError {
		t.Fatal(listAfter.Content)
	}
}

// TestDescribeRelaxation は、動的緩和の説明が接続許可と取り違えない道具名を
// 案内し、緩和には無いドメインのクールダウンを書かないことを確かめる。
func TestDescribeRelaxation(t *testing.T) {
	pending := describeRelaxation(access.Result{Status: access.Pending})
	if !strings.Contains(pending.Message, "wait_header_relaxation") {
		t.Errorf("pending が wait_header_relaxation を案内しない: %q", pending.Message)
	}
	if strings.Contains(pending.Message, "wait_network_access") {
		t.Errorf("pending が接続許可の道具を案内する: %q", pending.Message)
	}

	question := describeRelaxation(access.Result{Status: access.Question})
	if !strings.Contains(question.Message, "request_header_relaxation") {
		t.Errorf("question が request_header_relaxation を案内しない: %q", question.Message)
	}

	denied := describeRelaxation(access.Result{Status: access.Denied})
	if strings.Contains(denied.Message, "cooldown") {
		t.Errorf("緩和に無いクールダウンを書いている: %q", denied.Message)
	}

	// 通常の接続許可は従来どおり
	if net := describe(access.Result{Status: access.Pending}); !strings.Contains(net.Message, "wait_network_access") {
		t.Errorf("接続許可が wait_network_access を案内しない: %q", net.Message)
	}
	if net := describe(access.Result{Status: access.Denied}); !strings.Contains(net.Message, "cooldown") {
		t.Errorf("接続許可のクールダウンが消えた: %q", net.Message)
	}
}

// TestCreatePullRequestBranchUsage は create_pull_request の応答にブランチの
// 使用状況が載ることと、上限エラーが区別できる文面で返ることを確かめる。
func TestCreatePullRequestBranchUsage(t *testing.T) {
	call := func(t *testing.T, pub testPublisher) *mcp.CallToolResult {
		t.Helper()
		h := Handler(nil, pub, func(string) {}, nil)
		srv := httptest.NewServer(h)
		defer srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
		session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", DisableStandaloneSSE: true}, nil)
		if err != nil {
			t.Fatalf("client.Connect failed: %v", err)
		}
		defer session.Close()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "create_pull_request",
			Arguments: map[string]any{"branch": "feature", "title": "t", "body": "b"},
		})
		if err != nil {
			t.Fatalf("CallTool failed: %v", err)
		}
		return res
	}

	// 成功時は使用状況が構造化出力に載る。
	res := call(t, testPublisher{res: pr.Result{Created: true, URL: "https://example.com/pr/1", BranchesUsed: 3, BranchesLimit: 10, BranchesRemaining: 7}})
	if res.IsError {
		t.Fatalf("create_pull_request returned error: %v", res.Content)
	}
	var out pr.Result
	raw, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("構造化出力を読めない: %v", err)
	}
	if out.BranchesUsed != 3 || out.BranchesLimit != 10 || out.BranchesRemaining != 7 {
		t.Errorf("使用状況が返っていない: %+v", out)
	}

	// 上限エラーは通常のエラーと区別できる文面で返る。
	res = call(t, testPublisher{
		res: pr.Result{BranchesUsed: 10, BranchesLimit: 10, BranchesRemaining: 0},
		err: &pr.BranchLimitError{Limit: 10},
	})
	if !res.IsError {
		t.Fatalf("上限エラーが成功扱いになった: %v", res.Content)
	}
	var text string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	if !strings.Contains(text, "上限") {
		t.Errorf("上限エラーと分からない文面: %s", text)
	}
}

// TestCreatePullRequestQuestion は質問で差し戻された依頼がエラーではなく
// status=question と質問文つきの結果で返ることを確かめる。
func TestCreatePullRequestQuestion(t *testing.T) {
	var logs []string
	var lastReq pr.Request
	pub := testPublisher{
		res:  pr.Result{Status: pr.StatusQuestion, Question: "根拠は?", BranchesUsed: 1, BranchesLimit: 10, BranchesRemaining: 9},
		last: &lastReq,
	}
	h := Handler(nil, pub, func(s string) { logs = append(logs, s) }, nil)
	srv := httptest.NewServer(h)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatalf("client.Connect failed: %v", err)
	}
	defer session.Close()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "create_pull_request",
		Arguments: map[string]any{"branch": "feature", "title": "t", "body": "b", "note": "回答です"},
	})
	if err != nil {
		t.Fatalf("CallTool failed: %v", err)
	}
	if res.IsError {
		t.Fatalf("質問がエラー扱いになった: %v", res.Content)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var out pr.Result
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("構造化出力を読めない: %v", err)
	}
	if out.Status != pr.StatusQuestion || out.Question != "根拠は?" {
		t.Errorf("質問の結果 = %+v", out)
	}
	if lastReq.Note != "回答です" {
		t.Errorf("note = %q", lastReq.Note)
	}
	if len(logs) == 0 || !strings.Contains(logs[0], "質問が返った") || strings.Contains(logs[0], "PR を作成") {
		t.Errorf("質問時のログ = %v", logs)
	}
}
