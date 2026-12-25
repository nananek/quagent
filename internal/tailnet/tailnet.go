// Package tailnet は quagent hub に内蔵する Tailscale (tsnet) ノードを扱う。
//
// purrmit の実行用ノードとは目的が異なるため、扱いを意図的に変えている。
//   - hub は常駐の Web UI なので、認証キー (TS_AUTHKEY / AuthKey) を付けない。
//     未ログイン時は tsnet が出力するログイン URL をログへ流し、運用者がログインする。
//   - ノード名と URL を安定させるため Ephemeral にしない。
//   - state はホストの永続領域の下に 0700 で保存し、停止時にも消さない。
package tailnet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"

	"tailscale.com/tsnet"
)

const (
	// DefaultHostname は tailnet 上のノード名の既定値。
	DefaultHostname = "quagent-hub"
	// DefaultPort は tailnet 内で HTTPS を待ち受けるポートの既定値。
	DefaultPort = 443
)

// NormalizeDNSName は Status.Self.DNSName から末尾のドットと前後の空白を除く。
func NormalizeDNSName(raw string) string {
	return strings.TrimSuffix(strings.TrimSpace(raw), ".")
}

// BaseURLFromDNSName は tsnet ノードの DNS 名から https://<DNS名> を導出する。
func BaseURLFromDNSName(raw string) (string, error) {
	name := NormalizeDNSName(raw)
	if name == "" {
		return "", errors.New("tsnet の DNS 名が空のため base_url を導出できない")
	}
	if strings.ContainsAny(name, " \t\r\n/\\?#@:") {
		return "", fmt.Errorf("tsnet の DNS 名が不正: %q", raw)
	}
	u, err := url.Parse("https://" + name)
	if err != nil || u.Hostname() != name || u.Port() != "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("tsnet の DNS 名が不正: %q", raw)
	}
	return "https://" + name, nil
}

// ResolveBaseURL は外部から見た基点 URL を決める。
// 明示指定があればそれを優先し、無ければ tsnet 有効時に DNS 名から導出する。
func ResolveBaseURL(explicit string, tsnetEnabled bool, dnsName string) (string, error) {
	if base := strings.TrimRight(strings.TrimSpace(explicit), "/"); base != "" {
		return base, nil
	}
	if !tsnetEnabled {
		return "", nil
	}
	return BaseURLFromDNSName(dnsName)
}

// EnsureStateDir は tsnet の state ディレクトリを 0700 で用意する。
// 既存のディレクトリは権限を 0700 に引き締める。中身は消さない。
func EnsureStateDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return errors.New("tsnet の state ディレクトリが空")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("tsnet の state ディレクトリを作れない (%s): %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("tsnet の state ディレクトリの権限を設定できない (%s): %w", dir, err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("tsnet の state ディレクトリを確認できない (%s): %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("tsnet の state ディレクトリがディレクトリではない (%s)", dir)
	}
	if info.Mode().Perm() != 0o700 {
		return fmt.Errorf("tsnet の state ディレクトリの権限が 0700 ではない (%s: %o)", dir, info.Mode().Perm())
	}
	return nil
}

// Config は内蔵 Tailscale ノードの設定。
type Config struct {
	Hostname string
	Dir      string
	Port     int
	Logger   func(string)
}

func newTSNetServer(cfg Config) *tsnet.Server {
	hostname := strings.TrimSpace(cfg.Hostname)
	if hostname == "" {
		hostname = DefaultHostname
	}
	logf := cfg.Logger
	if logf == nil {
		logf = func(string) {}
	}
	return &tsnet.Server{
		Hostname: hostname,
		Dir:      cfg.Dir,
		// AuthKey は設定しない。未ログイン時は tsnet が UserLogf にログイン URL を
		// 出力するので、握りつぶさずにそのままログへ流す。
		// Ephemeral も false のまま (state から同じノードとして復帰する)。
		UserLogf: func(format string, args ...any) {
			logf("tsnet: " + fmt.Sprintf(format, args...))
		},
	}
}

// Server は起動済みの tsnet ノードと HTTPS リスナー。
type Server struct {
	ts       *tsnet.Server
	listener net.Listener
	dir      string
	dnsName  string

	mu     sync.Mutex
	closed bool
}

// Start は tsnet ノードを起動し、tailnet 上の HTTPS リスナーを返す。
// 未ログインなら tsnet のログイン URL がログへ出て、ログイン完了まで待つ。
func Start(ctx context.Context, cfg Config) (*Server, error) {
	if strings.TrimSpace(cfg.Dir) == "" {
		return nil, errors.New("tsnet の state ディレクトリが未指定")
	}
	if err := EnsureStateDir(cfg.Dir); err != nil {
		return nil, err
	}
	if cfg.Port <= 0 {
		cfg.Port = DefaultPort
	}
	ts := newTSNetServer(cfg)
	status, err := ts.Up(ctx)
	if err != nil {
		_ = ts.Close()
		return nil, fmt.Errorf("tsnet に接続できない: %w", err)
	}
	if status == nil || status.Self == nil {
		_ = ts.Close()
		return nil, errors.New("tsnet の status に Self がない")
	}
	dnsName := NormalizeDNSName(status.Self.DNSName)
	ln, err := ts.ListenTLS("tcp", fmt.Sprintf(":%d", cfg.Port))
	if err != nil {
		_ = ts.Close()
		return nil, fmt.Errorf("tsnet で HTTPS を待ち受けできない (:%d): %w", cfg.Port, err)
	}
	return &Server{
		ts:       ts,
		listener: ln,
		dir:      cfg.Dir,
		dnsName:  dnsName,
	}, nil
}

// Listener は tailnet 上の HTTPS リスナーを返す。
func (s *Server) Listener() net.Listener {
	if s == nil {
		return nil
	}
	return s.listener
}

// DNSName はノードの DNS 名 (末尾のドット無し) を返す。
func (s *Server) DNSName() string {
	if s == nil {
		return ""
	}
	return s.dnsName
}

// ListenTLS は同じ tsnet ノードで追加の HTTPS ポートを待ち受ける。
func (s *Server) ListenTLS(port int) (net.Listener, error) {
	if s == nil || port <= 0 || port > 65535 {
		return nil, errors.New("tsnet の待ち受けポートが不正")
	}
	s.mu.Lock()
	ts := s.ts
	closed := s.closed
	s.mu.Unlock()
	if closed || ts == nil {
		return nil, errors.New("tsnet は閉じている")
	}
	return ts.ListenTLS("tcp", fmt.Sprintf(":%d", port))
}

// StateDir は使用している state ディレクトリを返す。
func (s *Server) StateDir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// Close はリスナーと tsnet ノードを閉じる。state ディレクトリは消さない。
func (s *Server) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	ln := s.listener
	ts := s.ts
	s.listener = nil
	s.ts = nil
	s.mu.Unlock()

	var firstErr error
	if ln != nil {
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) && firstErr == nil {
			firstErr = err
		}
	}
	if ts != nil {
		if err := ts.Close(); err != nil && !errors.Is(err, net.ErrClosed) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
