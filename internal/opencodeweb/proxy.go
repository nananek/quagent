// Package opencodeweb は VM 内の opencode serve (HTTP/SSE) をホストから
// 操作・閲覧できるよう中継するリバースプロキシを提供する。
//
// VM 内の opencode は TUI が起動するバックグラウンドサービス (opencode serve
// --service) が service.json の loopback URL で待ち受ける。guest 側
// (internal/guest) が host 限定の vsock ポートからそこへ中継し、このパッケージが
// vsock 上の HTTP/SSE をホストの loopback と hub 用 unix socket へプロキシする。
// サービスのパスワードはゲストの service.json にだけあり、ブラウザには per-run の
// アクセストークンだけを見せる。
package opencodeweb

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/netutil"

	"github.com/nananek/quagent/internal/guest"
)

const (
	// maxRequestBody はプロキシが上流へ通す HTTP リクエスト本文の上限。
	// opencode の添付ファイル等を想定しつつ、VM からホストを枯渇させない。
	maxRequestBody = 64 << 20
	// maxConnections は loopback / unix socket それぞれの同時接続上限。
	maxConnections = 64
	// maxResponseHeaderBytes は上流応答ヘッダの上限。
	maxResponseHeaderBytes = 64 << 10
	// maxReplayBody は上流 401 時の再試行で再生する本文の上限。これを超える
	// 本文は再送せず、新しいパスワードだけを次のリクエストへ使う。
	maxReplayBody = 1 << 20
)

var errBodyTooLarge = errors.New("request body too large")

// Options はプロキシの起動設定。
type Options struct {
	// CID は接続先 VM の vsock CID。Dial が nil のとき guest.DialOpenCode に使う。
	CID uint32
	// Dial は上流への net.Conn を作る差し替え口 (テスト用)。nil なら vsock。
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// UpstreamPassword はゲストの opencode serve に設定したパスワード。
	UpstreamPassword string
	// ReloadPassword は上流が 401 を返したときにゲストのパスワードファイルを
	// 読み直す差し替え口。nil なら再読込しない。
	ReloadPassword func(ctx context.Context) (string, error)
	// SocketPath は hub から接続する unix socket のパス (0600)。
	SocketPath string
}

// Server は起動中の opencode web プロキシ。
type Server struct {
	url       string
	accessTok string
	sock      string
	tcpLn     net.Listener
	unixLn    net.Listener
	tcpSrv    *http.Server
	unixSrv   *http.Server
	transport *http.Transport
	closeOnce sync.Once
}

