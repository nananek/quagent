// Package dockerproxy は rootless Docker の API ソケットの手前に立ち、
// privileged コンテナや危険なマウント要求を拒否する。
package dockerproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Command はゲスト内でプロキシを起動する隠しサブコマンド名。
const Command = "__docker_proxy"

// maxJSONBody は検査する Docker API の JSON 本文の上限。
const maxJSONBody = 8 << 20

// Run は隠しサブコマンド `__docker_proxy` の本体。
func Run(args []string) error {
	fs := flag.NewFlagSet(Command, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listen := fs.String("listen", "", "待ち受ける Unix socket")
	backend := fs.String("backend", "", "Docker daemon の Unix socket")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *listen == "" || *backend == "" {
		return errors.New("--listen と --backend が必要")
	}
	return Serve(*listen, *backend)
}

// Serve は listen で待ち受け、backend へ HTTP を中継する。
func Serve(listen, backend string) error {
	if err := os.MkdirAll(filepath.Dir(listen), 0o700); err != nil {
		return err
	}
	if st, err := os.Lstat(listen); err == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("待ち受け先が socket ではない: %s", listen)
		}
		if err := os.Remove(listen); err != nil {
			return err
		}
	}
	l, err := net.Listen("unix", listen)
	if err != nil {
		return err
	}
	defer l.Close()
	_ = os.Chmod(listen, 0o660)
	srv := &http.Server{
		Handler:           NewHandler(backend),
		ReadHeaderTimeout: 10 * time.Second,
	}
	err = srv.Serve(l)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// NewHandler は Docker API を検査して backend へ中継するハンドラを返す。
func NewHandler(backend string) http.Handler {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", backend)
		},
		DisableCompression: true,
	}
	rp := &httputil.ReverseProxy{
		Director: func(r *http.Request) {
			r.URL.Scheme = "http"
			r.URL.Host = "docker"
			r.Host = "docker"
		},
		Transport: tr,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeDockerError(w, http.StatusBadGateway, "Docker daemon に接続できない: "+err.Error())
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := ValidateRequest(r); err != nil {
			writeDockerError(w, http.StatusForbidden, err.Error())
			return
		}
		rp.ServeHTTP(w, r)
	})
}

func writeDockerError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": "quagent: " + msg})
}

// ValidateRequest は Docker API リクエストを検査する。本文を読んだ場合は
// 元に戻すので、呼び出し側はそのまま backend へ中継できる。
func ValidateRequest(r *http.Request) error {
	sub := apiSubpath(r.URL.Path)
	if deniedAPIPath(sub) {
		return fmt.Errorf("この Docker API (%s) は許可されていない", sub)
	}
	if r.Body == nil || !needsBodyCheck(r.Method, sub) {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxJSONBody+1))
	if err != nil {
		return fmt.Errorf("リクエスト本文を読めない: %w", err)
	}
	r.Body.Close()
	if len(raw) > maxJSONBody {
		return errors.New("リクエスト本文が大きすぎる")
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("JSON 本文を解釈できない: %w", err)
	}
	if err := checkDangerousValue(v); err != nil {
		return err
	}
	return nil
}

func apiSubpath(p string) string {
	if !strings.HasPrefix(p, "/") {
		return p
	}
	parts := strings.SplitN(strings.TrimPrefix(p, "/"), "/", 2)
	if len(parts) == 2 && isAPIVersion(parts[0]) {
		return "/" + parts[1]
	}
	return p
}

func isAPIVersion(s string) bool {
	if len(s) < 2 || s[0] != 'v' || !strings.Contains(s, ".") {
		return false
	}
	for _, r := range s[1:] {
		if (r < '0' || r > '9') && r != '.' {
			return false
		}
	}
	return true
}

func deniedAPIPath(sub string) bool {
	for _, p := range []string{"/plugins", "/swarm", "/services", "/nodes", "/secrets", "/configs"} {
		if sub == p || strings.HasPrefix(sub, p+"/") {
			return true
		}
	}
	return false
}

func needsBodyCheck(method, sub string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
	default:
		return false
	}
	switch {
	case sub == "/containers/create", sub == "/volumes/create":
		return true
	case strings.HasPrefix(sub, "/containers/"):
		return strings.HasSuffix(sub, "/update") || strings.HasSuffix(sub, "/exec")
	}
	return false
}

