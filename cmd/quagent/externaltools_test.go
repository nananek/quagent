package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/exttool"
)

func boolPtr(v bool) *bool { return &v }

func selectionConfig() *config.Config {
	return &config.Config{
		ToolServers: map[string]config.ToolServer{
			"openapi-a": {URL: "http://127.0.0.1:1"},
			"openapi-b": {URL: "http://127.0.0.1:1", Enabled: boolPtr(false)},
		},
		MCPServers: map[string]config.MCPServer{
			"mcp-a": {URL: "http://127.0.0.1:1/mcp"},
			"mcp-b": {URL: "http://127.0.0.1:1/mcp", Enabled: boolPtr(false)},
		},
	}
}

func TestResolveToolSelection(t *testing.T) {
	cfg := selectionConfig()

	// 既定は enabled のものだけ。
	got, err := resolveToolSelection(cfg, nil, false, nil, nil)
	if err != nil || strings.Join(got, ",") != "mcp-a,openapi-a" {
		t.Fatalf("default = %v, %v", got, err)
	}
	// with / without でセッションごとに足し引きできる。
	got, err = resolveToolSelection(cfg, nil, false, []string{"mcp-b"}, []string{"openapi-a"})
	if err != nil || strings.Join(got, ",") != "mcp-a,mcp-b" {
		t.Fatalf("with/without = %v, %v", got, err)
	}
	// 明示選択は enabled を上書きする。空なら 1 つも渡さない。
	got, err = resolveToolSelection(cfg, []string{"openapi-b"}, true, nil, nil)
	if err != nil || strings.Join(got, ",") != "openapi-b" {
		t.Fatalf("explicit = %v, %v", got, err)
	}
	got, err = resolveToolSelection(cfg, []string{}, true, nil, nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("none = %v, %v", got, err)
	}
	// 設定に無い名前はエラー。
	if _, err := resolveToolSelection(cfg, []string{"nope"}, true, nil, nil); err == nil {
		t.Fatal("不明な名前が通った")
	}
	if _, err := resolveToolSelection(cfg, nil, false, []string{"nope"}, nil); err == nil {
		t.Fatal("不明な --with-tool が通った")
	}
	// tool_servers と mcp_servers で名前が重なったらエラー。
	dup := &config.Config{
		ToolServers: map[string]config.ToolServer{"same": {URL: "http://x"}},
		MCPServers:  map[string]config.MCPServer{"same": {URL: "http://x/mcp"}},
	}
	if _, err := resolveToolSelection(dup, nil, false, nil, nil); err == nil {
		t.Fatal("重複名が通った")
	}
}

func TestLoadExternalToolsBothKinds(t *testing.T) {
	// OpenAPI の上流。
	openapi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/openapi.json" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"openapi": "3.0.0",
				"info":    map[string]any{"title": "t", "version": "1"},
				"paths": map[string]any{
					"/ping": map[string]any{
						"get": map[string]any{"operationId": "ping", "responses": map[string]any{"200": map[string]any{"description": "ok"}}},
					},
				},
			})
			return
		}
		_, _ = w.Write([]byte("pong"))
	}))
	defer openapi.Close()

	// MCP の上流。
	upstream := mcp.NewServer(&mcp.Implementation{Name: "up", Version: "0"}, nil)
	mcp.AddTool(upstream, &mcp.Tool{Name: "echo", Description: "echo"},
		func(ctx context.Context, req *mcp.CallToolRequest, in struct {
			Text string `json:"text"`
		}) (*mcp.CallToolResult, struct {
			Text string `json:"text"`
		}, error) {
			return nil, in, nil
		})
	mcpSrv := httptest.NewServer(mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return upstream },
		&mcp.StreamableHTTPOptions{Stateless: true}))
	defer mcpSrv.Close()

	cfg := &config.Config{
		ToolServers: map[string]config.ToolServer{"oa": {URL: openapi.URL}},
		MCPServers:  map[string]config.MCPServer{"mc": {URL: mcpSrv.URL + "/mcp"}},
	}
	registry := exttool.NewRegistry(false, nil)
	defer registry.Close()
	if err := applyToolSelection(registry, cfg, []string{"oa", "mc"}, func(string) {}); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, info := range registry.List() {
		names = append(names, info.Name)
	}
	if strings.Join(names, ",") != "mc__echo,oa__ping" {
		t.Fatalf("tools = %v", names)
	}
	res, err := registry.Call(context.Background(), "mc__echo", json.RawMessage(`{"text":"hi"}`))
	if err != nil || res.IsError {
		t.Fatalf("mcp call = %+v, %v", res, err)
	}
	res, err = registry.Call(context.Background(), "oa__ping", nil)
	if err != nil || res.IsError {
		t.Fatalf("openapi call = %+v, %v", res, err)
	}

	// 選択を外すと両方消える。
	if err := applyToolSelection(registry, cfg, nil, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if len(registry.List()) != 0 {
		t.Fatalf("選択解除後も残っている: %+v", registry.List())
	}
}
