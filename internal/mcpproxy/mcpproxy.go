// Package mcpproxy は外部の MCP サーバーへ host がクライアントとして接続し、
// そのツールをセッションへ中継する。接続先は Streamable HTTP の URL、
// Unix domain socket 上の Streamable HTTP、host 上で起動する stdio
// コマンドのどれか。guest は上流へ直接つながず、認証の秘密も guest には
// 渡らない。
package mcpproxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/exttool"
)

const (
	// maxToolsPerServer は 1 台の上流から受け付けるツール数の上限。
	maxToolsPerServer   = 128
	maxEventBytes       = 4 << 20
	maxResponseBytes    = 16 << 20
	maxStderrLine       = 64 << 10
	maxSchemaBytes      = 256 << 10
	maxTotalSchemaBytes = 4 << 20
)

var errResponseTooLarge = errors.New("MCP サーバーの応答が大きすぎる")

// Server は接続済みの上流 MCP サーバー 1 台。
type Server struct {
	name    string
	mu      sync.Mutex
	session *mcp.ClientSession
	tools   []exttool.Tool
	logf    func(string)
}

// Load は上流へ接続し、ツール一覧を取得して中継用の形に変換する。
// userAgent が空でなければ、HTTP 接続のリクエストで固定する
// (header_policy が有効なときに呼び出し側が渡す)。
func Load(ctx context.Context, name string, cfg config.MCPServer, logf func(string), userAgent string) (*Server, error) {
	if !exttool.ValidServerName(name) {
		return nil, fmt.Errorf("mcp_servers の名前は英数字・- ・_ だけ ('__' を含まない): %q", name)
	}
	if logf == nil {
		logf = func(string) {}
	}
	transport, err := makeTransport(name, cfg, logf, userAgent)
	if err != nil {
		return nil, err
	}
	// sampling / roots / elicitation は広告しない。上流から host の LLM や
	// ファイルへ触る経路は作らず、ツール呼び出しだけを中継する。
	client := mcp.NewClient(
		&mcp.Implementation{Name: "quagent", Version: "0.1.0"},
		&mcp.ClientOptions{
			Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
			Capabilities: &mcp.ClientCapabilities{},
		},
	)
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return nil, fmt.Errorf("mcp_servers.%s: 接続できない: %w", name, err)
	}
	s := &Server{name: name, session: session, logf: logf}
	if err := s.loadTools(ctx); err != nil {
		_ = session.Close()
		return nil, fmt.Errorf("mcp_servers.%s: %w", name, err)
	}
	return s, nil
}

