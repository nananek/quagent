package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nananek/quagent/internal/config"
)

// リモートリポジトリから VM をスポーンする経路 (段階2)。
//
// clone はホスト側の git 設定 (資格情報を含む) のまま host で行い、mirror clone
// したものを repo ごとの git bundle にして、ローカル repo と同じ受け渡しで VM へ
// 入れる。ホストの資格情報は VM へ渡さない。clone してよい remote は設定
// remote_repos.allowed_hosts で許可したホスト (とリポジトリの接頭辞) に限る。

const (
	// remoteCloneTimeout は host 側の git clone / bundle の上限。
	remoteCloneTimeout = 10 * time.Minute
)

// remoteRepoSpec は検証済みの 1 つのリモートリポジトリ。
type remoteRepoSpec struct {
	// RawURL は clone に使う URL。資格情報は含まない (ssh のユーザー名だけは許す)。
	RawURL string
	// URL はログ・登録に出す表示用の URL (userinfo を除く)。
	URL  string
	Name string
	// Branch は checkout するブランチ。空なら既定ブランチ。
	Branch string
}

// remoteRepoRef はリモート URL を正規化した照合キー。
type remoteRepoRef struct {
	scheme   string // https / ssh / file
	hostKey  string // host[:port] (小文字、既定ポートは除く)
	path     string // ホスト上のリポジトリパス (file のときは空)
	filePath string // file:// の正規化済み絶対パス
}

// remoteRepoRule は allowed_hosts の 1 項目を正規化したもの。
// file が空でなければ file:// のパス接頭辞、そうでなければ host (と path 接頭辞)。
type remoteRepoRule struct {
	file string
	host string
	path string
}

// redactRemoteURL はエラーやログに出す URL から資格情報を除く。
// https の userinfo と ssh の user:pass@ を落とし (ssh の user@ は残す)、
// URL の query / fragment も落とす (トークンを載せた URL を出さない)。
func redactRemoteURL(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.Contains(s, "://") {
		s = stripURLCredentials(s)
		if i := strings.IndexAny(s, "?#"); i >= 0 {
			s = s[:i]
		}
		return s
	}
	if at := strings.Index(s, "@"); at > 0 && strings.Contains(s[:at], ":") {
		return s[at+1:]
	}
	return s
}