func checkDangerousValue(v any) error {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			key := strings.ToLower(k)
			switch key {
			case "privileged":
				if truthy(val) {
					return errors.New("privileged コンテナは許可されていない")
				}
			case "capadd":
				if nonEmpty(val) {
					return errors.New("cap_add は許可されていない")
				}
			case "devices":
				if nonEmpty(val) {
					return errors.New("devices の追加は許可されていない")
				}
			case "securityopt":
				if containsUnconfined(val) {
					return errors.New("seccomp / AppArmor の unconfined は許可されていない")
				}
			case "pidmode", "ipcmode", "utsmode", "usernsmode":
				if strings.EqualFold(stringValue(val), "host") {
					return fmt.Errorf("%s=host は許可されていない", k)
				}
			case "binds":
				if err := checkBinds(val); err != nil {
					return err
				}
			case "mounts":
				if err := checkMounts(val); err != nil {
					return err
				}
			case "driveropts":
				if err := checkDriverOpts(val); err != nil {
					return err
				}
			}
			if err := checkDangerousValue(val); err != nil {
				return err
			}
		}
	case []any:
		for _, e := range x {
			if err := checkDangerousValue(e); err != nil {
				return err
			}
		}
	}
	return nil
}

func truthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x == "1" || strings.EqualFold(x, "true")
	case json.Number:
		return x.String() != "0" && x.String() != ""
	}
	return false
}

func nonEmpty(v any) bool {
	switch x := v.(type) {
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	case string:
		return strings.TrimSpace(x) != ""
	}
	return v != nil
}

func stringValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func containsUnconfined(v any) bool {
	switch x := v.(type) {
	case string:
		return strings.Contains(strings.ToLower(x), "unconfined")
	case []any:
		for _, e := range x {
			if containsUnconfined(e) {
				return true
			}
		}
	case map[string]any:
		for _, e := range x {
			if containsUnconfined(e) {
				return true
			}
		}
	}
	return false
}

func checkBinds(v any) error {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	for _, e := range arr {
		s, ok := e.(string)
		if !ok {
			continue
		}
		src := strings.SplitN(s, ":", 2)[0]
		if err := checkHostPath(src); err != nil {
			return fmt.Errorf("bind mount を拒否: %w", err)
		}
	}
	return nil
}

func checkMounts(v any) error {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	for _, e := range arr {
		m, ok := e.(map[string]any)
		if !ok {
			continue
		}
		src := stringValue(m["Source"])
		typ := strings.ToLower(stringValue(m["Type"]))
		if src != "" && (typ == "bind" || strings.HasPrefix(src, "/")) {
			if err := checkHostPath(src); err != nil {
				return fmt.Errorf("mount を拒否: %w", err)
			}
		}
	}
	return nil
}

func checkDriverOpts(v any) error {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	for k, val := range m {
		s, _ := val.(string)
		if strings.EqualFold(k, "device") {
			if err := checkHostPath(s); err != nil {
				return fmt.Errorf("volume の bind を拒否: %w", err)
			}
		}
		for _, tok := range strings.Split(s, ",") {
			if strings.HasPrefix(tok, "device=") {
				if err := checkHostPath(strings.TrimPrefix(tok, "device=")); err != nil {
					return fmt.Errorf("volume の bind を拒否: %w", err)
				}
			}
		}
	}
	return nil
}

func checkHostPath(p string) error {
	if p == "" {
		return nil
	}
	if !strings.HasPrefix(p, "/") {
		// 相対パスや volume 名。Docker API では bind 元は絶対パスなので、
		// ここにパスらしきものが来たら念のため拒否する。
		if strings.Contains(p, "/") || p == "." || p == ".." {
			return fmt.Errorf("相対パスは許可されていない: %q", p)
		}
		return nil
	}
	c := filepath.Clean(p)
	if c == "/" {
		return errors.New("ルートディレクトリの bind は許可されていない")
	}
	resolved := resolveHostPath(c)
	if resolved == "/" {
		return errors.New("ルートディレクトリの bind は許可されていない")
	}
	for _, prefix := range []string{"/run", "/proc", "/sys", "/dev"} {
		if c == prefix || strings.HasPrefix(c, prefix+"/") ||
			resolved == prefix || strings.HasPrefix(resolved, prefix+"/") {
			return fmt.Errorf("%s 配下の bind は許可されていない", prefix)
		}
	}
	return nil
}

// resolveHostPath はシンボリックリンクを解決した実パスを返す。存在しない
// パスでも、最も深い既存の祖先まで解決してから残りの要素を連結する
// (/var/run/docker-real.sock のように末端ファイルが未作成でも /run 配下を
// 検出できるようにする)。
func resolveHostPath(p string) string {
	clean := filepath.Clean(p)
	cur := clean
	var rest []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(rest) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, rest[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		rest = append(rest, filepath.Base(cur))
		cur = parent
	}
}
