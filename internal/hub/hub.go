// Package hub は Web 遠隔操作 (hub) のホスト側デーモンを実装する。
//
// run からの登録 (unix socket) を受け、ブラウザへ承認コンソールと端末を中継する。
// 認証はセッションごとのワンタイム URL を Cookie に交換する方式で、待ち受けは
// Tailscale のアドレスに限定する。VM 側には新しい経路を追加しない。
package hub

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/image"
	"github.com/nananek/quagent/internal/paths"
)

const (
	maxSessions          = 32
	maxViewersPerSession = 4
	maxTermSize          = 500
	wsReadLimit          = 1 << 20
	registerTimeout      = 10 * time.Second
)

// Config は hub の設定。
// AgentInfo は起動時に選べるエージェント 1 件 (MCP の list_agents 用)。
// 定義は cmd/quagent 側にあり、hub の起動時に Config.Agents へ渡される。
type AgentInfo struct {
	Name        string
	Description string
	Default     bool
}

type Config struct {
	Addr    string // 待ち受けアドレス (host:port)
	BaseURL string // 外部から見た基点 (URL 生成と Host 検査に使う)
	// Listen は HTTP のリスナーを作る。nil なら Addr で net.Listen する。
	// tsnet の HTTPS リスナーや、テストの差し替えに使う。
	Listen func() (net.Listener, error)
	// Secure は Cookie の Secure 属性を強制する。BaseURL が https:// なら
	// 指定しなくても有効になる (tsnet 有効時は HTTPS 前提)。
	Secure bool
	// OpenCodeListen は opencode Web UI 用の別オリジン HTTP リスナーを作る。
	// nil なら Serve がメインの待ち受けホストの空きポートで作る。
	OpenCodeListen func() (net.Listener, error)
	// OpenCodeBaseURL は opencode Web UI 用の別オリジンの外部 URL。
	// 空なら Serve が実際のリスナーから導出する。
	OpenCodeBaseURL string
	// WebAuthn はパスキー (WebAuthn) の RP 設定の上書き。空なら BaseURL から導出する。
	WebAuthn WebAuthnConfig
	// Operator はパスワードログインに使う運用者の認証情報。PasswordHash が空なら
	// パスワードログインの経路は開かない。
	Operator OperatorAuth
	// RemoteRepos はリモートリポジトリから run を起動するときの許可ホスト。
	// nil または AllowedHosts が空なら起動を拒否する。
	RemoteRepos *config.RemoteReposPolicy
	// Remote は remote login (Tailscale 経由の SSH) の設定。MCP の launch_run は
	// ここから Tailscale の auth key を取得できるときだけ remote login を自動で
	// 有効にする。
	Remote *config.RemotePolicy
	// ExternalTools は起動フォームの外部ツール選択肢 (設定の tool_servers /
	// mcp_servers)。空ならフォームに外部ツールの項目を出さない。
	ExternalTools []config.ExternalTool
	// Agents は起動時に選べるエージェントの一覧 (MCP の list_agents 用)。
	// 空なら list_agents は空を返す。
	Agents []AgentInfo
	// LaunchProcess は run の子プロセスを起動する。nil なら同じ実行ファイルを
	// quagent run --remote-repo ... で起動する既定実装を使う (テスト用の差し替え)。
	LaunchProcess func(launchID string, opts launchOptions) (output io.ReadCloser, wait func() error, err error)
	// ImageBuild はベースイメージを焼く。nil なら image.Build を使う
	// (テスト用の差し替え)。
	ImageBuild func(r image.Recipe, o image.BuildOpts, progress io.Writer) (image.Image, error)
	Logger     func(string)
	// DiscoverInterval は run の state (RunsDir) を走査して socket を再発見する
	// 間隔。0 なら既定値 (console.sock の再接続と同じ 2 秒) を使う。
	DiscoverInterval time.Duration
}

