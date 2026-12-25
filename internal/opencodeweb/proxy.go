// Package opencodeweb は VM 内の opencode serve (HTTP/SSE) をホストから
// 操作・閲覧できるよう中継するリバースプロキシを提供する。
//
// VM 内の opencode serve は 127.0.0.1:OpenCodeGuestPort だけで待ち受ける。
// guest 側 (internal/guest) が host 限定の vsock ポートからそこへ中継し、
// このパッケージが vsock 上の HTTP/SSE をホストの loopback と hub 用 unix
// socket へプロキシする。opencode serve のパスワードはゲストにだけ渡し、
// ブラウザには per-run のアクセストークンだけを見せる。
package opencodeweb

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"strconv"
	"strings"
	"sync"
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
)

// Options はプロキシの起動設定。
type Options struct {
	// CID は接続先 VM の vsock CID。Dial が nil のとき guest.DialOpenCode に使う。
	CID uint32
	// Dial は上流への net.Conn を作る差し替え口 (テスト用)。nil なら vsock。
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// UpstreamPassword はゲストの opencode serve に設定したパスワード。
	UpstreamPassword string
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

// Start は loopback の HTTP プロキシと hub 用 unix socket プロキシを開始する。
func Start(opts Options) (*Server, error) {
	if opts.UpstreamPassword == "" {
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
		Proxy:               nil,
		DialContext:         dial,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     60 * time.Second,
		DisableCompression:  true,
		ForceAttemptHTTP2:   false,
	}
	upstreamAuth := basicAuth(opts.UpstreamPassword)

	makeProxy := func() *httputil.ReverseProxy {
		return &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.Out.URL.Scheme = "http"
				pr.Out.URL.Host = "127.0.0.1:" + strconv.Itoa(guest.OpenCodeGuestPort)
				pr.Out.Host = pr.Out.URL.Host
				// ブラウザの Cookie (hub のログイン Cookie を含む) や任意の
				// Authorization を VM へ漏らさない。上流には専用パスワードだけを付ける。
				pr.Out.Header.Del("Cookie")
				pr.Out.Header.Del("Authorization")
				pr.Out.Header.Del("Proxy-Authorization")
				pr.Out.Header.Set("Authorization", upstreamAuth)
			},
			Transport:     transport,
			FlushInterval: -1, // SSE を即時フラッシュする
			ModifyResponse: func(resp *http.Response) error {
				resp.Header.Set("X-Content-Type-Options", "nosniff")
				resp.Header.Set("X-Frame-Options", "DENY")
				return nil
			},
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
				http.Error(w, "opencode serve に接続できない", http.StatusBadGateway)
			},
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
		if requiresToken(r.Method, r.URL.Path) && !validAccessToken(r.Header.Get("Authorization"), accessTok) {
			w.Header().Set("WWW-Authenticate", `Basic realm="opencode"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"_tag":"UnauthorizedError","message":"Authentication required"}`))
			return
		}
		if !allowBody(w, r) {
			return
		}
		tcpProxy.ServeHTTP(w, r)
	})

	unixHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowBody(w, r) {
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

// requiresToken は opencode serve のうち、アクセストークンで守る API 系パスかを返す。
// root と静的資産は HTML のブートストラップ (URL の ?password= を読む前) に必要なので
// 素通しし、上流の認証はプロキシが付与する。
func requiresToken(method, path string) bool {
	if method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
		return true
	}
	if path == "/api" || strings.HasPrefix(path, "/api/") {
		return true
	}
	if path == "/auth" || strings.HasPrefix(path, "/auth/") {
		return true
	}
	return path == "/openapi.json"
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

// allowBody はリクエストが上限を超えていれば 413 を返し、超えないよう本文を制限する。
func allowBody(w http.ResponseWriter, r *http.Request) bool {
	if r.ContentLength > maxRequestBody {
		http.Error(w, "リクエストが大きすぎる", http.StatusRequestEntityTooLarge)
		return false
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	}
	return true
}
