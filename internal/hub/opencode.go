package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// openCodeContextKey は ReverseProxy の Rewrite / DialContext へ中継先を運ぶ。
type openCodeContextKey struct{}

type openCodeTarget struct {
	sock   string
	prefix string
	host   string
}

// newOpenCodeTransport はセッションごとの unix socket へ接続するトランスポート。
// URL のホスト名にセッション固有の名前を使うので、コネクションプールが
// 別セッションの socket と混ざらない。
func newOpenCodeTransport() *http.Transport {
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			t, ok := ctx.Value(openCodeContextKey{}).(openCodeTarget)
			if !ok || t.sock == "" {
				return nil, &net.AddrError{Err: "opencode socket が指定されていない", Addr: "opencode"}
			}
			var d net.Dialer
			return d.DialContext(ctx, "unix", t.sock)
		},
		MaxIdleConns:           64,
		MaxIdleConnsPerHost:    8,
		IdleConnTimeout:        60 * time.Second,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 64 << 10,
	}
}

func (s *Server) openCodeOriginBase() string {
	s.lnMu.Lock()
	defer s.lnMu.Unlock()
	return s.openCodeBaseURL
}

func (s *Server) openCodeHref(sess *Session) string {
	base := strings.TrimRight(s.openCodeOriginBase(), "/")
	if base == "" {
		base = strings.TrimRight(s.baseURL, "/")
	}
	href := "/opencode/" + url.PathEscape(sess.ID) + "/"
	if sess.opencodeToken != "" {
		href += url.PathEscape(sess.opencodeToken) + "/"
	}
	if base == "" {
		return href
	}
	return base + href
}

// deriveOpenCodeBase は hub の基点から、別ポートに置く opencode オリジンの
// 既定基点を導く (Serve 前のテストやテンプレート描画用。実 Serve では実際の
// リスナーのポートで上書きする)。
func deriveOpenCodeBase(base string) string {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return base
	}
	scheme := u.Scheme
	if scheme == "" {
		scheme = "http"
	}
	n := 0
	if port := u.Port(); port != "" {
		n, err = strconv.Atoi(port)
		if err != nil {
			return base
		}
	} else if scheme == "https" {
		n = 443
	} else {
		n = 80
	}
	if n <= 0 || n >= 65535 {
		return base
	}
	return scheme + "://" + net.JoinHostPort(u.Hostname(), strconv.Itoa(n+1))
}

func listenOpenCodeOrigin(main net.Listener) (net.Listener, error) {
	host, _, err := net.SplitHostPort(main.Addr().String())
	if err != nil || host == "" {
		host = "127.0.0.1"
	}
	return net.Listen("tcp", net.JoinHostPort(host, "0"))
}

func deriveOpenCodeBaseForListener(base string, ln net.Listener) string {
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		return deriveOpenCodeBase(base)
	}
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" {
		return "http://" + ln.Addr().String()
	}
	scheme := u.Scheme
	if scheme == "" {
		scheme = "http"
	}
	return scheme + "://" + net.JoinHostPort(u.Hostname(), port)
}

// openCodeCSP は hub 経由で配信する VM 制御の HTML を hub オリジンから隔離する
// CSP を返す。sandbox に allow-same-origin を含めず、スクリプトと API は
// hub 自身の基点だけに接続させる。
func openCodeCSP(r *http.Request) string {
	host := r.Host
	origins := "http://" + host + " https://" + host
	return "sandbox allow-scripts allow-forms allow-modals allow-downloads allow-popups allow-pointer-lock; " +
		"default-src 'none'; " +
		"script-src " + origins + " 'unsafe-inline' 'unsafe-eval' 'wasm-unsafe-eval' blob:; " +
		"style-src " + origins + " 'unsafe-inline'; " +
		"img-src " + origins + " data: blob:; " +
		"font-src " + origins + " data:; " +
		"media-src " + origins + " data: blob:; " +
		"connect-src " + origins + "; " +
		"worker-src " + origins + " blob:; " +
		"child-src " + origins + " blob:; " +
		"frame-src " + origins + " blob:; " +
		"object-src 'none'; base-uri 'none'; form-action " + origins + "; frame-ancestors 'none'"
}