func makeTransport(name string, cfg config.MCPServer, logf func(string), userAgent string) (mcp.Transport, error) {
	hasURL := strings.TrimSpace(cfg.URL) != ""
	hasSocket := cfg.UsesSocket()
	hasCommand := len(cfg.Command) > 0
	destinations := 0
	for _, has := range []bool{hasURL, hasSocket, hasCommand} {
		if has {
			destinations++
		}
	}
	if destinations != 1 {
		return nil, fmt.Errorf("mcp_servers.%s: url / socket / command のどれか 1 つを指定する", name)
	}
	if hasCommand {
		if strings.TrimSpace(cfg.Path) != "" {
			return nil, fmt.Errorf("mcp_servers.%s: path は socket 接続のときだけ指定する", name)
		}
		if cfg.NeedsAuth() {
			return nil, fmt.Errorf("mcp_servers.%s: command 接続では secret_* は使えない (env の ${VAR} 展開で渡す)", name)
		}
		return commandTransport(name, cfg, logf)
	}
	if len(cfg.Env) > 0 {
		return nil, fmt.Errorf("mcp_servers.%s: env は command 接続のときだけ指定する", name)
	}

	var endpoint string
	var next http.RoundTripper
	if hasSocket {
		socket := cfg.SocketPath()
		if !exttool.ValidUnixSocketPath(socket) {
			return nil, fmt.Errorf("mcp_servers.%s: socket は絶対パス、~/...、@名前 の抽象ソケットのどれかにする: %q", name, cfg.Socket)
		}
		path, err := exttool.HTTPPath(cfg.Path)
		if err != nil {
			return nil, fmt.Errorf("mcp_servers.%s: %w", name, err)
		}
		if path == "" {
			path = "/mcp"
		}
		// socket が実際の接続先で、localhost は Host ヘッダーとしてだけ使う。
		endpoint = "http://localhost" + path
		next = exttool.UnixHTTPTransport(socket)
	} else {
		if strings.TrimSpace(cfg.Path) != "" {
			return nil, fmt.Errorf("mcp_servers.%s: path は socket 接続のときだけ指定する (url 接続では url にパスを書く)", name)
		}
		u, err := url.Parse(strings.TrimSpace(cfg.URL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("mcp_servers.%s: url は http(s) の URL にする: %q", name, cfg.URL)
		}
		if u.User != nil {
			return nil, fmt.Errorf("mcp_servers.%s: url に認証情報を埋め込まない (secret_* を使う)", name)
		}
		endpoint = u.String()
		next = &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
		}
	}
	header, value, err := auth(cfg)
	if err != nil {
		return nil, fmt.Errorf("mcp_servers.%s: 秘密を取り出せない: %w", name, err)
	}
	// セッションは長く張るため、全体のタイムアウトは付けず、接続と
	// レスポンスヘッダまでだけを絞る。呼び出しごとの上限は exttool が持つ。
	httpClient := &http.Client{
		Transport: &authTransport{
			next:      next,
			header:    header,
			value:     value,
			userAgent: userAgent,
		},
	}
	return &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           httpClient,
		DisableStandaloneSSE: true,
		MaxEventSize:         maxEventBytes,
	}, nil
}

func auth(cfg config.MCPServer) (header, value string, err error) {
	v, err := cfg.AuthValue()
	if err != nil || v == "" {
		return "", "", err
	}
	return cfg.HeaderName(), v, nil
}

// authTransport は認証ヘッダと User-Agent を host 側で付ける。
type authTransport struct {
	next      http.RoundTripper
	header    string
	value     string
	userAgent string
}

func (t *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	if t.header != "" {
		req.Header.Set(t.header, t.value)
	}
	if t.userAgent != "" {
		req.Header.Set("User-Agent", t.userAgent)
	}
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.ContentLength > maxResponseBytes {
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, errResponseTooLarge
	}
	if resp.Body != nil {
		resp.Body = &boundedReadCloser{rc: resp.Body, remaining: maxResponseBytes}
	}
	return resp, nil
}

// boundedReadCloser は上限を超えた本文を読み切らずにエラーにする。
type boundedReadCloser struct {
	rc        io.ReadCloser
	remaining int64
}

func (b *boundedReadCloser) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		var one [1]byte
		n, err := b.rc.Read(one[:])
		if n > 0 {
			return 0, errResponseTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.rc.Read(p)
	b.remaining -= int64(n)
	return n, err
}

func (b *boundedReadCloser) Close() error { return b.rc.Close() }

func commandTransport(name string, cfg config.MCPServer, logf func(string)) (mcp.Transport, error) {
	cmd := exec.Command(cfg.Command[0], cfg.Command[1:]...)
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	env := os.Environ()
	keys := make([]string, 0, len(cfg.Env))
	for k := range cfg.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		// ${VAR} は host の環境変数で展開する。秘密を設定ファイルへ
		// 直書きせず、guest にも渡さずに済む。
		env = append(env, k+"="+os.ExpandEnv(cfg.Env[k]))
	}
	cmd.Env = env
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp_servers.%s: stderr を取れない: %w", name, err)
	}
	go relayStderr(name, stderr, logf)
	return &mcp.CommandTransport{
		Command:           cmd,
		TerminateDuration: 2 * time.Second,
		MaxLineLength:     maxEventBytes,
	}, nil
}

