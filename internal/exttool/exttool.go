// Package exttool は外部ツール (OpenAPI のツールサーバーと MCP サーバー) を
// セッションごとに差し替えられる一覧として保持し、組み込み MCP サーバーと
// remote agent 用 CLI の両方へ同じツールを公開する。
package exttool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nananek/quagent/internal/contentguard"
)

const (
	// NameSep はサーバー名とツール名の区切り。
	NameSep = "__"
	// MaxTools は 1 セッションへ渡す外部ツールの上限。
	MaxTools = 256
	// opencodeMCPToolPrefix は OpenCode が MCP サーバー quagent のツールへ付ける接頭辞。
	// codemode:false ではツールは quagent_<name> の直接ツールとしてプロバイダーへ渡る。
	opencodeMCPToolPrefix = "quagent_"
	// maxProviderToolName は OpenAI / Anthropic などの function name の上限。
	maxProviderToolName = 64
	// MaxToolName は MCP クライアントが共通して受け付ける名前の長さ。
	// OpenCode の接頭辞を足しても maxProviderToolName に収まるようにする。
	MaxToolName = maxProviderToolName - len(opencodeMCPToolPrefix)

	maxSchemaBytes      = 256 << 10
	maxResultBytes      = 4 << 20
	maxTitleBytes       = 256
	maxDescriptionBytes = 16 << 10
	maxConcurrentCalls  = 16
	callTimeout         = 2 * time.Minute
)

var (
	serverNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	toolNamePattern   = regexp.MustCompile(fmt.Sprintf(`^[A-Za-z0-9_-]{1,%d}$`, MaxToolName))
	unsafeNameChars   = regexp.MustCompile(`[^A-Za-z0-9_-]+`)
)

// ValidServerName は設定のサーバー名として使えるかを返す。ツール名の前置きに
// なるため、区切りの "__" は含められない。
func ValidServerName(name string) bool {
	return serverNamePattern.MatchString(name) && !strings.Contains(name, NameSep)
}

// ToolName はサーバー名と上流のツール名から、セッション内での名前を作る。
// 上流の名前にある使えない文字は "_" に寄せ、長さも上限内に収める。
func ToolName(server, upstream string) string {
	id := strings.Trim(unsafeNameChars.ReplaceAllString(upstream, "_"), "_")
	if id == "" {
		id = "tool"
	}
	name := server + NameSep + id
	if len(name) > MaxToolName {
		name = name[:MaxToolName]
	}
	return name
}

// UniqueName は既にある名前と重ならないよう、必要なら連番を付ける。
func UniqueName(taken map[string]bool, name string) string {
	if !taken[name] {
		return name
	}
	for i := 2; ; i++ {
		suffix := fmt.Sprintf("_%d", i)
		base := name
		if len(base)+len(suffix) > MaxToolName {
			base = base[:MaxToolName-len(suffix)]
		}
		if candidate := base + suffix; !taken[candidate] {
			return candidate
		}
	}
}

// Tool は外部ツール 1 件。Call は上流への呼び出しを host 側で行う。
type Tool struct {
	Name        string
	Title       string
	Description string
	InputSchema json.RawMessage
	Call        func(ctx context.Context, args json.RawMessage) (*mcp.CallToolResult, error)
}