// handleOpenCode は /opencode/<ID>/... をそのセッションの opencode web プロキシ
// (run 側の opencode.sock) へ中継する。hub の Cookie 認証か、セッション固有の
// capability (<ID>/<token>/... または sandbox 化したページからの同一基点要求)
// を通った相手だけが使える。
func (s *Server) handleOpenCode(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/opencode/")
	rawID, tail, hasSlash := strings.Cut(rest, "/")
	if rawID == "" {
		http.NotFound(w, r)
		return
	}
	id, err := url.PathUnescape(rawID)
	if err != nil || id == "" || strings.ContainsRune(id, '/') {
		http.NotFound(w, r)
		return
	}
	if !hasSlash {
		target := "/opencode/" + url.PathEscape(id) + "/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
		return
	}
	capSegment := ""
	if seg, _, ok := strings.Cut(tail, "/"); ok {
		capSegment = seg
	} else {
		capSegment = tail
	}

	sess, capOK, ok := s.authorizeOpenCode(w, r, id, capSegment)
	if !ok {
		return
	}
	if sess.OpenCode == "" {
		http.Error(w, "このセッションは opencode web を使えない", http.StatusNotFound)
		return
	}
	if r.Method == http.MethodOptions && capOK {
		writeOpenCodePreflight(w)
		return
	}
	if capOK {
		origin := r.Header.Get("Origin")
		if origin != "" && origin != "null" && !s.originAllowed(origin) {
			http.Error(w, "Origin が許可されていない", http.StatusForbidden)
			return
		}
	} else if !s.checkOrigin(w, r) {
		return
	}

	prefix := "/opencode/" + id
	if capOK {
		prefix += "/" + capSegment
	}
	sum := sha256.Sum256([]byte(sess.ID))
	target := openCodeTarget{
		sock:   sess.OpenCode,
		prefix: prefix,
		host:   "opencode-" + hex.EncodeToString(sum[:8]) + ".invalid",
	}
	csp := openCodeCSP(r)
	// hub の既定 CSP は proxy 応答では強制 CSP に置き換える。
	w.Header().Del("Content-Security-Policy")
	if capOK {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Expose-Headers", "*")
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = target.host
			p := strings.TrimPrefix(pr.Out.URL.Path, target.prefix)
			if p == "" {
				p = "/"
			}
			pr.Out.URL.Path = normalizeHubProxyPath(p)
			pr.Out.URL.RawPath = ""
			pr.Out.Host = "127.0.0.1:4096"
			// hub の認証 Cookie を VM へ渡さない。upstream 認証は run 側が付ける。
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Proxy-Authorization")
			pr.Out.Header.Del("Referer")
			// capability 付き URL の password 等を VM へ漏らさない。
			q := pr.Out.URL.Query()
			for _, key := range []string{"password", "auth_token", "pair"} {
				q.Del(key)
			}
			pr.Out.URL.RawQuery = q.Encode()
		},
		Transport:     s.openCodeTransport,
		FlushInterval: -1, // SSE を即時フラッシュする
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Content-Security-Policy")
			resp.Header.Del("Content-Security-Policy-Report-Only")
			resp.Header.Del("Set-Cookie")
			resp.Header.Del("Set-Cookie2")
			resp.Header.Del("Clear-Site-Data")
			resp.Header.Set("Content-Security-Policy", csp)
			resp.Header.Set("X-Frame-Options", "DENY")
			resp.Header.Set("X-Content-Type-Options", "nosniff")
			resp.Header.Set("Referrer-Policy", "no-referrer")
			if capOK {
				resp.Header.Set("Access-Control-Allow-Origin", "*")
				resp.Header.Set("Access-Control-Expose-Headers", "*")
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			w.Header().Set("Content-Security-Policy", csp)
			w.Header().Set("X-Frame-Options", "DENY")
			http.Error(w, "opencode serve に接続できない", http.StatusBadGateway)
		},
	}
	ctx := context.WithValue(r.Context(), openCodeContextKey{}, target)
	proxy.ServeHTTP(w, r.WithContext(ctx))
}