// parseRemoteRepoURL は remote の URL を正規化する。https / ssh (git@host:path と
// ssh://) と、許可リストに明示されたときだけ使う file:// に対応する。
// 資格情報 (userinfo) 入りの URL は拒否する。
func parseRemoteRepoURL(raw string) (remoteRepoRef, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return remoteRepoRef{}, errors.New("remote の URL が空")
	}
	if strings.HasPrefix(s, "-") {
		return remoteRepoRef{}, errors.New("remote の URL が - で始まっている")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return remoteRepoRef{}, errors.New("remote の URL に制御文字がある")
		}
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			// url.Error は URL をそのまま含むことがあるので、元の文字列は出さない。
			return remoteRepoRef{}, errors.New("remote の URL を解釈できない")
		}
		scheme := strings.ToLower(u.Scheme)
		if u.RawQuery != "" || u.Fragment != "" {
			return remoteRepoRef{}, errors.New("query / fragment 付きの remote には対応していない")
		}
		switch scheme {
		case "https":
			if u.User != nil {
				return remoteRepoRef{}, errors.New("remote の URL に資格情報 (userinfo) が埋め込まれている")
			}
			hostKey, err := normalizeHostPort(u.Hostname(), u.Port(), "443", false)
			if err != nil {
				return remoteRepoRef{}, err
			}
			p, err := normalizeRepoPath(u.Path)
			if err != nil {
				return remoteRepoRef{}, err
			}
			return remoteRepoRef{scheme: "https", hostKey: hostKey, path: p}, nil
		case "ssh":
			if u.User != nil {
				if _, hasPass := u.User.Password(); hasPass || strings.Contains(u.User.String(), ":") {
					return remoteRepoRef{}, errors.New("remote の URL に資格情報 (userinfo) が埋め込まれている")
				}
				if u.User.Username() == "" {
					return remoteRepoRef{}, errors.New("remote の URL のユーザー名が空")
				}
			}
			hostKey, err := normalizeHostPort(u.Hostname(), u.Port(), "22", false)
			if err != nil {
				return remoteRepoRef{}, err
			}
			p, err := normalizeRepoPath(u.Path)
			if err != nil {
				return remoteRepoRef{}, err
			}
			return remoteRepoRef{scheme: "ssh", hostKey: hostKey, path: p}, nil
		case "file":
			if u.User != nil {
				return remoteRepoRef{}, errors.New("remote の URL に資格情報 (userinfo) が埋め込まれている")
			}
			if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
				return remoteRepoRef{}, errors.New("file:// のホスト部には対応していない")
			}
			fp, err := canonicalFilePath(u.Path)
			if err != nil {
				return remoteRepoRef{}, err
			}
			return remoteRepoRef{scheme: "file", filePath: fp}, nil
		default:
			return remoteRepoRef{}, fmt.Errorf("remote の scheme %q には対応していない (https / ssh / file)", u.Scheme)
		}
	}
	// scp 形式 (git@host:path)。user:pass@host:path のような資格情報は拒否する。
	if at := strings.Index(s, "@"); at > 0 && strings.Contains(s[:at], ":") {
		return remoteRepoRef{}, errors.New("remote の URL に資格情報 (userinfo) が埋め込まれている")
	}
	colon := strings.Index(s, ":")
	if colon <= 0 {
		return remoteRepoRef{}, errors.New("remote の URL の形式が不正")
	}
	left, rest := s[:colon], s[colon+1:]
	if rest == "" || strings.HasPrefix(rest, ":") {
		return remoteRepoRef{}, errors.New("remote の URL の形式が不正")
	}
	host := left
	if at := strings.Index(left, "@"); at >= 0 {
		user := left[:at]
		host = left[at+1:]
		if user == "" || host == "" || strings.ContainsAny(user, ":/") {
			return remoteRepoRef{}, errors.New("remote の URL のユーザーまたはホストが不正")
		}
	}
	host = trimHostBrackets(host)
	if strings.ContainsAny(host, "/@") {
		return remoteRepoRef{}, errors.New("remote の URL のホストが不正")
	}
	hostKey, err := normalizeHostPort(host, "", "22", false)
	if err != nil {
		return remoteRepoRef{}, err
	}
	p, err := normalizeRepoPath(rest)
	if err != nil {
		return remoteRepoRef{}, err
	}
	return remoteRepoRef{scheme: "ssh", hostKey: hostKey, path: p}, nil
}

