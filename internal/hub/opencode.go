package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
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

const (
	openCodeSessionsLimit         = 50
	openCodeRequestTimeout        = 3 * time.Second
	openCodeResponseLimit         = 4 << 20
	openCodeWorkDirectory         = "/work"
	openCodeMessagesDefaultLimit  = 20
	openCodeMessagesMaxLimit      = 50
	openCodeMessagesMaxPages      = 20
	openCodeMessageTextMaxRunes   = 1000
	openCodeToolNameMaxRunes      = 100
	openCodeSkillIDMaxRunes       = 200
	openCodeSkillNameMaxRunes     = 200
	openCodeSkillDescriptionRunes = 200
	openCodeSkillsLimit           = 200
	openCodePromptTextMaxRunes    = 32000
	openCodeDescendantsTimeout    = 3 * time.Second
)

type openCodeSessionSummary struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Directory    string `json:"directory,omitempty"`
	UpdatedAt    string `json:"updated_at,omitempty"`
	Busy         bool   `json:"busy"`
	WaitingInput bool   `json:"waiting_input"`
}

type openCodeTokenCache struct {
	Read  int64 `json:"read"`
	Write int64 `json:"write"`
}

type openCodeTokenUsage struct {
	Input     int64              `json:"input"`
	Output    int64              `json:"output"`
	Reasoning int64              `json:"reasoning"`
	Cache     openCodeTokenCache `json:"cache"`
}

type openCodeState struct {
	Busy    bool               `json:"busy"`
	Idle    string             `json:"idle"`
	Outcome string             `json:"outcome"`
	Updated string             `json:"updated"`
	Tokens  openCodeTokenUsage `json:"tokens"`
}

type openCodeMessageSummary struct {
	ID        string   `json:"id"`
	Type      string   `json:"type"`
	Time      string   `json:"time"`
	Text      string   `json:"text"`
	Truncated bool     `json:"truncated"`
	Tools     []string `json:"tools"`
}

type openCodeSkillSummary struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

type openCodePromptSkill struct {
	ID string `json:"id" jsonschema:"Skill ID (from list_opencode_skills)"`
}

func truncateRunesWithFlag(v string, max int) (string, bool) {
	r := []rune(strings.TrimSpace(v))
	if len(r) <= max {
		return string(r), false
	}
	return string(r[:max]) + "…", true
}

func truncateRunes(v string, max int) string {
	out, _ := truncateRunesWithFlag(v, max)
	return out
}

func clampOpenCodeMessageTextMax(maxText int) int {
	if maxText <= 0 || maxText > openCodeMessageTextMaxRunes {
		return openCodeMessageTextMaxRunes
	}
	return maxText
}