// authorizeOpenCode は Cookie 認証または capability でセッションを特定する。
// capability がパス先頭にある場合は capOK=true を返す。
func (s *Server) authorizeOpenCode(w http.ResponseWriter, r *http.Request, id, capSegment string) (*Session, bool, bool) {
	kind, cookieSess := s.authenticate(r)
	var sess *Session
	switch kind {
	case authOperator:
		found, exists := s.reg.get(id)
		if !exists {
			http.NotFound(w, r)
			return nil, false, false
		}
		sess = found
	case authSession:
		if cookieSess.ID != id {
			s.unauthorized(w)
			return nil, false, false
		}
		sess = cookieSess
	default:
		found, exists := s.reg.get(id)
		if !exists || capSegment == "" || found.opencodeToken == "" ||
			!secureEqual(capSegment, found.opencodeToken) {
			s.unauthorized(w)
			return nil, false, false
		}
		return found, true, true
	}
	if capSegment != "" && sess.opencodeToken != "" && secureEqual(capSegment, sess.opencodeToken) {
		return sess, true, true
	}
	return sess, false, true
}

func (s *Server) originAllowed(origin string) bool {
	for _, allowed := range s.allowedOrigins() {
		if orig, ok := canonicalOrigin(origin); ok {
			if want, ok := canonicalOrigin(allowed); ok && orig == want {
				return true
			}
		}
	}
	return false
}

func canonicalOrigin(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", false
	}
	return strings.ToLower(u.Scheme + "://" + u.Host), true
}

func writeOpenCodePreflight(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, X-OpenCode-Capabilities")
	h.Set("Access-Control-Max-Age", "600")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func normalizeHubProxyPath(p string) string {
	if p == "" {
		return "/"
	}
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

// openCodeRoutes は hub とは別オリジン (別ポート) で opencode Web UI を配信する
// ハンドラを返す。Cookie はポートに紐づかず operator 用の Cookie も同じホストの
// 別ポートへ送られるため、operator Cookie だけでは認可せずセッション固有の
// capability パスを必須にする。opencode の SPA は localStorage / service worker /
// history を使うので、ここでは CSP sandbox を付けない。
func (s *Server) openCodeRoutes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/opencode/", s.handleOpenCodeOrigin)
	return s.checkHost(mux)
}

func openCodeOriginError(w http.ResponseWriter, status int, msg string) {
	openCodeOriginHeaders(w.Header())
	http.Error(w, msg, status)
}

func openCodeOriginHeaders(h http.Header) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
}

func (s *Server) openCodeOriginAllowed(origin string) bool {
	base := s.openCodeOriginBase()
	if base == "" {
		return false
	}
	got, ok := canonicalOrigin(origin)
	if !ok {
		return false
	}
	want, ok := canonicalOrigin(base)
	return ok && got == want
}