// Server は Web 遠隔操作の hub 本体。
type Server struct {
	cfg     Config
	reg     *Registry
	baseURL string
	secure  bool

	httpSrv *http.Server
	lnMu    sync.Mutex // httpLn / regLn / openCodeLn の読み書き (待ち受け開始との競合を防ぐ)
	httpLn  net.Listener
	regLn   net.Listener
	// opencode Web UI は hub とは別オリジン (別ポート) で配信する。
	openCodeSrv     *http.Server
	openCodeLn      net.Listener
	openCodeBaseURL string

	allowedHosts map[string]bool

	mu      sync.Mutex
	viewers map[string]int

	// 端末は 1 つのブラウザセッション (Cookie) だけが保持する。
	termMu         sync.Mutex
	terminalLeases map[string]*terminalLease

	// 起動ログは hub のメモリに保持する (登録が届く前に読めるように)。
	startupMu sync.Mutex
	startups  map[string]*startupEntry

	// 起動中の launch と launch ID -> セッション ID の別名。
	launches *launchTracker

	// opencode web プロキシ用の unix socket トランスポート (セッションごとに
	// 別ホスト名で接続を分ける)。hub 全体で 1 つを共有する。
	openCodeTransport *http.Transport

	// 一覧画面に出す OpenCode セッションの内訳キャッシュ (セッション ID ごと)。
	openCodeCountsMu sync.Mutex
	openCodeCounts   map[string]openCodeCountsCacheEntry

	// イメージの焼き込みは同時に 1 件だけ。状態と進捗ログはメモリに保持する。
	imageBuildMu sync.Mutex
	imageBuild   *imageBuildState

	limits      *rateLimiter
	loginLimits *rateLimiter

	passkey *passkeyAuth

	mcpTokensPath string
	mcpTokensOnce sync.Once
	mcpTokens     *mcpTokenStore
	mcpTokensErr  error

	// MCP からの承認依頼の結果は、承認 ID ごとに置いてツール呼び出しと
	// wait_approval の両方から引けるようにする。決着から一定時間で忘れる。
	mcpOutcomesMu sync.Mutex
	mcpOutcomes   map[string]*mcpOutcome
	// mcpApprovalCreated は MCP の承認依頼を作ったときに呼ぶ差し込み口
	// (通知の差し替え用)。nil なら何もしない。
	mcpApprovalCreated func(approvalView)

	// mcpNotify は MCP 承認の Discord 中継。Discord が設定された hub だけが持つ。
	mcpNotify *mcpNotifyRelay

	// 承認待ちは全セッションぶんを hub のメモリに集める。セッションごとの
	// 常設の中継 (trackers) が console.sock から申請と決着を運んでくる。
	approvals  *approvalRegistry
	trackersMu sync.Mutex
	trackers   map[string]*sessionTracker

	done             chan struct{}
	closeOnce        sync.Once
	connsMu          sync.Mutex
	conns            map[net.Conn]struct{}
	discoverMu       sync.Mutex
	discovered       map[string]bool
	discoverDialFail map[string]bool
	discoverInterval time.Duration
}