// Info は CLI へ返すツール 1 件の説明。
type Info struct {
	Name        string          `json:"name"`
	Title       string          `json:"title,omitempty"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// Set は 1 セッション分として読み込んだ外部ツールと、その後始末。
type Set struct {
	Tools   []Tool
	Closers []io.Closer
}

// Close は上流との接続 (MCP セッションや stdio プロセス) を閉じる。
func (s *Set) Close() error {
	if s == nil {
		return nil
	}
	var errs []error
	for _, c := range s.Closers {
		if c != nil {
			errs = append(errs, c.Close())
		}
	}
	s.Closers = nil
	return errors.Join(errs...)
}

// Registry は現在セッションへ渡している外部ツールを保持する。Replace で
// 一覧を丸ごと差し替えられるため、同じ VM のままエージェントを再起動する
// ときに渡すサーバーを選び直せる。
type Registry struct {
	mu        sync.RWMutex
	tools     map[string]Tool
	closers   []io.Closer
	server    *mcp.Server
	dlp       bool
	scanner   *contentguard.DLPScanner
	logf      func(string)
	genCtx    context.Context
	genCancel context.CancelFunc
	sem       chan struct{}
}

// NewRegistry は空のレジストリを作る。dlp が true なら、呼び出し引数を
// Content Guard で検査してから上流へ送る (外部ツールも egress の一種のため)。
func NewRegistry(dlp bool, logf func(string)) *Registry {
	if logf == nil {
		logf = func(string) {}
	}
	genCtx, genCancel := context.WithCancel(context.Background())
	return &Registry{
		tools:   map[string]Tool{},
		dlp:     dlp,
		scanner: contentguard.NewDLPScanner(),
		logf: func(s string) {
			// 上流のエラー文などが混ざるため、ホスト端末への
			// エスケープ注入や偽ログ行を防ぐ。
			logf(SanitizeLogText(s))
		},
		genCtx:    genCtx,
		genCancel: genCancel,
		sem:       make(chan struct{}, maxConcurrentCalls),
	}
}

// SanitizeLogText はログ 1 行として安全な形にする (制御文字を空白へ寄せる)。
func SanitizeLogText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || !unicode.IsControl(r) {
			return r
		}
		return ' '
	}, s)
}

// Attach は組み込み MCP サーバーへ現在のツールを登録し、以後の Replace でも
// 登録を追随させる。
func (r *Registry) Attach(server *mcp.Server) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.server = server
	for _, tool := range r.tools {
		r.addLocked(tool)
	}
}

func (r *Registry) addLocked(tool Tool) {
	if r.server == nil {
		return
	}
	name := tool.Name
	r.server.AddTool(&mcp.Tool{
		Name:        name,
		Title:       tool.Title,
		Description: tool.Description,
		InputSchema: tool.InputSchema,
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return r.Call(ctx, name, req.Params.Arguments)
	})
}

// Replace は渡すツールを set へ差し替える。検証に失敗したら現在のままにする。
// 差し替え前の上流接続は閉じる。
func (r *Registry) Replace(set *Set) error {
	if set == nil {
		set = &Set{}
	}
	if len(set.Tools) > MaxTools {
		return fmt.Errorf("外部ツールが多すぎる (%d 個、上限 %d 個)", len(set.Tools), MaxTools)
	}
	tools := make(map[string]Tool, len(set.Tools))
	for _, tool := range set.Tools {
		normalized, err := normalize(tool)
		if err != nil {
			return err
		}
		if _, dup := tools[normalized.Name]; dup {
			return fmt.Errorf("外部ツール名が重複している: %q", normalized.Name)
		}
		tools[normalized.Name] = normalized
	}

	r.mu.Lock()
	oldTools, oldClosers, oldCancel := r.tools, r.closers, r.genCancel
	r.tools, r.closers = tools, set.Closers
	r.genCtx, r.genCancel = context.WithCancel(context.Background())
	set.Closers = nil
	if r.server != nil {
		var removed []string
		for name := range oldTools {
			if _, ok := tools[name]; !ok {
				removed = append(removed, name)
			}
		}
		if len(removed) > 0 {
			r.server.RemoveTools(removed...)
		}
		for _, tool := range tools {
			r.addLocked(tool)
		}
	}
	r.mu.Unlock()

	// 選択を外したツールの実行中呼び出しも止める (OpenAPI のように
	// 接続を閉じるだけでは止まらない経路があるため)。
	if oldCancel != nil {
		oldCancel()
	}
	return (&Set{Closers: oldClosers}).Close()
}

// Close は現在の上流接続を閉じ、一覧を空にする。
func (r *Registry) Close() error {
	return r.Replace(&Set{})
}

// List は現在渡しているツールを名前順に返す。
func (r *Registry) List() []Info {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Info, 0, len(r.tools))
	for _, tool := range r.tools {
		out = append(out, Info{
			Name:        tool.Name,
			Title:       tool.Title,
			Description: tool.Description,
			InputSchema: tool.InputSchema,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ErrUnknownTool は現在セッションへ渡されていないツールを呼んだときのエラー。
var ErrUnknownTool = errors.New("そのツールはこのセッションに渡されていない")

// Call はツールを 1 回呼ぶ。上流のエラーはプロトコルエラーではなく
// IsError の結果として返し、MCP 経由でも CLI 経由でも同じ形にする。
func (r *Registry) Call(ctx context.Context, name string, args json.RawMessage) (*mcp.CallToolResult, error) {
	r.mu.RLock()
	tool, ok := r.tools[name]
	genCtx := r.genCtx
	r.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %q (quagent tool list で確認する)", ErrUnknownTool, name)
	}
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	if r.dlp {
		if detected, pattern, masked := r.scanner.InspectText(dlpScanText(args)); detected {
			r.logf(fmt.Sprintf("Content Guard: ツール %s の引数で %s を検知して遮断 (%s)", name, pattern, masked))
			return errorResult("Content Guard blocked this tool call: arguments contain %s", pattern), nil
		}
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	if genCtx != nil {
		stop := context.AfterFunc(genCtx, cancel)
		defer stop()
	}
	// guest が大量に並行呼び出しして上流や host を圧迫しないよう絞る。
	select {
	case r.sem <- struct{}{}:
		defer func() { <-r.sem }()
	case <-ctx.Done():
		return errorResult("tool call cancelled while waiting: %v", ctx.Err()), nil
	}
	start := time.Now()
	res, err := tool.Call(ctx, args)
	took := time.Since(start).Round(time.Millisecond)
	if err != nil {
		r.logf(fmt.Sprintf("ツール %s の呼び出しに失敗 (%s): %v", name, took, err))
		return errorResult("tool call failed: %v", err), nil
	}
	if res == nil {
		res = &mcp.CallToolResult{}
	}
	if b, err := json.Marshal(res); err == nil && len(b) > maxResultBytes {
		r.logf(fmt.Sprintf("ツール %s の結果が大きすぎるため返さない (%d バイト、上限 %d バイト)", name, len(b), maxResultBytes))
		return errorResult("tool result is too large (%d bytes, limit %d bytes); narrow the request", len(b), maxResultBytes), nil
	}
	r.logf(fmt.Sprintf("ツール %s: is_error=%v (%s)", name, res.IsError, took))
	return res, nil
}

func errorResult(format string, a ...any) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(format, a...)}},
	}
}

func normalize(tool Tool) (Tool, error) {
	if !toolNamePattern.MatchString(tool.Name) {
		return Tool{}, fmt.Errorf("外部ツール名が不正: %q", tool.Name)
	}
	if tool.Call == nil {
		return Tool{}, fmt.Errorf("外部ツール %q に呼び出し先が無い", tool.Name)
	}
	schema, err := normalizeSchema(tool.InputSchema)
	if err != nil {
		return Tool{}, fmt.Errorf("外部ツール %q の入力スキーマが不正: %w", tool.Name, err)
	}
	tool.InputSchema = schema
	tool.Title = truncateText(tool.Title, maxTitleBytes, "")
	tool.Description = truncateText(tool.Description, maxDescriptionBytes, "\n...(truncated)")
	return tool, nil
}

func truncateText(s string, maxBytes int, suffix string) string {
	if len(s) <= maxBytes {
		return s
	}
	limit := maxBytes - len(suffix)
	if limit < 0 {
		limit = 0
		suffix = ""
	}
	cut := s[:limit]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return strings.Clone(cut + suffix)
}

// dlpScanText は生の引数に加え、JSON として復号した文字列も検査対象にする。
// \uXXXX のような JSON エスケープでパターンを隠せないようにするため。
func dlpScanText(args json.RawMessage) string {
	var decoded any
	if err := json.Unmarshal(args, &decoded); err != nil {
		return string(args)
	}
	var parts []string
	stack := []any{decoded}
	for len(stack) > 0 {
		v := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		switch x := v.(type) {
		case string:
			parts = append(parts, x)
		case []any:
			stack = append(stack, x...)
		case map[string]any:
			for k, e := range x {
				parts = append(parts, k)
				stack = append(stack, e)
			}
		}
	}
	if len(parts) == 0 {
		return string(args)
	}
	return string(args) + "\n" + strings.Join(parts, "\n")
}

func normalizeSchema(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return json.RawMessage(`{"type":"object","properties":{}}`), nil
	}
	if len(raw) > maxSchemaBytes {
		return nil, fmt.Errorf("大きすぎる (%d バイト、上限 %d バイト)", len(raw), maxSchemaBytes)
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, err
	}
	if schema == nil {
		return nil, errors.New("オブジェクトではない")
	}
	if typ, ok := schema["type"]; ok && typ != "object" {
		return nil, fmt.Errorf("type が object ではない: %q", fmt.Sprint(typ))
	}
	if _, ok := schema["type"]; !ok {
		schema["type"] = "object"
		out, err := json.Marshal(schema)
		if err != nil {
			return nil, err
		}
		return out, nil
	}
	return raw, nil
}
