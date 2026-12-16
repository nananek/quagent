package mcpproxy

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nananek/quagent/internal/config"
)

type echoIn struct {
	Text string `json:"text"`
}

func upstreamServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "upstream", Version: "0.1.0"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "echo.text", Description: "echo back"},
		func(ctx context.Context, req *mcp.CallToolRequest, in echoIn) (*mcp.CallToolResult, echoIn, error) {
			return nil, in, nil
		})
	return s
}

// TestHelperProcess は stdio テスト用に自分自身を MCP サーバーとして動かす。
func TestHelperProcess(t *testing.T) {
	if os.Getenv("QUAGENT_MCP_HELPER") != "1" {
		return
	}
	if got := os.Getenv("HELPER_SECRET"); got != "s3cret" {
		// env の ${VAR} 展開が効いていないと、ツール名を変えて知らせる。
		s := mcp.NewServer(&mcp.Implementation{Name: "upstream", Version: "0.1.0"}, nil)
		mcp.AddTool(s, &mcp.Tool{Name: "bad_env"},
			func(ctx context.Context, req *mcp.CallToolRequest, in echoIn) (*mcp.CallToolResult, echoIn, error) {
				return nil, in, nil
			})
		_ = s.Run(context.Background(), &mcp.StdioTransport{})
		os.Exit(0)
	}
	_ = upstreamServer().Run(context.Background(), &mcp.StdioTransport{})
	os.Exit(0)
}

func callEcho(t *testing.T, srv *Server, toolName string) string {
	t.Helper()
	for _, tool := range srv.Tools() {
		if tool.Name != toolName {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		res, err := tool.Call(ctx, json.RawMessage(`{"text":"hello"}`))
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError {
			t.Fatalf("is_error: %+v", res.Content)
		}
		b, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	t.Fatalf("ツール %q が無い: %v", toolName, srv.ToolNames())
	return ""
}

func TestLoadHTTPWithAuth(t *testing.T) {
	t.Setenv("UPSTREAM_KEY", "key-123")
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return upstreamServer()
	}, &mcp.StreamableHTTPOptions{Stateless: true})
	var gotAuth, gotUA string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotUA = r.Header.Get("User-Agent")
		if gotAuth != "Bearer key-123" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	srv, err := Load(ctx, "docs", config.MCPServer{
		URL: ts.URL + "/mcp", SecretEnv: "UPSTREAM_KEY",
	}, func(string) {}, "quagent-test")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	if names := srv.ToolNames(); len(names) != 1 || names[0] != "docs__echo_text" {
		t.Fatalf("tools = %v", names)
	}
	if out := callEcho(t, srv, "docs__echo_text"); !strings.Contains(out, "hello") {
		t.Fatalf("result = %s", out)
	}
	if gotAuth != "Bearer key-123" || gotUA != "quagent-test" {
		t.Fatalf("auth=%q ua=%q", gotAuth, gotUA)
	}
}

func TestLoadUnixSocketWithAuthAndPath(t *testing.T) {
	t.Setenv("UPSTREAM_KEY", "key-123")
	// socket 接続では環境変数のプロキシを経由しないことも確かめる。
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return upstreamServer()
	}, &mcp.StreamableHTTPOptions{Stateless: true})
	var gotAuth, gotUA, gotHost, gotPath string
	socket := filepath.Join(t.TempDir(), "mcp.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srvHTTP := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotUA = r.Header.Get("User-Agent")
		gotHost = r.Host
		gotPath = r.URL.Path
		if gotAuth != "Bearer key-123" || gotPath != "/custom" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		handler.ServeHTTP(w, r)
	})}
	go srvHTTP.Serve(ln)
	defer srvHTTP.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	srv, err := Load(ctx, "local", config.MCPServer{
		Socket: socket, Path: "custom", SecretEnv: "UPSTREAM_KEY",
	}, func(string) {}, "quagent-test")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	if names := srv.ToolNames(); len(names) != 1 || names[0] != "local__echo_text" {
		t.Fatalf("tools = %v", names)
	}
	if out := callEcho(t, srv, "local__echo_text"); !strings.Contains(out, "hello") {
		t.Fatalf("result = %s", out)
	}
	if gotAuth != "Bearer key-123" || gotUA != "quagent-test" || gotHost != "localhost" || gotPath != "/custom" {
		t.Fatalf("auth=%q ua=%q host=%q path=%q", gotAuth, gotUA, gotHost, gotPath)
	}
}