func openCodeTimeString(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

type openCodeAPIRequest struct {
	method  string
	path    string
	query   url.Values
	body    []byte
	headers map[string]string
}

type openCodeAPIError struct {
	status int
}

func (e *openCodeAPIError) Error() string {
	return fmt.Sprintf("HTTP %d", e.status)
}

// openCodeRequest はセッションの opencode unix socket へ任意の HTTP 要求を送り、
// 2xx の応答本文を返す。タイムアウトと応答サイズは一覧取得と同じ上限に揃える。
func (s *Server) openCodeRequest(ctx context.Context, sess *Session, call openCodeAPIRequest) ([]byte, error) {
	if sess == nil || sess.OpenCode == "" {
		return nil, fmt.Errorf("opencode socket が無い")
	}
	method := call.method
	if method == "" {
		method = http.MethodGet
	}
	ctx, cancel := context.WithTimeout(ctx, openCodeRequestTimeout)
	defer cancel()
	sum := sha256.Sum256([]byte(sess.ID))
	target := openCodeTarget{
		sock:   sess.OpenCode,
		prefix: "/opencode/" + sess.ID,
		host:   "opencode-" + hex.EncodeToString(sum[:8]) + ".invalid",
	}
	reqCtx := context.WithValue(ctx, openCodeContextKey{}, target)
	rawURL := "http://" + target.host + call.path
	if len(call.query) > 0 {
		rawURL += "?" + call.query.Encode()
	}
	var body io.Reader
	if call.body != nil {
		body = bytes.NewReader(call.body)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, rawURL, body)
	if err != nil {
		return nil, err
	}
	for key, value := range call.headers {
		req.Header.Set(key, value)
	}
	if call.body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.openCodeTransport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, &openCodeAPIError{status: resp.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, openCodeResponseLimit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > openCodeResponseLimit {
		return nil, fmt.Errorf("opencode の応答が大きすぎる")
	}
	return data, nil
}

func openCodeSessionPath(sessionID, suffix string) string {
	return "/api/session/" + url.PathEscape(sessionID) + suffix
}

// fetchOpenCodeSessionsWithWaiting は OpenCode セッション一覧に、未回答フォームが
// あるセッションの waiting_input を付けて返す。
func (s *Server) fetchOpenCodeSessionsWithWaiting(ctx context.Context, sess *Session) ([]openCodeSessionSummary, error) {
	sessions, err := s.fetchOpenCodeSessions(ctx, sess)
	if err != nil {
		return nil, err
	}
	waiting := s.openCodeWaitingSessions(sess.ID)
	for i := range sessions {
		sessions[i].WaitingInput = waiting[sessions[i].ID]
	}
	return sessions, nil
}

// fetchOpenCodeSessions は hub がセッションの opencode unix socket へ代理で
// GET /api/session を送り、セッション一覧を画面表示用に要約して返す。VM の
// 応答は件数・本文サイズ・表示文字列の長さを制限する。
func (s *Server) fetchOpenCodeSessions(ctx context.Context, sess *Session) ([]openCodeSessionSummary, error) {
	if sess == nil || sess.OpenCode == "" {
		return nil, fmt.Errorf("opencode socket が無い")
	}
	q := url.Values{}
	q.Set("parentID", "null")
	q.Set("archived", "false")
	q.Set("order", "desc")
	q.Set("limit", strconv.Itoa(openCodeSessionsLimit))
	body, err := s.openCodeRequest(ctx, sess, openCodeAPIRequest{
		method: http.MethodGet,
		path:   "/api/session",
		query:  q,
	})
	if err != nil {
		return nil, fmt.Errorf("opencode のセッション一覧を取得できない: %w", err)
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
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("opencode のセッション一覧を解釈できない: %w", err)
	}
	out := make([]openCodeSessionSummary, 0, len(doc.Data))
	for _, item := range doc.Data {
		out = append(out, openCodeSessionSummary{
			ID:        truncateRunes(item.ID, 200),
			Title:     truncateRunes(item.Title, 200),
			Directory: truncateRunes(item.Location.Directory, 300),
			UpdatedAt: openCodeTimeString(item.Time.Updated),
			Busy:      item.Time.Busy > item.Time.Idle,
		})
	}
	return out, nil
}

// parseOpenCodeSessionIDs はセッション一覧や実行中セッション集合の応答から
// セッション ID を取り出す。data で包まれた配列と、ID 文字列または id を
// 持つオブジェクトの配列、セッション ID をキーにしたオブジェクト
// ({"data":{"ses_...":{...}}}) を受け付ける。
func parseOpenCodeSessionIDs(body []byte) ([]string, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("空の応答")
	}
	if trimmed[0] == '{' {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return nil, err
		}
		if raw, ok := obj["data"]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return parseOpenCodeSessionIDs(raw)
		}
		if raw, ok := obj["id"]; ok {
			var id string
			if err := json.Unmarshal(raw, &id); err != nil {
				return nil, err
			}
			if id == "" {
				return nil, nil
			}
			return []string{id}, nil
		}
		for _, key := range []string{"items", "ids", "sessions", "active"} {
			if raw, ok := obj[key]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				return parseOpenCodeSessionIDs(raw)
			}
		}
		if len(obj) == 0 {
			return nil, nil
		}
		ids := make([]string, 0, len(obj))
		for key := range obj {
			if strings.HasPrefix(key, "ses_") {
				ids = append(ids, key)
			}
		}
		if len(ids) > 0 {
			sort.Strings(ids)
			return ids, nil
		}
		return nil, fmt.Errorf("セッション一覧の形式が不正")
	}
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, fmt.Errorf("セッション一覧の形式が不正")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		item = bytes.TrimSpace(item)
		if len(item) == 0 {
			continue
		}
		if item[0] == '"' {
			var id string
			if err := json.Unmarshal(item, &id); err != nil {
				return nil, err
			}
			if id != "" {
				out = append(out, id)
			}
			continue
		}
		var ref struct {
			ID        string `json:"id"`
			SessionID string `json:"sessionID"`
			Session   string `json:"session_id"`
		}
		if err := json.Unmarshal(item, &ref); err != nil {
			return nil, err
		}
		id := ref.ID
		if id == "" {
			id = ref.SessionID
		}
		if id == "" {
			id = ref.Session
		}
		if id != "" {
			out = append(out, id)
		}
	}
	return out, nil
}