// parseRemoteRepoRule は allowed_hosts の 1 項目を解釈する。host[:port][/path] と
// file:///path/prefix を受け付ける。任意で https:// / ssh:// の接頭辞も許す
// (ホストとパスの照合には使うが scheme の区別はしない)。
func parseRemoteRepoRule(entry string) (remoteRepoRule, error) {
	s := strings.TrimSpace(entry)
	if s == "" {
		return remoteRepoRule{}, errors.New("remote_repos.allowed_hosts に空の項目がある")
	}
	if strings.HasPrefix(s, "-") {
		return remoteRepoRule{}, fmt.Errorf("remote_repos.allowed_hosts の項目が - で始まっている: %q", s)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return remoteRepoRule{}, fmt.Errorf("remote_repos.allowed_hosts に制御文字がある: %q", s)
		}
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return remoteRepoRule{}, fmt.Errorf("remote_repos.allowed_hosts の URL を解釈できない: %q", redactRemoteURL(s))
		}
		if u.User != nil {
			return remoteRepoRule{}, fmt.Errorf("remote_repos.allowed_hosts に資格情報は書けない: %q", redactRemoteURL(s))
		}
		if u.RawQuery != "" || u.Fragment != "" {
			return remoteRepoRule{}, fmt.Errorf("remote_repos.allowed_hosts に query / fragment は書けない: %q", s)
		}
		switch strings.ToLower(u.Scheme) {
		case "file":
			if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
				return remoteRepoRule{}, fmt.Errorf("allowed_hosts の file:// にホスト部は書けない: %q", s)
			}
			fp, err := canonicalFilePath(u.Path)
			if err != nil {
				return remoteRepoRule{}, err
			}
			return remoteRepoRule{file: fp}, nil
		case "https", "ssh":
			hostKey, err := normalizeHostPort(u.Hostname(), u.Port(), "", true)
			if err != nil {
				return remoteRepoRule{}, fmt.Errorf("allowed_hosts %q: %w", redactRemoteURL(s), err)
			}
			p, err := normalizeRulePath(u.Path)
			if err != nil {
				return remoteRepoRule{}, fmt.Errorf("allowed_hosts %q: %w", redactRemoteURL(s), err)
			}
			return remoteRepoRule{host: hostKey, path: p}, nil
		default:
			return remoteRepoRule{}, fmt.Errorf("allowed_hosts の scheme %q には対応していない: %q", u.Scheme, s)
		}
	}
	hostpart, pathpart, _ := strings.Cut(s, "/")
	if strings.Contains(hostpart, "@") {
		return remoteRepoRule{}, fmt.Errorf("allowed_hosts に資格情報は書けない: %q", redactRemoteURL(s))
	}
	host, port, err := parseRuleHostPort(hostpart)
	if err != nil {
		return remoteRepoRule{}, fmt.Errorf("allowed_hosts %q: %w", s, err)
	}
	hostKey, err := normalizeHostPort(host, port, "", true)
	if err != nil {
		return remoteRepoRule{}, fmt.Errorf("allowed_hosts %q: %w", s, err)
	}
	p, err := normalizeRulePath(pathpart)
	if err != nil {
		return remoteRepoRule{}, fmt.Errorf("allowed_hosts %q: %w", s, err)
	}
	return remoteRepoRule{host: hostKey, path: p}, nil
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
			return "", fmt.Errorf("リポジトリのパスが不正: %q", raw)
		}
		if strings.ContainsAny(seg, "\\\x00 \t\r\n") {
			return "", fmt.Errorf("リポジトリのパスに使えない文字がある: %q", raw)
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

// remoteRepoAllowed は正規化した remote が許可リストのどれかに一致するかを返す。
func remoteRepoAllowed(ref remoteRepoRef, rules []remoteRepoRule) bool {
	for _, r := range rules {
		if r.file != "" {
			if ref.scheme == "file" && pathWithin(ref.filePath, r.file) {
				return true
			}
			continue
		}
		if ref.scheme == "file" {
			continue
		}
		if ref.hostKey != r.host {
			continue
		}
		if r.path == "" || ref.path == r.path || strings.HasPrefix(ref.path, r.path+"/") {
			return true
		}
	}
	return false
}

// resolveRemoteRepos は CLI / 設定の remote URL を検証し、許可リストと照合する。
// 許可リストが空ならリモートスポーン自体を拒否する。
func resolveRemoteRepos(rawURLs, allowedHosts []string, branch string) ([]remoteRepoSpec, error) {
	if branch != "" {
		if err := validateBranchName(branch); err != nil {
			return nil, err
		}
	}
	rules := make([]remoteRepoRule, 0, len(allowedHosts))
	for _, h := range allowedHosts {
		r, err := parseRemoteRepoRule(h)
		if err != nil {
			return nil, err
		}
		rules = append(rules, r)
	}
	if len(rules) == 0 {
		return nil, errors.New("remote_repos.allowed_hosts が空なのでリモートリポジトリからはスポーンできない (設定ファイルで許可するホストを指定する)")
	}
	if len(rawURLs) == 0 {
		return nil, errors.New("リモートリポジトリが指定されていない")
	}
	seen := map[string]bool{}
	specs := make([]remoteRepoSpec, 0, len(rawURLs))
	for _, raw := range rawURLs {
		ref, err := parseRemoteRepoURL(raw)
		if err != nil {
			return nil, fmt.Errorf("remote %s: %w", redactRemoteURL(raw), err)
		}
		if !remoteRepoAllowed(ref, rules) {
			return nil, fmt.Errorf("remote %s は remote_repos.allowed_hosts で許可されていない", redactRemoteURL(raw))
		}
		var name string
		if ref.scheme == "file" {
			name = filepath.Base(ref.filePath)
			name = strings.TrimSuffix(name, ".git")
		} else {
			name = path.Base(ref.path)
		}
		if err := validateRepoName(name); err != nil {
			return nil, fmt.Errorf("remote %s: %w", redactRemoteURL(raw), err)
		}
		if seen[name] {
			return nil, fmt.Errorf("リモートリポジトリ名が重複する: %q", name)
		}
		seen[name] = true
		specs = append(specs, remoteRepoSpec{
			RawURL: strings.TrimSpace(raw),
			URL:    redactRemoteURL(raw),
			Name:   name,
			Branch: branch,
		})
	}
	return specs, nil
}

// remoteRepoPrepared はホストで mirror clone し bundle を作ったリモートリポジトリ。
type remoteRepoPrepared struct {
	remoteRepoSpec
	Branch   string
	Mirror   string
	Bundle   string
	Src      string // bundle に含めた ref
	Dst      string // VM で作るブランチ
	Checkout string // git checkout に渡す引数 (shellQuote 済み)
}

// prepareRemoteRepos は各自の remote を一時領域へ mirror clone し、既定ブランチの
// bundle を作る。一時領域は work の下に置き、返す cleanup で片付ける。
func prepareRemoteRepos(specs []remoteRepoSpec, work string) ([]remoteRepoPrepared, func(), error) {
	base := filepath.Join(work, "remotes")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, nil, err
	}
	cleanup := func() {
		if err := os.RemoveAll(base); err != nil {
			logf("リモートの一時領域を片付けられなかった (%s): %v", base, err)
		}
	}
	prepared := make([]remoteRepoPrepared, 0, len(specs))
	for _, spec := range specs {
		p, err := prepareRemoteRepo(spec, base)
		if err != nil {
			cleanup()
			return nil, nil, err
		}
		prepared = append(prepared, p)
	}
	return prepared, cleanup, nil
}

