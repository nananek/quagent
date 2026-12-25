package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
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
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     60 * time.Second,
		DisableCompression:  true,
	}
}

// handleOpenCode は /opencode/<ID>/... をそのセッションの opencode web プロキシ
// (run 側の opencode.sock) へ中継する。hub の Cookie 認証を通った相手だけが
// 使え、upstream の Basic 認証は run 側のプロキシが付ける。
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
	sess, ok := s.authSessionByID(w, r, id)
	if !ok {
		return
	}
	if sess.OpenCode == "" {
		http.Error(w, "このセッションは opencode web を使えない", http.StatusNotFound)
		return
	}
	if !s.checkOrigin(w, r) {
		return
	}
	_ = tail // パス本体は Rewrite で prefix を落としてそのまま渡す

	sum := sha256.Sum256([]byte(sess.ID))
	target := openCodeTarget{
		sock:   sess.OpenCode,
		prefix: "/opencode/" + id,
		host:   "opencode-" + hex.EncodeToString(sum[:8]) + ".invalid",
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = target.host
			pr.Out.URL.Path = strings.TrimPrefix(pr.Out.URL.Path, target.prefix)
			if pr.Out.URL.Path == "" {
				pr.Out.URL.Path = "/"
			}
			pr.Out.URL.RawPath = ""
			pr.Out.Host = "127.0.0.1:4096"
			// hub の認証 Cookie を VM へ渡さない。upstream 認証は run 側が付ける。
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Proxy-Authorization")
			pr.Out.Header.Del("Referer")
		},
		Transport:     s.openCodeTransport,
		FlushInterval: -1, // SSE を即時フラッシュする
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Set("X-Frame-Options", "DENY")
			resp.Header.Set("Referrer-Policy", "no-referrer")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "opencode serve に接続できない", http.StatusBadGateway)
		},
	}
	ctx := context.WithValue(r.Context(), openCodeContextKey{}, target)
	proxy.ServeHTTP(w, r.WithContext(ctx))
}