// NewSecret は opencode serve のパスワードやアクセストークンに使う乱数を返す。
func NewSecret() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("乱数を取得できない: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

type upstreamAuth struct {
	password atomic.Value // string
}

func newUpstreamAuth(password string) *upstreamAuth {
	a := &upstreamAuth{}
	a.password.Store(password)
	return a
}

func (a *upstreamAuth) get() string { return a.password.Load().(string) }

func (a *upstreamAuth) set(password string) { a.password.Store(password) }

// retryOnUnauthorized は初回にパスワードが未取得なら service.json から読み、
// 上流が 401 を返したらパスワードを読み直して 1 回だけ再試行する RoundTripper。
// 本文が小さく再生可能なリクエストだけを再送する。
type retryOnUnauthorized struct {
	base   http.RoundTripper
	reload func(context.Context) (string, error)
	auth   *upstreamAuth
}

func cloneWithAuth(req *http.Request, password string) *http.Request {
	req2 := req.Clone(req.Context())
	req2.Header = req.Header.Clone()
	req2.Header.Set("Authorization", basicAuth(password))
	return req2
}

func (t *retryOnUnauthorized) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.auth.get() == "" && t.reload != nil {
		next, err := t.reload(req.Context())
		next = strings.TrimSpace(next)
		if err != nil || next == "" {
			if err == nil {
				err = errors.New("opencode のパスワードが空")
			}
			return nil, fmt.Errorf("opencode のパスワードを取得できない: %w", err)
		}
		t.auth.set(next)
		req = cloneWithAuth(req, next)
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || t.reload == nil {
		return resp, err
	}
	cur := t.auth.get()
	next, rerr := t.reload(req.Context())
	if rerr != nil {
		return resp, nil
	}
	next = strings.TrimSpace(next)
	if next == "" || next == cur {
		return resp, nil
	}
	// 次のリクエストから新しいパスワードを使う。
	t.auth.set(next)

	retryReq := cloneWithAuth(req, next)
	if req.Body != nil && req.Body != http.NoBody {
		if req.GetBody == nil {
			return resp, nil
		}
		body, gerr := req.GetBody()
		if gerr != nil {
			return resp, nil
		}
		retryReq.Body = body
	}
	// 元の応答を読み捨ててから 1 回だけ再試行する。
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	_ = resp.Body.Close()
	return t.base.RoundTrip(retryReq)
}

// Start は loopback の HTTP プロキシと hub 用 unix socket プロキシを開始する。
func Start(opts Options) (*Server, error) {
	if opts.UpstreamPassword == "" && opts.ReloadPassword == nil {
		return nil, errors.New("opencode の上流パスワードが空")
	}
	if opts.SocketPath == "" {
		return nil, errors.New("opencode web の socket パスが空")
	}
	accessTok, err := NewSecret()
	if err != nil {
		return nil, err
	}
	dial := opts.Dial
	if dial == nil {
		cid := opts.CID
		dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return guest.DialOpenCode(cid)
		}
	}
	transport := &http.Transport{
		Proxy:                  nil,
		DialContext:            dial,
		MaxIdleConns:           16,
		MaxIdleConnsPerHost:    16,
		IdleConnTimeout:        60 * time.Second,
		DisableCompression:     true,
		ForceAttemptHTTP2:      false,
		MaxResponseHeaderBytes: maxResponseHeaderBytes,
	}
	auth := newUpstreamAuth(opts.UpstreamPassword)
	var rt http.RoundTripper = transport
	if opts.ReloadPassword != nil {
		rt = &retryOnUnauthorized{base: transport, reload: opts.ReloadPassword, auth: auth}
	}

	makeProxy := func() *httputil.ReverseProxy {
		return &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.Out.URL.Scheme = "http"
				pr.Out.URL.Host = "opencode.invalid"
				pr.Out.Host = "127.0.0.1"
				// ブラウザの Cookie (hub のログイン Cookie を含む) や任意の
				// Authorization、Referer を VM へ漏らさない。上流には専用パスワードだけを付ける。
				pr.Out.Header.Del("Cookie")
				pr.Out.Header.Del("Authorization")
				pr.Out.Header.Del("Proxy-Authorization")
				pr.Out.Header.Del("Referer")
				pr.Out.Header.Set("Authorization", basicAuth(auth.get()))
				q := pr.Out.URL.Query()
				for _, key := range []string{"password", "auth_token", "pair"} {
					q.Del(key)
				}
				pr.Out.URL.RawQuery = q.Encode()
			},
			Transport:     rt,
			FlushInterval: -1, // SSE を即時フラッシュする
			ModifyResponse: func(resp *http.Response) error {
				resp.Header.Del("Set-Cookie")
				resp.Header.Del("Set-Cookie2")
				resp.Header.Del("Clear-Site-Data")
				resp.Header.Set("X-Content-Type-Options", "nosniff")
				resp.Header.Set("X-Frame-Options", "DENY")
				resp.Header.Set("Referrer-Policy", "no-referrer")
				return nil
			},
			ErrorHandler: proxyErrorHandler,
		}
	}

	unixProxy := makeProxy()
	tcpProxy := makeProxy()

	// hub 用の unix socket。run の作業ディレクトリ (0700) 配下に 0600 で置く。
	if err := os.Remove(opts.SocketPath); err != nil && !os.IsNotExist(err) {
		transport.CloseIdleConnections()
		return nil, fmt.Errorf("opencode socket を消せない: %w", err)
	}
	unixLn, err := net.Listen("unix", opts.SocketPath)
	if err != nil {
		transport.CloseIdleConnections()
		return nil, fmt.Errorf("opencode socket を待ち受けられない: %w", err)
	}
	if err := os.Chmod(opts.SocketPath, 0o600); err != nil {
		_ = unixLn.Close()
		_ = os.Remove(opts.SocketPath)
		transport.CloseIdleConnections()
		return nil, fmt.Errorf("opencode socket の権限を変えられない: %w", err)
	}

	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = unixLn.Close()
		_ = os.Remove(opts.SocketPath)
		transport.CloseIdleConnections()
		return nil, fmt.Errorf("opencode web の loopback を待ち受けられない: %w", err)
	}
	port := tcpLn.Addr().(*net.TCPAddr).Port
	hosts := map[string]bool{
		net.JoinHostPort("127.0.0.1", strconv.Itoa(port)): true,
		net.JoinHostPort("localhost", strconv.Itoa(port)): true,
	}
	origins := map[string]bool{
		"http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port)): true,
		"http://" + net.JoinHostPort("localhost", strconv.Itoa(port)): true,
	}

	tcpHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hosts[strings.ToLower(r.Host)] {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" && !origins[strings.ToLower(origin)] {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		r = normalizeRequestPath(r)
		if requiresToken(r.Method, r.URL.Path) && !validAccessToken(r.Header.Get("Authorization"), accessTok) {
			w.Header().Set("WWW-Authenticate", `Basic realm="opencode"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"_tag":"UnauthorizedError","message":"Authentication required"}`))
			return
		}
		r, ok := limitRequestBody(w, r)
		if !ok {
			return
		}
		tcpProxy.ServeHTTP(w, r)
	})

	unixHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r, ok := limitRequestBody(w, r)
		if !ok {
			return
		}
		unixProxy.ServeHTTP(w, r)
	})

	s := &Server{
		accessTok: accessTok,
		sock:      opts.SocketPath,
		tcpLn:     netutil.LimitListener(tcpLn, maxConnections),
		unixLn:    netutil.LimitListener(unixLn, maxConnections),
		transport: transport,
	}
	s.url = fmt.Sprintf("http://%s/?password=%s", tcpLn.Addr().String(), accessTok)
	s.tcpSrv = newHTTPServer(tcpHandler)
	s.unixSrv = newHTTPServer(unixHandler)
	go func() { _ = s.tcpSrv.Serve(s.tcpLn) }()
	go func() { _ = s.unixSrv.Serve(s.unixLn) }()
	return s, nil
}

func newHTTPServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
}

func basicAuth(password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("opencode:"+password))
}

// URL は手元のブラウザで開くアクセス URL (アクセストークンを含む) を返す。
func (s *Server) URL() string { return s.url }

// Sock は hub が接続する unix socket のパスを返す。
func (s *Server) Sock() string { return s.sock }

// Close は待ち受けと接続を閉じ、socket を片付ける。
func (s *Server) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		_ = s.tcpSrv.Close()
		_ = s.unixSrv.Close()
		s.transport.CloseIdleConnections()
		_ = os.Remove(s.sock)
	})
}

// normalizeRequestPath はパスを正規化したリクエストを返す。認証判定の前に
// dot segment や重複スラッシュを除去し、上流の URL 正規化とのずれで保護を
// 迂回されないようにする。
func normalizeRequestPath(r *http.Request) *http.Request {
	norm := normalizePath(r.URL.Path)
	if norm == r.URL.Path {
		return r
	}
	u := *r.URL
	u.Path = norm
	u.RawPath = ""
	r2 := r.Clone(r.Context())
	r2.URL = &u
	return r2
}

func normalizePath(p string) string {
	if p == "" {
		return "/"
	}
	// WHATWG URL の特殊スキームはバックスラッシュをスラッシュとして扱うため、
	// 上流の解釈とずれないようここでも同じように扱う。
	p = strings.ReplaceAll(p, "\\", "/")
	trailing := strings.HasSuffix(p, "/")
	clean := path.Clean(p)
	if !strings.HasPrefix(clean, "/") {
		clean = "/" + clean
	}
	if trailing && clean != "/" {
		clean += "/"
	}
	return clean
}

