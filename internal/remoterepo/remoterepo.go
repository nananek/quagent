// Package remoterepo はリモートリポジトリの URL と許可リストを正規化・照合する。
package remoterepo

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// Ref はリモート URL を正規化した照合キー。
type Ref struct {
	Scheme   string // https / ssh / file
	HostKey  string // host[:port] (小文字、既定ポートは除く)
	Path     string // ホスト上のリポジトリパス (file のときは空)
	FilePath string // file:// の正規化済み絶対パス
}

// Rule は allowed_hosts の 1 項目を正規化したもの。
// File が空でなければ file:// のパス接頭辞、そうでなければ Host (と Path 接頭辞)。
type Rule struct {
	File string
	Host string
	Path string
}

// RedactURL はエラーやログに出す URL から資格情報を除く。URL の
// userinfo と ssh の user:pass@ を落とし、query / fragment も落とす。
func RedactURL(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.Contains(s, "://") {
		s = StripURLCredentials(s)
	} else if at := strings.Index(s, "@"); at > 0 && strings.Contains(s[:at], ":") {
		s = s[at+1:]
	}
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	return s
}

// StripURLCredentials は URL の authority にある userinfo を落とす。パスに
// @ を含む URL で LastIndex を使わないよう、authority (最初の / まで) だけを見る。
func StripURLCredentials(s string) string {
	i := strings.Index(s, "://")
	if i < 0 {
		return s
	}
	rest := s[i+3:]
	slash := strings.Index(rest, "/")
	authority := rest
	if slash >= 0 {
		authority = rest[:slash]
	}
	at := strings.LastIndex(authority, "@")
	if at < 0 {
		return s
	}
	return s[:i+3] + rest[at+1:]
}

// ParseURL は remote の URL を正規化する。https / ssh / file と、
// scp 形式 (user@host:path) に対応する。資格情報 (userinfo) 入りの URL は拒否する。
func ParseURL(raw string) (Ref, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Ref{}, errors.New("remote の URL が空")
	}
	if strings.HasPrefix(s, "-") {
		return Ref{}, errors.New("remote の URL が - で始まっている")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return Ref{}, errors.New("remote の URL に制御文字がある")
		}
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return Ref{}, errors.New("remote の URL を解釈できない")
		}
		scheme := strings.ToLower(u.Scheme)
		if u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
			return Ref{}, errors.New("query / fragment 付きの remote には対応していない")
		}
		switch scheme {
		case "https":
			if u.User != nil {
				return Ref{}, errors.New("remote の URL に資格情報 (userinfo) が埋め込まれている")
			}
			hostKey, err := normalizeHostPort(u.Hostname(), u.Port(), "443", false)
			if err != nil {
				return Ref{}, err
			}
			p, err := normalizeRepoPath(u.Path)
			if err != nil {
				return Ref{}, err
			}
			return Ref{Scheme: "https", HostKey: hostKey, Path: p}, nil
		case "ssh":
			if u.User != nil {
				if _, hasPass := u.User.Password(); hasPass || strings.Contains(u.User.String(), ":") {
					return Ref{}, errors.New("remote の URL に資格情報 (userinfo) が埋め込まれている")
				}
				if u.User.Username() == "" {
					return Ref{}, errors.New("remote の URL のユーザー名が空")
				}
			}
			hostKey, err := normalizeHostPort(u.Hostname(), u.Port(), "22", false)
			if err != nil {
				return Ref{}, err
			}
			p, err := normalizeRepoPath(u.Path)
			if err != nil {
				return Ref{}, err
			}
			return Ref{Scheme: "ssh", HostKey: hostKey, Path: p}, nil
		case "file":
			if u.User != nil {
				return Ref{}, errors.New("remote の URL に資格情報 (userinfo) が埋め込まれている")
			}
			if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
				return Ref{}, errors.New("file:// のホスト部には対応していない")
			}
			fp, err := canonicalFilePath(u.Path)
			if err != nil {
				return Ref{}, err
			}
			return Ref{Scheme: "file", FilePath: fp}, nil
		default:
			return Ref{}, fmt.Errorf("remote の scheme %q には対応していない (https / ssh / file)", u.Scheme)
		}
	}
	// scp 形式 (user@host:path)。user に : を含むものは資格情報として拒否する。
	at := strings.Index(s, "@")
	if at <= 0 {
		return Ref{}, errors.New("remote の URL は https / ssh / file か scp 形式 (user@host:path) にする")
	}
	user := s[:at]
	if strings.Contains(user, ":") {
		return Ref{}, errors.New("remote の URL に資格情報 (userinfo) が埋め込まれている")
	}
	if strings.ContainsAny(user, "/") {
		return Ref{}, errors.New("remote の URL のユーザーが不正")
	}
	restAll := s[at+1:]
	colon := strings.Index(restAll, ":")
	if colon <= 0 {
		return Ref{}, errors.New("remote の URL の形式が不正")
	}
	host, rest := restAll[:colon], restAll[colon+1:]
	if rest == "" || strings.HasPrefix(rest, ":") {
		return Ref{}, errors.New("remote の URL の形式が不正")
	}
	host = trimHostBrackets(host)
	if strings.ContainsAny(host, "/@") {
		return Ref{}, errors.New("remote の URL のホストが不正")
	}
	hostKey, err := normalizeHostPort(host, "", "22", false)
	if err != nil {
		return Ref{}, err
	}
	p, err := normalizeRepoPath(rest)
	if err != nil {
		return Ref{}, err
	}
	return Ref{Scheme: "ssh", HostKey: hostKey, Path: p}, nil
}

