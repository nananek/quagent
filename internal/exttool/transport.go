package exttool

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// ValidUnixSocketPath は host 上の Unix domain socket として指定できる形かを
// 返す。相対パスは quagent の起動ディレクトリに依存してしまうため受け付けず、
// 絶対パスか Linux の抽象ソケット (@名前) だけを許す。~/... は呼び出し側で
// 展開してから渡す。
func ValidUnixSocketPath(socket string) bool {
	if socket == "" || strings.ContainsFunc(socket, unicode.IsControl) {
		return false
	}
	if strings.HasPrefix(socket, "@") {
		return len(socket) > 1
	}
	return filepath.IsAbs(socket)
}

// HTTPPath は socket 接続で使う HTTP パスを検証し、先頭の / を補って返す。
// 空文字はそのまま返す (既定値は接続先の種類ごとに呼び出し側が決める)。
// クエリやフラグメントは、パスと取り違えやすいため受け付けない。
func HTTPPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", nil
	}
	if strings.ContainsAny(path, "?#\\") || strings.ContainsFunc(path, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r)
	}) {
		return "", fmt.Errorf("path はクエリや空白を含まない HTTP パスにする: %q", path)
	}
	u, err := url.Parse(path)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Opaque != "" {
		return "", fmt.Errorf("path は HTTP パスにする: %q", path)
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return path, nil
}

// UnixHTTPTransport は Unix domain socket へ HTTP リクエストを送る
// Transport を返す。環境変数のプロキシは使わない (socket へ直接つなぐ)。
// リクエスト URL のホスト名は接続先ではなく Host ヘッダーとしてだけ使われる。
func UnixHTTPTransport(socket string) *http.Transport {
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		},
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          4,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}