func TestLoadStdioWithEnvExpansion(t *testing.T) {
	t.Setenv("MY_HELPER_SECRET", "s3cret")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	srv, err := Load(ctx, "local", config.MCPServer{
		Command: []string{os.Args[0], "-test.run=TestHelperProcess"},
		Env: map[string]string{
			"QUAGENT_MCP_HELPER": "1",
			"HELPER_SECRET":      "${MY_HELPER_SECRET}",
		},
	}, func(string) {}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	if names := srv.ToolNames(); len(names) != 1 || names[0] != "local__echo_text" {
		t.Fatalf("tools = %v (env 展開が効いていない可能性)", names)
	}
	if out := callEcho(t, srv, "local__echo_text"); !strings.Contains(out, "hello") {
		t.Fatalf("result = %s", out)
	}
}

func TestLoadValidation(t *testing.T) {
	ctx := context.Background()
	cases := []config.MCPServer{
		{},
		{URL: "https://example.com/mcp", Command: []string{"x"}},
		{URL: "https://example.com/mcp", Socket: "/run/mcp.sock"},
		{Socket: "/run/mcp.sock", Command: []string{"x"}},
		{URL: "ftp://example.com/mcp"},
		{URL: "https://user" + ":pass@example.com/mcp"},
		{URL: "https://example.com/mcp", Path: "/mcp"},
		{URL: "https://example.com/mcp", Env: map[string]string{"K": "V"}},
		{Socket: "relative.sock"},
		{Socket: "/run/mcp.sock", Path: "/mcp?x=1"},
		{Socket: "/run/mcp.sock", Env: map[string]string{"K": "V"}},
		{Command: []string{"x"}, Path: "/mcp"},
		{Command: []string{"x"}, SecretEnv: "K"},
	}
	for i, cfg := range cases {
		if _, err := Load(ctx, "srv", cfg, nil, ""); err == nil {
			t.Errorf("case %d: エラーにならなかった: %+v", i, cfg)
		}
	}
	if _, err := Load(ctx, "bad__name", config.MCPServer{URL: "https://example.com/mcp"}, nil, ""); err == nil {
		t.Error("不正なサーバー名が通った")
	}
}

func TestRelayStderrDrainsLongLines(t *testing.T) {
	input := strings.Repeat("x", maxStderrLine+100) + "\nafter\n"
	var logs []string
	relayStderr("srv", strings.NewReader(input), func(s string) { logs = append(logs, s) })
	if len(logs) != 2 || !strings.HasSuffix(logs[1], ": after") {
		t.Fatalf("logs = %q", logs)
	}
	if len(logs[0]) > maxStderrLine+64 {
		t.Fatalf("長い行が上限を超えた: %d", len(logs[0]))
	}
}

func TestBoundedReadCloser(t *testing.T) {
	body := &boundedReadCloser{rc: io.NopCloser(strings.NewReader("0123456789X")), remaining: 10}
	b, err := io.ReadAll(body)
	if err == nil {
		t.Fatal("上限を超えた本文がエラーにならなかった")
	}
	if string(b) != "0123456789" {
		t.Fatalf("上限まで読めた本文 = %q", b)
	}
}

func TestToolCallAfterCloseReturnsError(t *testing.T) {
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return upstreamServer() },
		&mcp.StreamableHTTPOptions{Stateless: true})
	ts := httptest.NewServer(handler)
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv, err := Load(ctx, "local", config.MCPServer{URL: ts.URL + "/mcp"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	tools := srv.Tools()
	if len(tools) != 1 {
		t.Fatalf("tools = %d", len(tools))
	}
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := tools[0].Call(ctx, json.RawMessage(`{"text":"hi"}`)); err == nil {
		t.Fatal("Close 後の古いツール呼び出しがエラーにならなかった")
	}
}