func (s *Server) handleOpenCodeOrigin(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/opencode/")
	rawID, tail, hasSlash := strings.Cut(rest, "/")
	if rawID == "" {
		openCodeOriginError(w, http.StatusNotFound, "not found")
		return
	}
	id, err := url.PathUnescape(rawID)
	if err != nil || id == "" || strings.ContainsRune(id, '/') {
		openCodeOriginError(w, http.StatusNotFound, "not found")
		return
	}
	if !hasSlash {
		target := "/opencode/" + url.PathEscape(id) + "/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
		return
	}
	capSegment := ""
	if seg, _, ok := strings.Cut(tail, "/"); ok {
		capSegment = seg
	} else {
		capSegment = tail
	}
	kind, cookieSess := s.authenticate(r)
	found, exists := s.reg.get(id)
	tokenOK := exists && capSegment != "" && found.opencodeToken != "" && secureEqual(capSegment, found.opencodeToken)
	var sess *Session
	switch {
	case tokenOK:
		sess = found
	case kind == authSession && cookieSess.ID == id:
		// セッション束縛 Cookie はそのセッション自身にだけ有効。
		sess = cookieSess
	case kind == authOperator:
		if !exists {
			openCodeOriginError(w, http.StatusNotFound, "セッションが終了している")
			return
		}
		openCodeOriginError(w, http.StatusUnauthorized, "opencode の capability が必要")
		return
	default:
		openCodeOriginError(w, http.StatusUnauthorized, "認証が必要")
		return
	}
	if sess.OpenCode == "" {
		openCodeOriginError(w, http.StatusNotFound, "このセッションは opencode web を使えない")
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && !s.openCodeOriginAllowed(origin) {
		openCodeOriginError(w, http.StatusForbidden, "Origin が許可されていない")
		return
	}
	prefix := "/opencode/" + id
	if tokenOK {
		prefix += "/" + capSegment
	}
	sum := sha256.Sum256([]byte(sess.ID))
	target := openCodeTarget{
		sock:   sess.OpenCode,
		prefix: prefix,
		host:   "opencode-" + hex.EncodeToString(sum[:8]) + ".invalid",
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = target.host
			p := strings.TrimPrefix(pr.Out.URL.Path, target.prefix)
			if p == "" {
				p = "/"
			}
			pr.Out.URL.Path = normalizeHubProxyPath(p)
			pr.Out.URL.RawPath = ""
			pr.Out.Host = "127.0.0.1"
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Proxy-Authorization")
			pr.Out.Header.Del("Referer")
			q := pr.Out.URL.Query()
			for _, key := range []string{"password", "auth_token", "pair"} {
				q.Del(key)
			}
			pr.Out.URL.RawQuery = q.Encode()
		},
		Transport:     s.openCodeTransport,
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			resp.Header.Del("Set-Cookie2")
			resp.Header.Del("Clear-Site-Data")
			resp.Header.Set("X-Frame-Options", "DENY")
			resp.Header.Set("X-Content-Type-Options", "nosniff")
			resp.Header.Set("Referrer-Policy", "no-referrer")
			resp.Header.Set("Cache-Control", "no-store")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			openCodeOriginHeaders(w.Header())
			http.Error(w, "opencode serve に接続できない", http.StatusBadGateway)
		},
	}
	ctx := context.WithValue(r.Context(), openCodeContextKey{}, target)
	proxy.ServeHTTP(w, r.WithContext(ctx))
}

const openCodeSessionsLimit = 50

type openCodeSessionSummary struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Directory string `json:"directory,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
	Busy      bool   `json:"busy"`
}

func truncateRunes(v string, max int) string {
	r := []rune(strings.TrimSpace(v))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max]) + "…"
}

// fetchOpenCodeSessions は hub がセッションの opencode unix socket へ代理で
// GET /api/session を送り、セッション一覧を画面表示用に要約して返す。VM の
// 応答は件数・本文サイズ・表示文字列の長さを制限する。
func (s *Server) fetchOpenCodeSessions(ctx context.Context, sess *Session) ([]openCodeSessionSummary, error) {
	if sess == nil || sess.OpenCode == "" {
		return nil, fmt.Errorf("opencode socket が無い")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	q := url.Values{}
	q.Set("parentID", "null")
	q.Set("archived", "false")
	q.Set("order", "desc")
	q.Set("limit", strconv.Itoa(openCodeSessionsLimit))
	sum := sha256.Sum256([]byte(sess.ID))
	target := openCodeTarget{
		sock:   sess.OpenCode,
		prefix: "/opencode/" + sess.ID,
		host:   "opencode-" + hex.EncodeToString(sum[:8]) + ".invalid",
	}
	reqCtx := context.WithValue(ctx, openCodeContextKey{}, target)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet,
		"http://"+target.host+"/api/session?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.openCodeTransport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("opencode のセッション一覧が HTTP %d を返した", resp.StatusCode)
	}
	var doc struct {
		Data []struct {
			ID       string `json:"id"`
			Title    string `json:"title"`
			Location struct {
				Directory string `json:"directory"`
			} `json:"location"`
			Time struct {
				Updated int64 `json:"updated"`
				Busy    int64 `json:"busy"`
				Idle    int64 `json:"idle"`
			} `json:"time"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("opencode のセッション一覧を解釈できない: %w", err)
	}
	out := make([]openCodeSessionSummary, 0, len(doc.Data))
	for _, item := range doc.Data {
		updated := ""
		if item.Time.Updated > 0 {
			updated = time.UnixMilli(item.Time.Updated).UTC().Format(time.RFC3339)
		}
		out = append(out, openCodeSessionSummary{
			ID:        item.ID,
			Title:     truncateRunes(item.Title, 200),
			Directory: truncateRunes(item.Location.Directory, 300),
			UpdatedAt: updated,
			Busy:      item.Time.Busy > item.Time.Idle,
		})
	}
	return out, nil
}
