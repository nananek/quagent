package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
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

func openCodeHref(sess *Session) string {
	href := "/opencode/" + url.PathEscape(sess.ID) + "/"
	if sess != nil && sess.opencodeToken != "" {
		href += url.PathEscape(sess.opencodeToken) + "/"
	}
	return href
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