func prepareRemoteRepo(spec remoteRepoSpec, base string) (remoteRepoPrepared, error) {
	dir := filepath.Join(base, spec.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return remoteRepoPrepared{}, err
	}
	mirror := filepath.Join(dir, "mirror.git")
	logf("remote を取得: %s", spec.URL)
	// リダイレクトは追わない (指定した remote だけを clone する)。資格情報は
	// ホストの git 設定 (credential helper など) のまま使い、VM へは渡さない。
	if _, err := runGitHost("", remoteCloneTimeout,
		"-c", "http.followRedirects=false", "clone", "--mirror", "--", spec.RawURL, mirror); err != nil {
		return remoteRepoPrepared{}, fmt.Errorf("%s の取得に失敗: %w", spec.URL, err)
	}
	branch := spec.Branch
	if branch == "" {
		var err error
		branch, err = mirrorDefaultBranch(mirror)
		if err != nil {
			return remoteRepoPrepared{}, fmt.Errorf("%s: %w", spec.URL, err)
		}
	} else if _, err := runGitHost("", time.Minute, "-C", mirror, "show-ref", "--verify", "--quiet", "refs/heads/"+branch); err != nil {
		return remoteRepoPrepared{}, fmt.Errorf("%s: ブランチ %q がない", spec.URL, branch)
	}
	src := "refs/remotes/origin/" + branch
	// bundle に載せる ref と、PR の既定 base を引くための origin/HEAD を用意する。
	if _, err := runGitHost("", remoteCloneTimeout, "-C", mirror, "update-ref", src, "refs/heads/"+branch); err != nil {
		return remoteRepoPrepared{}, fmt.Errorf("%s: bundle 用の ref を作れない: %w", spec.URL, err)
	}
	if _, err := runGitHost("", remoteCloneTimeout, "-C", mirror, "symbolic-ref", "refs/remotes/origin/HEAD", src); err != nil {
		return remoteRepoPrepared{}, fmt.Errorf("%s: origin/HEAD を作れない: %w", spec.URL, err)
	}
	bundle := filepath.Join(dir, "repo.bundle")
	if _, err := runGitHost("", remoteCloneTimeout, "-C", mirror, "bundle", "create", "-q", bundle, src); err != nil {
		return remoteRepoPrepared{}, fmt.Errorf("%s の bundle を作れない: %w", spec.URL, err)
	}
	return remoteRepoPrepared{
		remoteRepoSpec: spec,
		Branch:         branch,
		Mirror:         mirror,
		Bundle:         bundle,
		Src:            src,
		Dst:            "refs/heads/" + branch,
		Checkout:       shellQuote(branch),
	}, nil
}

