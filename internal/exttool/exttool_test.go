package exttool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func textTool(name, text string) Tool {
	return Tool{
		Name:        name,
		Description: name + " description",
		Call: func(ctx context.Context, args json.RawMessage) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: text + " " + string(args)}},
			}, nil
		},
	}
}

func TestRegistryReplaceListCall(t *testing.T) {
	r := NewRegistry(false, nil)
	if err := r.Replace(&Set{Tools: []Tool{textTool("srv__echo", "hi")}}); err != nil {
		t.Fatal(err)
	}
	list := r.List()
	if len(list) != 1 || list[0].Name != "srv__echo" {
		t.Fatalf("list = %+v", list)
	}
	if string(list[0].InputSchema) != `{"type":"object","properties":{}}` {
		t.Fatalf("schema = %s", list[0].InputSchema)
	}
	res, err := r.Call(context.Background(), "srv__echo", json.RawMessage(`{"a":1}`))
	if err != nil || res.IsError {
		t.Fatalf("call = %+v, %v", res, err)
	}
	if got := res.Content[0].(*mcp.TextContent).Text; got != `hi {"a":1}` {
		t.Fatalf("text = %q", got)
	}

	// 差し替えると前のツールは消える (セッションごとの選択)。
	if err := r.Replace(&Set{Tools: []Tool{textTool("other__x", "yo")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Call(context.Background(), "srv__echo", nil); !errors.Is(err, ErrUnknownTool) {
		t.Fatalf("差し替え前のツールが呼べた: %v", err)
	}
	if len(r.List()) != 1 || r.List()[0].Name != "other__x" {
		t.Fatalf("list after replace = %+v", r.List())
	}
}

func TestRegistryReplaceValidationKeepsOld(t *testing.T) {
	r := NewRegistry(false, nil)
	if err := r.Replace(&Set{Tools: []Tool{textTool("srv__echo", "hi")}}); err != nil {
		t.Fatal(err)
	}
	bad := textTool("bad name!", "x")
	if err := r.Replace(&Set{Tools: []Tool{bad}}); err == nil {
		t.Fatal("不正な名前が通った")
	}
	if len(r.List()) != 1 || r.List()[0].Name != "srv__echo" {
		t.Fatalf("検証失敗で一覧が変わった: %+v", r.List())
	}
	dup := &Set{Tools: []Tool{textTool("a__x", "1"), textTool("a__x", "2")}}
	if err := r.Replace(dup); err == nil {
		t.Fatal("重複名が通った")
	}
}

func TestRegistryDLPBlocksSecretArgs(t *testing.T) {
	called := false
	tool := textTool("srv__send", "sent")
	tool.Call = func(ctx context.Context, args json.RawMessage) (*mcp.CallToolResult, error) {
		called = true
		return &mcp.CallToolResult{}, nil
	}
	r := NewRegistry(true, nil)
	if err := r.Replace(&Set{Tools: []Tool{tool}}); err != nil {
		t.Fatal(err)
	}
	res, err := r.Call(context.Background(), "srv__send",
		json.RawMessage(`{"key":"`+"AKIA"+`IOSFODNN7EXAMPLE"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || called {
		t.Fatalf("DLP で止まらなかった: %+v called=%v", res, called)
	}
}

func TestRegistryCallErrorAndTooLarge(t *testing.T) {
	boom := textTool("srv__boom", "")
	boom.Call = func(ctx context.Context, args json.RawMessage) (*mcp.CallToolResult, error) {
		return nil, errors.New("boom")
	}
	big := textTool("srv__big", strings.Repeat("x", maxResultBytes+1))
	r := NewRegistry(false, nil)
	if err := r.Replace(&Set{Tools: []Tool{boom, big}}); err != nil {
		t.Fatal(err)
	}
	res, err := r.Call(context.Background(), "srv__boom", nil)
	if err != nil || !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "boom") {
		t.Fatalf("boom = %+v, %v", res, err)
	}
	res, err = r.Call(context.Background(), "srv__big", nil)
	if err != nil || !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "too large") {
		t.Fatalf("big = isError=%v, %v", res.IsError, err)
	}
}

func TestToolNameSanitizesAndUniquifies(t *testing.T) {
	if got := ToolName("srv", "search.docs/v2"); got != "srv__search_docs_v2" {
		t.Fatalf("ToolName = %q", got)
	}
	long := ToolName("srv", strings.Repeat("a", 100))
	if len(long) != MaxToolName {
		t.Fatalf("long = %q (%d)", long, len(long))
	}
	if len(opencodeMCPToolPrefix)+len(long) > maxProviderToolName {
		t.Fatalf("OpenCode の接頭辞を足すと上限を超える: %q (%d)", opencodeMCPToolPrefix+long, len(opencodeMCPToolPrefix)+len(long))
	}
	r := NewRegistry(false, nil)
	if err := r.Replace(&Set{Tools: []Tool{textTool(strings.Repeat("a", MaxToolName+1), "")}}); err == nil {
		t.Fatal("MaxToolName を超える外部ツール名が通った")
	}
	taken := map[string]bool{"srv__x": true}
	if got := UniqueName(taken, "srv__x"); got != "srv__x_2" {
		t.Fatalf("UniqueName = %q", got)
	}
	if ValidServerName("a__b") || ValidServerName("-x") || !ValidServerName("itojuku-1") {
		t.Fatal("ValidServerName が不正")
	}
}

func TestRegistryAttachFollowsReplace(t *testing.T) {
	r := NewRegistry(false, nil)
	if err := r.Replace(&Set{Tools: []Tool{textTool("srv__echo", "hi")}}); err != nil {
		t.Fatal(err)
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	r.Attach(server)
	// 差し替えがパニックなく登録へ追随することだけ確かめる
	// (実際の公開は mcpsrv のテストで見る)。
	if err := r.Replace(&Set{}); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryDLPBlocksJSONEscapedSecretArgs(t *testing.T) {
	called := false
	tool := textTool("srv__send", "sent")
	tool.Call = func(ctx context.Context, args json.RawMessage) (*mcp.CallToolResult, error) {
		called = true
		return &mcp.CallToolResult{}, nil
	}
	r := NewRegistry(true, nil)
	if err := r.Replace(&Set{Tools: []Tool{tool}}); err != nil {
		t.Fatal(err)
	}
	args := json.RawMessage(`{"key":"\u0041` + "KIA" + `IOSFODNN7EXAMPLE"}`)
	res, err := r.Call(context.Background(), "srv__send", args)
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || called {
		t.Fatalf("JSON エスケープした秘密が DLP を通った: %+v called=%v", res, called)
	}
}

func TestRegistryReplaceCancelsInflightCall(t *testing.T) {
	started := make(chan struct{})
	tool := textTool("srv__wait", "")
	tool.Call = func(ctx context.Context, args json.RawMessage) (*mcp.CallToolResult, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	r := NewRegistry(false, nil)
	if err := r.Replace(&Set{Tools: []Tool{tool}}); err != nil {
		t.Fatal(err)
	}
	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, _ := r.Call(context.Background(), "srv__wait", nil)
		done <- res
	}()
	<-started
	if err := r.Replace(&Set{}); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-done:
		if res == nil || !res.IsError {
			t.Fatalf("result = %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("選択解除で実行中呼び出しが止まらなかった")
	}
}

func TestRegistryCallConcurrencyLimit(t *testing.T) {
	var current, peak atomic.Int32
	tool := textTool("srv__work", "")
	tool.Call = func(ctx context.Context, args json.RawMessage) (*mcp.CallToolResult, error) {
		n := current.Add(1)
		for {
			old := peak.Load()
			if n <= old || peak.CompareAndSwap(old, n) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		current.Add(-1)
		return &mcp.CallToolResult{}, nil
	}
	r := NewRegistry(false, nil)
	if err := r.Replace(&Set{Tools: []Tool{tool}}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range maxConcurrentCalls * 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = r.Call(context.Background(), "srv__work", nil)
		}()
	}
	wg.Wait()
	if got := peak.Load(); got > maxConcurrentCalls {
		t.Fatalf("同時実行数 = %d、上限 %d", got, maxConcurrentCalls)
	}
}

func TestRegistryCapsMetadataAndSanitizesLogs(t *testing.T) {
	var logs []string
	tool := textTool("srv__boom", "")
	tool.Title = strings.Repeat("t", maxTitleBytes+100)
	tool.Description = strings.Repeat("d", maxDescriptionBytes+100)
	tool.Call = func(ctx context.Context, args json.RawMessage) (*mcp.CallToolResult, error) {
		return nil, errors.New("boom\x1b[31m\nfake")
	}
	r := NewRegistry(false, func(s string) { logs = append(logs, s) })
	if err := r.Replace(&Set{Tools: []Tool{tool}}); err != nil {
		t.Fatal(err)
	}
	info := r.List()[0]
	if len(info.Title) > maxTitleBytes || len(info.Description) > maxDescriptionBytes {
		t.Fatalf("metadata が上限を超えた: title=%d description=%d", len(info.Title), len(info.Description))
	}
	if _, err := r.Call(context.Background(), "srv__boom", nil); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(logs, "\n")
	if strings.ContainsAny(joined, "\x1b\r") || strings.Count(joined, "\n") != 0 {
		t.Fatalf("ログが無害化されていない: %q", joined)
	}
}

func TestRegistrySchemaErrorEscapesControlChars(t *testing.T) {
	raw, err := json.Marshal(map[string]any{"type": "x\u001b[31m\nforged"})
	if err != nil {
		t.Fatal(err)
	}
	r := NewRegistry(false, nil)
	err = r.Replace(&Set{Tools: []Tool{{
		Name:        "srv__bad",
		InputSchema: raw,
		Call: func(ctx context.Context, args json.RawMessage) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{}, nil
		},
	}}})
	if err == nil {
		t.Fatal("不正な schema type が通った")
	}
	if strings.ContainsAny(err.Error(), "\x1b\n\r") {
		t.Fatalf("エラー文に制御文字が残った: %q", err.Error())
	}
}