func relayStderr(name string, r io.Reader, logf func(string)) {
	reader := bufio.NewReaderSize(r, 4096)
	var line []byte
	flush := func() {
		text := strings.TrimSpace(stripControl(string(line)))
		if text != "" {
			logf(fmt.Sprintf("MCP サーバー %s: %s", name, text))
		}
		line = line[:0]
	}
	for {
		chunk, err := reader.ReadSlice('\n')
		if len(line) < maxStderrLine {
			room := maxStderrLine - len(line)
			if len(chunk) > room {
				chunk = chunk[:room]
			}
			line = append(line, chunk...)
		}
		// 長い行でも読み捨てて排出し続ける。止めると stderr の
		// パイプが詰まって上流プロセス自体が止まる。
		if err == bufio.ErrBufferFull {
			continue
		}
		if len(line) > 0 {
			flush()
		}
		if err != nil {
			return
		}
	}
}

// stripControl は上流プロセスの stderr から制御文字を落とす
// (ホスト端末へのエスケープ注入を防ぐ)。
func stripControl(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || !unicode.IsControl(r) {
			return r
		}
		return -1
	}, s)
}

func (s *Server) loadTools(ctx context.Context) error {
	taken := map[string]bool{}
	totalSchemaBytes := 0
	for tool, err := range s.session.Tools(ctx, nil) {
		if err != nil {
			return fmt.Errorf("ツール一覧を取得できない: %w", err)
		}
		if len(s.tools) >= maxToolsPerServer {
			return fmt.Errorf("ツールが多すぎる (上限 %d 個)", maxToolsPerServer)
		}
		schema, err := json.Marshal(tool.InputSchema)
		if err != nil {
			return fmt.Errorf("ツール %q の入力スキーマを読めない: %w", tool.Name, err)
		}
		if len(schema) > maxSchemaBytes {
			return fmt.Errorf("ツール %q の入力スキーマが大きすぎる (%d バイト、上限 %d バイト)", tool.Name, len(schema), maxSchemaBytes)
		}
		totalSchemaBytes += len(schema)
		if totalSchemaBytes > maxTotalSchemaBytes {
			return fmt.Errorf("入力スキーマの合計が大きすぎる (上限 %d バイト)", maxTotalSchemaBytes)
		}
		name := exttool.UniqueName(taken, exttool.ToolName(s.name, tool.Name))
		taken[name] = true
		upstream := tool.Name
		description := tool.Description
		if description == "" {
			description = upstream
		}
		s.tools = append(s.tools, exttool.Tool{
			Name:        name,
			Title:       tool.Title,
			Description: description,
			InputSchema: schema,
			Call: func(ctx context.Context, args json.RawMessage) (*mcp.CallToolResult, error) {
				return s.callTool(ctx, upstream, args)
			},
		})
	}
	if len(s.tools) == 0 {
		return fmt.Errorf("ツールが 1 つも無い")
	}
	sort.Slice(s.tools, func(i, j int) bool { return s.tools[i].Name < s.tools[j].Name })
	return nil
}

// Tools は中継するツールを返す。
func (s *Server) Tools() []exttool.Tool { return s.tools }

// ToolNames は中継するツール名を並べて返す。
func (s *Server) ToolNames() []string {
	names := make([]string, 0, len(s.tools))
	for _, tool := range s.tools {
		names = append(names, tool.Name)
	}
	return names
}

func (s *Server) callTool(ctx context.Context, name string, args json.RawMessage) (*mcp.CallToolResult, error) {
	s.mu.Lock()
	sess := s.session
	s.mu.Unlock()
	if sess == nil {
		return nil, errors.New("MCP サーバーは閉じている")
	}
	return sess.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
}

// Close は上流とのセッションを閉じる (stdio の場合はプロセスも終わる)。
func (s *Server) Close() error {
	s.mu.Lock()
	sess := s.session
	s.session = nil
	s.mu.Unlock()
	if sess == nil {
		return nil
	}
	return sess.Close()
}