// requiresToken はアクセストークンが必要なパスかを返す。認証免除は root と
// 明示的な静的資産 allowlist だけにし、それ以外の全パス・全メソッドで要求する。
func requiresToken(method, p string) bool {
	return !staticAssetAllowed(method, p)
}

func staticAssetAllowed(method, p string) bool {
	if method != http.MethodGet && method != http.MethodHead {
		return false
	}
	if p == "/" {
		return true
	}
	switch p {
	case "/boot.js", "/app.js", "/app_bg.wasm", "/sw.js",
		"/favicon.ico", "/favicon.svg", "/robots.txt",
		"/manifest.json", "/manifest.webmanifest":
		return true
	}
	for _, prefix := range []string{"/fonts/", "/snippets/", "/icons/", "/i18n/"} {
		if strings.HasPrefix(p, prefix) && len(p) > len(prefix) {
			return true
		}
	}
	return false
}

func validAccessToken(header, token string) bool {
	const prefix = "Basic "
	if len(header) < len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(header[len(prefix):]))
	if err != nil {
		return false
	}
	user, pass, ok := strings.Cut(string(raw), ":")
	if !ok || user != "opencode" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(pass), []byte(token)) == 1
}

type bodyLimitState struct {
	exceeded atomic.Bool
}

type bodyLimitKey struct{}

type limitedBody struct {
	r         io.ReadCloser
	remaining int64
	state     *bodyLimitState

	mu             sync.Mutex
	replay         []byte
	replayOverflow bool
	complete       bool
}

func (b *limitedBody) Read(p []byte) (int, error) {
	n, err := b.readLimited(p)
	if n > 0 {
		b.mu.Lock()
		if !b.replayOverflow {
			if len(b.replay)+n <= maxReplayBody {
				b.replay = append(b.replay, p[:n]...)
			} else {
				b.replayOverflow = true
				b.replay = nil
			}
		}
		b.mu.Unlock()
	}
	if err == io.EOF {
		b.mu.Lock()
		b.complete = true
		b.mu.Unlock()
	}
	return n, err
}

func (b *limitedBody) readLimited(p []byte) (int, error) {
	if b.remaining == 0 {
		var one [1]byte
		for {
			n, err := b.r.Read(one[:])
			if n > 0 {
				b.state.exceeded.Store(true)
				return 0, errBodyTooLarge
			}
			if err != nil {
				return 0, err
			}
		}
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.r.Read(p)
	b.remaining -= int64(n)
	return n, err
}

func (b *limitedBody) Close() error { return b.r.Close() }

func (b *limitedBody) replaySnapshot() ([]byte, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.complete || b.replayOverflow {
		return nil, false
	}
	return append([]byte(nil), b.replay...), true
}

// limitRequestBody は Content-Length 既知の超過を 413 で断り、chunked 本文も
// 上限を超えたら errBodyTooLarge を返すラッパーに差し替える。
func limitRequestBody(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	if r.ContentLength > maxRequestBody {
		http.Error(w, "リクエストが大きすぎる", http.StatusRequestEntityTooLarge)
		return nil, false
	}
	if r.Body == nil || r.Body == http.NoBody {
		return r, true
	}
	st := &bodyLimitState{}
	lb := &limitedBody{r: r.Body, remaining: maxRequestBody, state: st}
	r = r.WithContext(context.WithValue(r.Context(), bodyLimitKey{}, st))
	r.Body = lb
	r.GetBody = func() (io.ReadCloser, error) {
		buf, ok := lb.replaySnapshot()
		if !ok {
			return nil, errors.New("request body cannot be replayed")
		}
		return io.NopCloser(bytes.NewReader(buf)), nil
	}
	return r, true
}

func proxyErrorHandler(w http.ResponseWriter, r *http.Request, _ error) {
	if st, ok := r.Context().Value(bodyLimitKey{}).(*bodyLimitState); ok && st.exceeded.Load() {
		http.Error(w, "リクエストが大きすぎる", http.StatusRequestEntityTooLarge)
		return
	}
	http.Error(w, "opencode serve に接続できない", http.StatusBadGateway)
}