// validateBranchName はブランチ名の形を確かめる。git の ref として通る形の
// うち、危険なもの (パス遡行や、ハイフン始まりで選択肢と見紛う形) を落とす。
func validateBranchName(name string) error {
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

// mirrorDefaultBranch は mirror clone の HEAD が指す既定ブランチを返す。
func mirrorDefaultBranch(mirror string) (string, error) {
	out, err := runGitHost("", time.Minute, "-C", mirror, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return "", fmt.Errorf("既定ブランチを調べられない: %w", err)
	}
	branch := strings.TrimSpace(out)
	if branch == "" || strings.HasPrefix(branch, "-") {
		return "", fmt.Errorf("既定ブランチが不正: %q", branch)
	}
	if _, err := runGitHost("", time.Minute, "-C", mirror, "check-ref-format", "--branch", branch); err != nil {
		return "", fmt.Errorf("既定ブランチが不正: %q", branch)
	}
	if _, err := runGitHost("", time.Minute, "-C", mirror, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err != nil {
		return "", fmt.Errorf("既定ブランチ %s が無い (空のリポジトリ？)", branch)
	}
	return branch, nil
}

// runGitHost は host 側の git を実行する (タイムアウト付き、対話入力なし)。
func runGitHost(dir string, timeout time.Duration, args ...string) (string, error) {
	ctx := context.Background()
	cancel := func() {}
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if timeout > 0 && ctx.Err() != nil {
		return "", fmt.Errorf("git が %s 以内に終わらなかった", timeout)
	}
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", gitSubcommand(args), err, strings.TrimSpace(out.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func gitSubcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-C", "-c":
			i++
		default:
			if !strings.HasPrefix(args[i], "-") {
				return args[i]
			}
		}
	}
	return "git"
}

// remoteRepoTargets は用意したリモートリポジトリを VM に置く対象へ変換する。
// 配置はローカルの複数リポジトリと同じ assignGuestPaths に合わせる
// (単一なら /work、複数なら /work/<Name>)。
func remoteRepoTargets(prepared []remoteRepoPrepared) ([]repoTarget, error) {
	targets := make([]repoTarget, len(prepared))
	for i := range prepared {
		targets[i] = repoTarget{
			Host:      prepared[i].Mirror,
			Name:      prepared[i].Name,
			RemoteURL: prepared[i].URL,
			Remote:    &prepared[i],
		}
	}
	if err := assignGuestPaths(targets); err != nil {
		return nil, err
	}
	return targets, nil
}

// copyRemoteRepoTo は host で作った bundle を VM の guestDir へ取り込み、既定
// ブランチを checkout する。ローカル repo の copyRepoTo と同じ経路を使う。
func copyRemoteRepoTo(g vmGuest, p remoteRepoPrepared, guestDir, markKey string) error {
	if p.Bundle == "" {
		return fmt.Errorf("remote %s の bundle が無い", p.URL)
	}
	name, email, err := gitIdentity(p.Mirror)
	if err != nil {
		return err
	}
	return copyBundleTo(g, p.Bundle, guestDir, p.Src, p.Dst, p.Checkout, nil, markKey, name, email)
}

// remoteRepoInputs は CLI の --remote-repo と設定 remote_repos.urls から
// 使うリモート一覧を決める。--remote-repo が優先で、--repo とは併用できない。
// 設定の urls はローカルの指定もローカル用のフラグ (--copy / --mount-tmp /
// --local-head) も無いときだけ既定として使う。
func remoteRepoInputs(o runOpts, cfg *config.Config) ([]string, error) {
	if len(o.RemoteRepos) > 0 {
		if len(o.Repos) > 0 || o.Repo != "" {
			return nil, errors.New("--repo と --remote-repo は同時に指定できない")
		}
		return o.RemoteRepos, nil
	}
	local := len(o.Repos) > 0 || o.Repo != "" || o.Copy || o.MountTmp || o.LocalHead
	if !local && cfg != nil && cfg.RemoteRepos != nil && len(cfg.RemoteRepos.URLs) > 0 {
		return cfg.RemoteRepos.URLs, nil
	}
	return nil, nil
}

// validateRemoteRepoUse はリモートスポーンで併用できないオプションを弾く。
func validateRemoteRepoUse(o runOpts) error {
	if o.Copy {
		return errors.New("--copy とリモートリポジトリは同時に使えない")
	}
	if o.MountTmp {
		return errors.New("--mount-tmp とリモートリポジトリは同時に使えない (.tmp の受け渡しは host の作業ディレクトリがあるローカル指定のときだけ)")
	}
	if o.LocalHead {
		return errors.New("--local-head とリモートリポジトリは同時に使えない (v1 ではリモートの既定ブランチを使う)")
	}
	return nil
}