// fetchOpenCodeActiveSessionIDs は GET /api/session/active で、このサーバー
// プロセスで実行中のセッション集合を返す。
func (s *Server) fetchOpenCodeActiveSessionIDs(ctx context.Context, sess *Session) (map[string]bool, error) {
	body, err := s.openCodeRequest(ctx, sess, openCodeAPIRequest{
		method: http.MethodGet,
		path:   "/api/session/active",
	})
	if err != nil {
		return nil, fmt.Errorf("opencode の実行中セッションを取得できない: %w", err)
	}
	ids, err := parseOpenCodeSessionIDs(body)
	if err != nil {
		return nil, fmt.Errorf("opencode の実行中セッションを解釈できない: %w", err)
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// fetchOpenCodeChildSessionIDs は GET /api/session?parentID=<id> で直接の
// 子セッション ID を返す。
func (s *Server) fetchOpenCodeChildSessionIDs(ctx context.Context, sess *Session, parentID string) ([]string, error) {
	q := url.Values{}
	q.Set("parentID", parentID)
	body, err := s.openCodeRequest(ctx, sess, openCodeAPIRequest{
		method: http.MethodGet,
		path:   "/api/session",
		query:  q,
	})
	if err != nil {
		return nil, fmt.Errorf("opencode の子セッションを取得できない: %w", err)
	}
	ids, err := parseOpenCodeSessionIDs(body)
	if err != nil {
		return nil, fmt.Errorf("opencode の子セッションを解釈できない: %w", err)
	}
	return ids, nil
}

// fetchOpenCodeDescendantsRunning は親から子・孫を辿り、実行中の子孫セッション
// の件数を返す。取得に失敗した場合はエラーを返し、部分的な件数は返さない。
func (s *Server) fetchOpenCodeDescendantsRunning(ctx context.Context, sess *Session, sessionID string) (int, error) {
	if sess == nil || sess.OpenCode == "" {
		return 0, fmt.Errorf("opencode socket が無い")
	}
	ctx, cancel := context.WithTimeout(ctx, openCodeDescendantsTimeout)
	defer cancel()
	active, err := s.fetchOpenCodeActiveSessionIDs(ctx, sess)
	if err != nil {
		return 0, err
	}
	visited := map[string]bool{sessionID: true}
	queue := []string{sessionID}
	running := 0
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		children, err := s.fetchOpenCodeChildSessionIDs(ctx, sess, parent)
		if err != nil {
			return 0, err
		}
		for _, child := range children {
			if child == "" || visited[child] {
				continue
			}
			visited[child] = true
			if active[child] {
				running++
			}
			queue = append(queue, child)
		}
	}
	return running, nil
}

// fetchOpenCodeState は GET /api/session/<session> から実行中かどうか、
// 最終 idle/更新時刻・結果・トークン使用量を取り出す。
func (s *Server) fetchOpenCodeState(ctx context.Context, sess *Session, sessionID string) (openCodeState, error) {
	body, err := s.openCodeRequest(ctx, sess, openCodeAPIRequest{
		method: http.MethodGet,
		path:   openCodeSessionPath(sessionID, ""),
	})
	if err != nil {
		var apiErr *openCodeAPIError
		if errors.As(err, &apiErr) && apiErr.status == http.StatusNotFound {
			return openCodeState{}, fmt.Errorf("opencode セッションが見つからない: %s", sessionID)
		}
		return openCodeState{}, fmt.Errorf("opencode のセッション状態を取得できない: %w", err)
	}
	var doc struct {
		Data struct {
			Tokens  openCodeTokenUsage `json:"tokens"`
			Outcome string             `json:"outcome"`
			Time    struct {
				Updated int64 `json:"updated"`
				Busy    int64 `json:"busy"`
				Idle    int64 `json:"idle"`
			} `json:"time"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return openCodeState{}, fmt.Errorf("opencode のセッション状態を解釈できない: %w", err)
	}
	item := doc.Data
	return openCodeState{
		Busy:    item.Time.Busy > item.Time.Idle,
		Idle:    openCodeTimeString(item.Time.Idle),
		Outcome: truncateRunes(item.Outcome, 100),
		Updated: openCodeTimeString(item.Time.Updated),
		Tokens:  item.Tokens,
	}, nil
}

type openCodeRawMessage struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Time struct {
		Created int64 `json:"created"`
	} `json:"time"`
	Text    string `json:"text"`
	Command string `json:"command"`
	Output  *struct {
		Output string `json:"output"`
	} `json:"output"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
		Name string `json:"name"`
	} `json:"content"`
	Summary string `json:"summary"`
	Outcome string `json:"outcome"`
	Name    string `json:"name"`
	Error   *struct {
		Message string `json:"message"`
	} `json:"error"`
}

type openCodeMessagesPage struct {
	Data   []openCodeRawMessage `json:"data"`
	Cursor struct {
		Previous string `json:"previous"`
		Next     string `json:"next"`
	} `json:"cursor"`
}

func summarizeOpenCodeMessage(m openCodeRawMessage, maxTextArg ...int) openCodeMessageSummary {
	maxText := openCodeMessageTextMaxRunes
	if len(maxTextArg) > 0 {
		maxText = clampOpenCodeMessageTextMax(maxTextArg[0])
	}
	tools := []string{}
	text := ""
	switch m.Type {
	case "assistant":
		parts := []string{}
		for _, part := range m.Content {
			switch part.Type {
			case "text":
				if strings.TrimSpace(part.Text) != "" {
					parts = append(parts, part.Text)
				}
			case "tool":
				if name := truncateRunes(part.Name, openCodeToolNameMaxRunes); name != "" {
					tools = append(tools, name)
				}
			}
		}
		text = strings.Join(parts, "\n")
	case "shell":
		text = m.Command
		if text == "" && m.Output != nil {
			text = m.Output.Output
		}
	case "compaction":
		text = m.Summary
		if m.Error != nil && strings.TrimSpace(text) == "" {
			text = m.Error.Message
		}
	case "idle":
		text = m.Outcome
		if text == "" && m.Error != nil {
			text = m.Error.Message
		}
	case "skill":
		text = m.Text
		if text == "" {
			text = m.Name
		}
	default:
		text = m.Text
	}
	summaryText, truncated := truncateRunesWithFlag(text, maxText)
	return openCodeMessageSummary{
		ID:        truncateRunes(m.ID, 200),
		Type:      truncateRunes(m.Type, 100),
		Time:      openCodeTimeString(m.Time.Created),
		Text:      summaryText,
		Truncated: truncated,
		Tools:     tools,
	}
}

func summarizeOpenCodeMessages(items []openCodeRawMessage, limit int, maxTextArg ...int) []openCodeMessageSummary {
	maxText := 0
	if len(maxTextArg) > 0 {
		maxText = maxTextArg[0]
	}
	out := make([]openCodeMessageSummary, 0, len(items))
	for _, item := range items {
		if len(out) >= limit {
			break
		}
		out = append(out, summarizeOpenCodeMessage(item, maxText))
	}
	return out
}

func (s *Server) fetchOpenCodeMessagePage(ctx context.Context, sess *Session, sessionID string, q url.Values) (openCodeMessagesPage, error) {
	body, err := s.openCodeRequest(ctx, sess, openCodeAPIRequest{
		method: http.MethodGet,
		path:   openCodeSessionPath(sessionID, "/message"),
		query:  q,
	})
	if err != nil {
		var apiErr *openCodeAPIError
		if errors.As(err, &apiErr) && apiErr.status == http.StatusNotFound {
			return openCodeMessagesPage{}, fmt.Errorf("opencode セッションが見つからない: %s", sessionID)
		}
		return openCodeMessagesPage{}, fmt.Errorf("opencode のメッセージ一覧を取得できない: %w", err)
	}
	var page openCodeMessagesPage
	if err := json.Unmarshal(body, &page); err != nil {
		return openCodeMessagesPage{}, fmt.Errorf("opencode のメッセージ一覧を解釈できない: %w", err)
	}
	return page, nil
}

// fetchOpenCodeMessages は GET /api/session/<session>/message から新しい順の
// 要約を返す。before にはメッセージ ID を渡し、それより古いメッセージだけを
// 返す。limit は既定 20 件、上限 50 件に収める。
func (s *Server) fetchOpenCodeMessages(ctx context.Context, sess *Session, sessionID string, limit int, before string, maxTextArg ...int) ([]openCodeMessageSummary, error) {
	if limit < 0 {
		return nil, fmt.Errorf("limit の値が不正")
	}
	maxText := 0
	if len(maxTextArg) > 0 {
		maxText = maxTextArg[0]
	}
	if maxText < 0 {
		return nil, fmt.Errorf("max_text の値が不正")
	}
	maxText = clampOpenCodeMessageTextMax(maxText)
	if limit == 0 {
		limit = openCodeMessagesDefaultLimit
	}
	if limit > openCodeMessagesMaxLimit {
		limit = openCodeMessagesMaxLimit
	}
	before = strings.TrimSpace(before)
	if before == "" {
		page, err := s.fetchOpenCodeMessagePage(ctx, sess, sessionID, url.Values{
			"order": {"desc"},
			"limit": {strconv.Itoa(limit)},
		})
		if err != nil {
			return nil, err
		}
		return summarizeOpenCodeMessages(page.Data, limit, maxText), nil
	}
	out := make([]openCodeMessageSummary, 0, limit)
	seen := map[string]bool{}
	q := url.Values{
		"order": {"desc"},
		"limit": {strconv.Itoa(openCodeMessagesMaxLimit)},
	}
	started := false
	lastCursor := ""
	for pageNum := 0; pageNum < openCodeMessagesMaxPages; pageNum++ {
		page, err := s.fetchOpenCodeMessagePage(ctx, sess, sessionID, q)
		if err != nil {
			return nil, err
		}
		for _, item := range page.Data {
			if item.ID != "" && seen[item.ID] {
				continue
			}
			if item.ID != "" {
				seen[item.ID] = true
			}
			if !started {
				if item.ID == before {
					started = true
				}
				continue
			}
			out = append(out, summarizeOpenCodeMessage(item, maxText))
			if len(out) >= limit {
				return out, nil
			}
		}
		next := page.Cursor.Next
		if next == "" || next == lastCursor {
			if !started {
				return nil, fmt.Errorf("opencode のメッセージが見つからない: %s", before)
			}
			return out, nil
		}
		lastCursor = next
		q = url.Values{
			"limit":  {strconv.Itoa(openCodeMessagesMaxLimit)},
			"cursor": {next},
		}
	}
	if !started {
		return nil, fmt.Errorf("opencode のメッセージが見つからない: %s", before)
	}
	return out, nil
}

// fetchOpenCodeSkills は GET /api/skill を /work の location で呼び、スキルの
// 一覧を表示用に要約して返す。full が false なら説明文を既定の長さに切り詰める。
func (s *Server) fetchOpenCodeSkills(ctx context.Context, sess *Session, fullArg ...bool) ([]openCodeSkillSummary, error) {
	full := len(fullArg) > 0 && fullArg[0]
	body, err := s.openCodeRequest(ctx, sess, openCodeAPIRequest{
		method: http.MethodGet,
		path:   "/api/skill",
		headers: map[string]string{
			// opencode は location のディレクトリを URL エンコードした値で受け取る。
			"x-opencode-directory": url.PathEscape(openCodeWorkDirectory),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("opencode のスキル一覧を取得できない: %w", err)
	}
	var doc struct {
		Data []struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("opencode のスキル一覧を解釈できない: %w", err)
	}
	out := make([]openCodeSkillSummary, 0, len(doc.Data))
	for _, item := range doc.Data {
		if len(out) >= openCodeSkillsLimit {
			break
		}
		description := strings.TrimSpace(item.Description)
		if !full {
			description = truncateRunes(item.Description, openCodeSkillDescriptionRunes)
		}
		out = append(out, openCodeSkillSummary{
			ID:          truncateRunes(item.ID, openCodeSkillIDMaxRunes),
			Name:        truncateRunes(item.Name, openCodeSkillNameMaxRunes),
			Description: description,
		})
	}
	return out, nil
}

func openCodeSessionHTTPError(err error, sessionID, action string) error {
	var apiErr *openCodeAPIError
	if errors.As(err, &apiErr) && apiErr.status == http.StatusNotFound {
		return fmt.Errorf("opencode セッションが見つからない: %s", sessionID)
	}
	return fmt.Errorf("%s: %w", action, err)
}

// createOpenCodeSession は POST /api/session で新しいセッションを作り、その ID を返す。
func (s *Server) createOpenCodeSession(ctx context.Context, sess *Session, title, directory string) (string, error) {
	title = strings.TrimSpace(title)
	directory = strings.TrimSpace(directory)
	if directory == "" {
		directory = openCodeWorkDirectory
	}
	payload := struct {
		Title    string `json:"title,omitempty"`
		Location struct {
			Directory string `json:"directory"`
		} `json:"location"`
	}{Title: title}
	payload.Location.Directory = directory
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	resp, err := s.openCodeRequest(ctx, sess, openCodeAPIRequest{
		method: http.MethodPost,
		path:   "/api/session",
		body:   body,
	})
	if err != nil {
		return "", fmt.Errorf("opencode のセッションを作成できない: %w", err)
	}
	var doc struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp, &doc); err != nil {
		return "", fmt.Errorf("opencode のセッション作成結果を解釈できない: %w", err)
	}
	id := strings.TrimSpace(doc.Data.ID)
	if id == "" {
		return "", errors.New("opencode のセッション作成結果に id が無い")
	}
	return id, nil
}

func cleanOpenCodePromptText(text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New("text を指定してください")
	}
	if utf8.RuneCountInString(text) > openCodePromptTextMaxRunes {
		return "", fmt.Errorf("text は %d 文字までです", openCodePromptTextMaxRunes)
	}
	return text, nil
}

func cleanOpenCodePromptSkills(skills []openCodePromptSkill) ([]openCodePromptSkill, error) {
	if len(skills) == 0 {
		return nil, nil
	}
	out := make([]openCodePromptSkill, 0, len(skills))
	for _, skill := range skills {
		id := strings.TrimSpace(skill.ID)
		if id == "" {
			return nil, errors.New("skills の id を指定してください")
		}
		out = append(out, openCodePromptSkill{ID: id})
	}
	return out, nil
}

// promptOpenCodeSession は POST /api/session/<session>/prompt でメッセージを送り、
// 受け付けられたメッセージの ID を返す。
func (s *Server) promptOpenCodeSession(ctx context.Context, sess *Session, sessionID, text string, skills []openCodePromptSkill) (string, error) {
	text, err := cleanOpenCodePromptText(text)
	if err != nil {
		return "", err
	}
	skills, err = cleanOpenCodePromptSkills(skills)
	if err != nil {
		return "", err
	}
	payload := struct {
		Text   string                `json:"text"`
		Skills []openCodePromptSkill `json:"skills,omitempty"`
	}{Text: text, Skills: skills}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	resp, err := s.openCodeRequest(ctx, sess, openCodeAPIRequest{
		method: http.MethodPost,
		path:   openCodeSessionPath(sessionID, "/prompt"),
		body:   body,
	})
	if err != nil {
		return "", openCodeSessionHTTPError(err, sessionID, "opencode にプロンプトを送れない")
	}
	var doc struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp, &doc); err != nil {
		return "", fmt.Errorf("opencode のプロンプト応答を解釈できない: %w", err)
	}
	id := strings.TrimSpace(doc.Data.ID)
	if id == "" {
		return "", errors.New("opencode のプロンプト応答に id が無い")
	}
	return id, nil
}

// interruptOpenCodeSession は POST /api/session/<session>/interrupt を送り、
// 実行中のエージェントを中断できたかを返す。
func (s *Server) interruptOpenCodeSession(ctx context.Context, sess *Session, sessionID string) (bool, error) {
	resp, err := s.openCodeRequest(ctx, sess, openCodeAPIRequest{
		method: http.MethodPost,
		path:   openCodeSessionPath(sessionID, "/interrupt"),
	})
	if err != nil {
		return false, openCodeSessionHTTPError(err, sessionID, "opencode のセッションを中断できない")
	}
	var doc struct {
		Interrupted bool `json:"interrupted"`
	}
	if err := json.Unmarshal(resp, &doc); err != nil {
		return false, fmt.Errorf("opencode の中断応答を解釈できない: %w", err)
	}
	return doc.Interrupted, nil
}

// deleteOpenCodeSession は DELETE /api/session/<session> でセッションを削除する。
func (s *Server) deleteOpenCodeSession(ctx context.Context, sess *Session, sessionID string) error {
	if _, err := s.openCodeRequest(ctx, sess, openCodeAPIRequest{
		method: http.MethodDelete,
		path:   openCodeSessionPath(sessionID, ""),
	}); err != nil {
		return openCodeSessionHTTPError(err, sessionID, "opencode のセッションを削除できない")
	}
	return nil
}
