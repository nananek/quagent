package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/remoterepo"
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

// resolveRemoteRepos は CLI / 設定の remote URL を検証し、許可リストと照合する。
// 許可リストが空ならリモートスポーン自体を拒否する。
func resolveRemoteRepos(rawURLs, allowedHosts []string, branch string) ([]remoteRepoSpec, error) {
	if branch != "" {
		if err := remoterepo.ValidateBranch(branch); err != nil {
			return nil, err
		}
	}
	rules := make([]remoterepo.Rule, 0, len(allowedHosts))
	for _, h := range allowedHosts {
		r, err := remoterepo.ParseRule(h)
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
		ref, err := remoterepo.ParseURL(raw)
		if err != nil {
			return nil, fmt.Errorf("remote %s: %w", remoterepo.RedactURL(raw), err)
		}
		if !remoterepo.Allowed(ref, rules) {
			return nil, fmt.Errorf("remote %s は remote_repos.allowed_hosts で許可されていない", remoterepo.RedactURL(raw))
		}
		var name string
		if ref.Scheme == "file" {
			name = filepath.Base(ref.FilePath)
			name = strings.TrimSuffix(name, ".git")
		} else {
			name = path.Base(ref.Path)
		}
		if err := validateRepoName(name); err != nil {
			return nil, fmt.Errorf("remote %s: %w", remoterepo.RedactURL(raw), err)
		}
		if seen[name] {
			return nil, fmt.Errorf("リモートリポジトリ名が重複する: %q", name)
		}
		seen[name] = true
		specs = append(specs, remoteRepoSpec{
			RawURL: strings.TrimSpace(raw),
			URL:    remoterepo.RedactURL(raw),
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