// New は hub を作る (待ち受けは Serve で開始する)。
func New(cfg Config) *Server {
	if cfg.Logger == nil {
		cfg.Logger = func(string) {}
	}
	base := strings.TrimRight(cfg.BaseURL, "/")
	openCodeBase := strings.TrimRight(cfg.OpenCodeBaseURL, "/")
	if openCodeBase == "" {
		openCodeBase = deriveOpenCodeBase(base)
	}
	discoverInterval := cfg.DiscoverInterval
	if discoverInterval <= 0 {
		discoverInterval = defaultDiscoverInterval
	}
	s := &Server{
		cfg:               cfg,
		reg:               newRegistry(maxSessions),
		baseURL:           base,
		openCodeBaseURL:   openCodeBase,
		viewers:           map[string]int{},
		terminalLeases:    map[string]*terminalLease{},
		startups:          map[string]*startupEntry{},
		launches:          newLaunchTracker(),
		limits:            newRateLimiter(),
		loginLimits:       newRateLimiterWith(passwordLoginWindow, passwordLoginMaxFails),
		allowedHosts:      map[string]bool{},
		approvals:         newApprovalRegistry(),
		trackers:          map[string]*sessionTracker{},
		done:              make(chan struct{}),
		conns:             map[net.Conn]struct{}{},
		discovered:        map[string]bool{},
		discoverDialFail:  map[string]bool{},
		discoverInterval:  discoverInterval,
		mcpTokensPath:     paths.HubMCPTokens(),
		openCodeTransport: newOpenCodeTransport(),
		openCodeCounts:    map[string]openCodeCountsCacheEntry{},
	}
	s.secure = cfg.Secure || strings.HasPrefix(base, "https://")
	// 許可するホスト名: 基点のホストと、バインド先のホスト (DNS リバインディング対策)。
	if h := hostOnly(base); h != "" {
		s.allowedHosts[strings.ToLower(h)] = true
	}
	if h := hostOnly(openCodeBase); h != "" {
		s.allowedHosts[strings.ToLower(h)] = true
	}
	if h := hostOnly(cfg.Addr); h != "" {
		s.allowedHosts[strings.ToLower(h)] = true
	}
	s.allowedHosts["localhost"] = true
	s.allowedHosts["127.0.0.1"] = true
	s.allowedHosts["[::1]"] = true
	s.approvals.onMCPResolved = func(p *mcpApprovalPending) {
		if s.mcpNotify != nil {
			s.mcpNotify.Resolved(p)
		}
	}
	s.passkey = newPasskeyAuth(base, cfg.WebAuthn, paths.HubCredentials())
	if s.passkey.err != nil {
		// ワンタイム URL の経路は動かし、パスキーの経路だけを断る。
		s.logf("パスキー (WebAuthn) を利用できない: %v", s.passkey.err)
	}
	return s
}

// BaseURL は外部から見た基点を返す。
func (s *Server) BaseURL() string { return s.baseURL }

// Addr は実際に待ち受けているアドレスを返す (Serve 後)。
func (s *Server) Addr() string {
	if ln := s.httpListener(); ln != nil {
		return ln.Addr().String()
	}
	return s.cfg.Addr
}

// httpListener は HTTP のリスナーを返す (まだ無ければ nil)。
func (s *Server) httpListener() net.Listener {
	s.lnMu.Lock()
	defer s.lnMu.Unlock()
	return s.httpLn
}

func (s *Server) logf(format string, args ...any) { s.cfg.Logger(fmt.Sprintf(format, args...)) }