// ParseRule は allowed_hosts の 1 項目を解釈する。host[:port][/path] と
// file:///path/prefix を受け付ける。任意で https:// / ssh:// の接頭辞も許す。
func ParseRule(entry string) (Rule, error) {
	s := strings.TrimSpace(entry)
	if s == "" {
		return Rule{}, errors.New("allowed_hosts に空の項目がある")
	}
	if strings.HasPrefix(s, "-") {
		return Rule{}, errors.New("allowed_hosts の項目が - で始まっている")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return Rule{}, errors.New("allowed_hosts に制御文字がある")
		}
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return Rule{}, errors.New("allowed_hosts の URL を解釈できない")
		}
		if u.User != nil {
			return Rule{}, errors.New("allowed_hosts に資格情報は書けない")
		}
		if u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
			return Rule{}, errors.New("allowed_hosts に query / fragment は書けない")
		}
		switch strings.ToLower(u.Scheme) {
		case "file":
			if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
				return Rule{}, errors.New("allowed_hosts の file:// にホスト部は書けない")
			}
			fp, err := canonicalFilePath(u.Path)
			if err != nil {
				return Rule{}, err
			}
			return Rule{File: fp}, nil
		case "https", "ssh":
			hostKey, err := normalizeHostPort(u.Hostname(), u.Port(), "", true)
			if err != nil {
				return Rule{}, err
			}
			p, err := normalizeRulePath(u.Path)
			if err != nil {
				return Rule{}, err
			}
			return Rule{Host: hostKey, Path: p}, nil
		default:
			return Rule{}, fmt.Errorf("allowed_hosts の scheme %q には対応していない", u.Scheme)
		}
	}
	hostpart, pathpart, _ := strings.Cut(s, "/")
	if strings.Contains(hostpart, "@") {
		return Rule{}, errors.New("allowed_hosts に資格情報は書けない")
	}
	host, port, err := parseRuleHostPort(hostpart)
	if err != nil {
		return Rule{}, err
	}
	hostKey, err := normalizeHostPort(host, port, "", true)
	if err != nil {
		return Rule{}, err
	}
	p, err := normalizeRulePath(pathpart)
	if err != nil {
		return Rule{}, err
	}
	return Rule{Host: hostKey, Path: p}, nil
}

// parseRuleHostPort は allowed_hosts のホスト部 (host か host:port か [v6]:port) を分ける。
func parseRuleHostPort(s string) (host, port string, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", errors.New("ホストが空")
	}
	if strings.HasPrefix(s, "[") {
		if h, p, err := net.SplitHostPort(s); err == nil {
			return h, p, nil
		}
		if strings.HasSuffix(s, "]") {
			return trimHostBrackets(s), "", nil
		}
		return "", "", errors.New("ホストの形式が不正")
	}
	switch strings.Count(s, ":") {
	case 0:
		return s, "", nil
	case 1:
		h, p, _ := strings.Cut(s, ":")
		if h == "" || p == "" {
			return "", "", errors.New("ホストまたはポートが空")
		}
		if _, err := strconv.Atoi(p); err != nil {
			return "", "", errors.New("ポートが数値でない")
		}
		return h, p, nil
	default:
		if net.ParseIP(s) != nil {
			return s, "", nil
		}
		return "", "", errors.New("ホストの形式が不正 (IPv6 は [ ] で囲む)")
	}
}