// Serve は登録の待ち受けと HTTP の待ち受けを開始する (HTTP が終わるまでブロックする)。
func (s *Server) Serve(registerSock string) error {
	rl, err := s.listenRegister(registerSock)
	if err != nil {
		return fmt.Errorf("登録用 socket を作れない: %w", err)
	}
	s.lnMu.Lock()
	s.regLn = rl
	s.lnMu.Unlock()

	var hl net.Listener
	if s.cfg.Listen != nil {
		hl, err = s.cfg.Listen()
	} else {
		hl, err = net.Listen("tcp", s.cfg.Addr)
	}
	if err != nil {
		rl.Close()
		if s.cfg.Listen != nil {
			return fmt.Errorf("待ち受けできない: %w", err)
		}
		return fmt.Errorf("待ち受けできない (%s): %w", s.cfg.Addr, err)
	}
	var ol net.Listener
	if s.cfg.OpenCodeListen != nil {
		ol, err = s.cfg.OpenCodeListen()
	} else {
		ol, err = listenOpenCodeOrigin(hl)
	}
	if err != nil {
		_ = hl.Close()
		_ = rl.Close()
		return fmt.Errorf("opencode 用の待ち受けができない: %w", err)
	}
	openCodeBase := strings.TrimRight(s.cfg.OpenCodeBaseURL, "/")
	if openCodeBase == "" {
		openCodeBase = deriveOpenCodeBaseForListener(s.baseURL, ol)
	}
	s.lnMu.Lock()
	s.httpLn = hl
	s.openCodeLn = ol
	s.openCodeBaseURL = openCodeBase
	s.lnMu.Unlock()
	s.httpSrv = &http.Server{Handler: s.routes(), ReadHeaderTimeout: 10 * time.Second}
	s.openCodeSrv = &http.Server{Handler: s.openCodeRoutes(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = s.openCodeSrv.Serve(ol) }()
	go s.discoverRuns()
	s.logf("待ち受け開始: %s (外部 URL: %s, opencode: %s)", hl.Addr(), s.baseURL, openCodeBase)
	err = s.httpSrv.Serve(hl)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Close は待ち受けを止める。再発見した run との接続も閉じる。
func (s *Server) Close() {
	s.closeOnce.Do(func() { close(s.done) })
	s.closeTrackers()
	if s.httpSrv != nil {
		_ = s.httpSrv.Close()
	}
	if s.openCodeSrv != nil {
		_ = s.openCodeSrv.Close()
	}
	if s.openCodeTransport != nil {
		s.openCodeTransport.CloseIdleConnections()
	}
	s.lnMu.Lock()
	httpLn, regLn, openCodeLn := s.httpLn, s.regLn, s.openCodeLn
	s.lnMu.Unlock()
	if httpLn != nil {
		_ = httpLn.Close()
	}
	if regLn != nil {
		_ = regLn.Close()
	}
	if openCodeLn != nil {
		_ = openCodeLn.Close()
	}
	s.connsMu.Lock()
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.connsMu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (s *Server) trackConn(c net.Conn) {
	s.connsMu.Lock()
	s.conns[c] = struct{}{}
	s.connsMu.Unlock()
}

func (s *Server) untrackConn(c net.Conn) {
	s.connsMu.Lock()
	delete(s.conns, c)
	s.connsMu.Unlock()
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/s/", s.handleExchange)
	mux.HandleFunc("/assets/", s.handleAsset)
	mux.HandleFunc("/api/session", s.handleSessionInfo)
	mux.HandleFunc("/api/sessions/", s.handleSessionAPI)
	mux.HandleFunc("/api/session/", s.handleSessionAPI)
	mux.HandleFunc("/api/startup/", s.handleStartupAPI)
	mux.HandleFunc("/api/launch", s.handleLaunch)
	mux.HandleFunc("/api/launch/options", s.handleLaunchOptions)
	mux.HandleFunc("/api/terminal", s.handleTerminal)
	mux.HandleFunc("/opencode/", s.handleOpenCode)
	mux.HandleFunc("/api/console", s.handleConsole)
	mux.HandleFunc("/api/images", s.handleImagesAPI)
	mux.HandleFunc("/api/images/build", s.handleImageBuild)
	mux.HandleFunc("/api/images/remove", s.handleImageRemove)
	mux.HandleFunc("/api/approvals", s.handleApprovalsAPI)
	mux.HandleFunc("/api/approvals/decide", s.handleApprovalDecision)
	mux.HandleFunc("/api/resources", s.handleResourcesAPI)
	mux.HandleFunc("/api/webauthn/login/begin", s.handleLoginBegin)
	mux.HandleFunc("/api/webauthn/login/finish", s.handleLoginFinish)
	mux.HandleFunc("/api/webauthn/register/begin", s.handleRegisterBegin)
	mux.HandleFunc("/api/webauthn/register/finish", s.handleRegisterFinish)
	mux.HandleFunc("/api/passkeys", s.handlePasskeys)
	mux.HandleFunc("/api/passkeys/delete", s.handlePasskeyDelete)
	mux.HandleFunc("/api/passkeys/rename", s.handlePasskeyRename)
	mux.HandleFunc("/api/mcp-tokens", s.handleMCPTokens)
	mux.HandleFunc("/api/mcp-tokens/revoke", s.handleMCPTokenRevoke)
	if s.passwordLoginEnabled() {
		mux.HandleFunc(passwordLoginPath, s.handlePasswordLogin)
	}
	mux.HandleFunc("/session/", s.handleSessionPage)
	mux.HandleFunc("/sessions/", s.handleSessionDetailPage)
	mux.HandleFunc("/settings", s.handleSettings)
	mux.HandleFunc("/images", s.handleImagesPage)
	mux.HandleFunc("/approvals", s.handleApprovalsPage)
	mux.HandleFunc("/resources", s.handleResourcesPage)
	mux.Handle("/mcp", s.handleMCP())
	// /startup/<ID> は起動ログ画面の短い別名 (MCP の launch_run が返す URL)。
	mux.HandleFunc("/startup/", s.handleStartupShortPage)
	// /account は旧アカウント・パスキー設定画面の別名 (同じ設定画面を返す)。
	mux.HandleFunc("/account", s.handleSettings)
	mux.HandleFunc("/", s.handleIndex)
	return s.securityHeaders(s.checkHost(mux))
}

// assetContentType は配信を許す同梱資産と、その Content-Type。
// 許可リストにすることで、テンプレートや README が /assets/ から漏れないようにする。
var assetContentType = map[string]string{
	"app.css":       "text/css; charset=utf-8",
	"app.js":        "text/javascript; charset=utf-8",
	"theme.css":     "text/css; charset=utf-8",
	"theme-data.js": "text/javascript; charset=utf-8",
	"hub-ui.js":     "text/javascript; charset=utf-8",
	"login.js":      "text/javascript; charset=utf-8",
	"passkey.js":    "text/javascript; charset=utf-8",
	"mcp-tokens.js": "text/javascript; charset=utf-8",
	"approvals.js":  "text/javascript; charset=utf-8",
	"resources.js":  "text/javascript; charset=utf-8",
	"images.js":     "text/javascript; charset=utf-8",
	"theme.js":      "text/javascript; charset=utf-8",
	"xterm.js":      "text/javascript; charset=utf-8",
	"xterm.css":     "text/css; charset=utf-8",
	"addon-fit.js":  "text/javascript; charset=utf-8",
}

// handleAsset は同梱資産のうち許可したものだけを返す。
func (s *Server) handleAsset(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/assets/")
	ct, ok := assetContentType[name]
	if !ok || strings.ContainsRune(name, '/') {
		http.NotFound(w, r)
		return
	}
	b, err := assetsFS.ReadFile("assets/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ct)
	_, _ = w.Write(b)
}

// csp は hub のページに適用する Content Security Policy。
//
// script は自前の /assets/*.js だけを許し、eval も inline も許さない。style は
// 自前の CSS に加えて 'unsafe-inline' を許す: 端末表示の xterm.js はターミナル
// ごとに <style> を注入するため、これが無いと端末が描画されない (自前の CSS は
// assets/app.css に外出ししてあるので、'unsafe-inline' が要るのは xterm.js の
// 注入するスタイルだけ)。connect-src の 'self' は同じ origin の WebSocket を含む。
const csp = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; font-src 'self'; connect-src 'self'; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'none'; object-src 'none'"

// securityHeaders は CSP と周辺の防御ヘッダを付ける。
func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		// ワンタイム URL やセッション情報をブラウザに残さない (資産は静的なので除く)。
		if !strings.HasPrefix(r.URL.Path, "/assets/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// checkHost は Host ヘッダを許可リストと照合する (DNS リバインディング対策)。
func (s *Server) checkHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.allowedHosts[strings.ToLower(hostOnly(r.Host))] {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// hostOnly は "host:port" や "http://host:port/path" からホスト名だけを取り出す。
func hostOnly(s string) string {
	if s == "" {
		return ""
	}
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexAny(s, "/"); i >= 0 {
		s = s[:i]
	}
	// IPv6 の [::1]:port はそのまま括弧ごと返す。
	if strings.HasPrefix(s, "[") {
		if j := strings.Index(s, "]"); j >= 0 {
			return s[:j+1]
		}
		return s
	}
	if i := strings.LastIndexByte(s, ':'); i >= 0 {
		s = s[:i]
	}
	return s
}

func (s *Server) acquireViewer(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.viewers[id] >= maxViewersPerSession {
		return false
	}
	s.viewers[id]++
	return true
}

func (s *Server) releaseViewer(id string) {
	s.mu.Lock()
	if s.viewers[id] > 0 {
		s.viewers[id]--
	}
	s.mu.Unlock()
}