// normalizeHostPort はホストとポートを照合用のキーにする。ホストは小文字にし、
// 末尾のドットを落とす。rule のときは既定ポート (22/443/80) を省略扱いにする。
// リモート側は scheme の既定ポートだけを落とす (例: https の :443)。
func normalizeHostPort(host, port, defPort string, rule bool) (string, error) {
	host = strings.ToLower(strings.TrimRight(strings.TrimSpace(host), "."))
	if err := validateHost(host); err != nil {
		return "", err
	}
	port = strings.TrimSpace(port)
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("ポートが不正: %q", port)
		}
		port = strconv.Itoa(n)
	}
	if rule {
		switch port {
		case "22", "443", "80":
			port = ""
		}
	} else if port == defPort {
		port = ""
	}
	if port == "" {
		if strings.Contains(host, ":") {
			return "[" + host + "]", nil
		}
		return host, nil
	}
	return net.JoinHostPort(host, port), nil
}

func validateHost(host string) error {
	if host == "" {
		return errors.New("ホストが空")
	}
	if net.ParseIP(host) != nil {
		return nil
	}
	if strings.ContainsAny(host, "/:@[] ") {
		return fmt.Errorf("ホストが不正: %q", host)
	}
	for _, r := range host {
		ok := r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.' || r == '_'
		if !ok {
			return fmt.Errorf("ホストが不正: %q", host)
		}
	}
	if strings.HasPrefix(host, ".") || strings.Contains(host, "..") {
		return fmt.Errorf("ホストが不正: %q", host)
	}
	return nil
}

func trimHostBrackets(h string) string {
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		return h[1 : len(h)-1]
	}
	return h
}

// normalizeRepoPath はリポジトリのパスを照合用にそろえる (前後の / と .git を除く)。
func normalizeRepoPath(raw string) (string, error) {
	p, err := normalizePathSegments(raw)
	if err != nil {
		return "", err
	}
	if p == "" {
		return "", errors.New("remote のリポジトリパスが空")
	}
	return p, nil
}

// normalizeRulePath は allowed_hosts のパス接頭辞をそろえる。空は「全リポジトリ」。
func normalizeRulePath(raw string) (string, error) {
	return normalizePathSegments(raw)
}

func normalizePathSegments(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "/")
	s = strings.TrimSuffix(s, ".git")
	s = strings.Trim(s, "/")
	if s == "" {
		return "", nil
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", errors.New("リポジトリのパスが不正")
		}
		if strings.ContainsAny(seg, "\\\x00 \t\r\n") {
			return "", errors.New("リポジトリのパスに使えない文字がある")
		}
	}
	return s, nil
}

// canonicalFilePath は file:// のパスを絶対パスにそろえる。存在するパスは
// シンボリックリンクも解いて、接頭辞の照合をすり抜けられないようにする。
func canonicalFilePath(p string) (string, error) {
	if p == "" || !strings.HasPrefix(p, "/") {
		return "", errors.New("file:// は絶対パスで指定する")
	}
	c := path.Clean(p)
	if real, err := filepath.EvalSymlinks(c); err == nil {
		c = real
	}
	return c, nil
}

func pathWithin(p, dir string) bool {
	if dir == "/" {
		return strings.HasPrefix(p, "/")
	}
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// Allowed は正規化した remote が許可リストのどれかに一致するかを返す。
func Allowed(ref Ref, rules []Rule) bool {
	for _, r := range rules {
		if r.File != "" {
			if ref.Scheme == "file" && pathWithin(ref.FilePath, r.File) {
				return true
			}
			continue
		}
		if ref.Scheme == "file" {
			continue
		}
		if ref.HostKey != r.Host {
			continue
		}
		if r.Path == "" || ref.Path == r.Path || strings.HasPrefix(ref.Path, r.Path+"/") {
			return true
		}
	}
	return false
}

// ValidateBranch はブランチ名の形を確かめる。git の ref として通る形の
// うち、危険なもの (パス遡行や、ハイフン始まりで選択肢と見紛う形) を落とす。
func ValidateBranch(name string) error {
	if name == "" || len(name) > 255 {
		return fmt.Errorf("ブランチ名が不正: %q", name)
	}
	if strings.HasPrefix(name, "-") || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "/") ||
		strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".lock") ||
		strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") {
		return fmt.Errorf("ブランチ名が不正: %q", name)
	}
	for _, r := range name {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '-' || r == '_' || r == '.' || r == '/'
		if !ok {
			return fmt.Errorf("ブランチ名が不正: %q", name)
		}
	}
	return nil
}
