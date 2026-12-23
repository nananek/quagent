package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/remoterepo"
)

func TestParseRemoteRepoURL(t *testing.T) {
	cases := []struct {
		raw      string
		scheme   string
		hostKey  string
		path     string
		filePath string
	}{
		{"https://github.com/org/repo.git", "https", "github.com", "org/repo", ""},
		{"HTTPS://GitHub.COM:443/Org/Repo.git/", "https", "github.com", "Org/Repo", ""},
		{"https://gitea.example.com:8443/org/repo", "https", "gitea.example.com:8443", "org/repo", ""},
		{"https://github.com./org/repo", "https", "github.com", "org/repo", ""},
		{"ssh://git@github.com/org/repo.git", "ssh", "github.com", "org/repo", ""},
		{"ssh://git@github.com:22/org/repo.git", "ssh", "github.com", "org/repo", ""},
		{"ssh://git@gitea.example.com:2222/org/repo", "ssh", "gitea.example.com:2222", "org/repo", ""},
		{"git@github.com:org/repo.git", "ssh", "github.com", "org/repo", ""},
		{"git@GitHub.COM.:org/repo", "ssh", "github.com", "org/repo", ""},
	}
	for _, tc := range cases {
		ref, err := remoterepo.ParseURL(tc.raw)
		if err != nil {
			t.Errorf("%s: %v", tc.raw, err)
			continue
		}
		if ref.Scheme != tc.scheme || ref.HostKey != tc.hostKey || ref.Path != tc.path || ref.FilePath != tc.filePath {
			t.Errorf("%s = %+v, want scheme=%s host=%s path=%s file=%s",
				tc.raw, ref, tc.scheme, tc.hostKey, tc.path, tc.filePath)
		}
	}
}

func TestParseRemoteRepoURLFile(t *testing.T) {
	dir := t.TempDir()
	raw := "file://" + filepath.Join(dir, "repo.git")
	ref, err := remoterepo.ParseURL(raw)
	if err != nil {
		t.Fatal(err)
	}
	if ref.Scheme != "file" || ref.FilePath != filepath.Join(dir, "repo.git") {
		t.Fatalf("ref = %+v", ref)
	}
	if _, err := remoterepo.ParseURL("file://relative/repo.git"); err == nil {
		t.Fatal("file:// の相対パスが通った")
	}
	if _, err := remoterepo.ParseURL("file://user:secret@localhost/tmp/repo.git"); err == nil {
		t.Fatal("file:// の userinfo が通った")
	}
}

func TestParseRemoteRepoURLRejectsCredentialsAndBadForms(t *testing.T) {
	bad := []string{
		"https://user:secret@github.com/org/repo.git",
		"https://token@github.com/org/repo.git",
		"ssh://git:secret@github.com/org/repo.git",
		"git:secret@github.com:org/repo.git",
		"http://github.com/org/repo.git",
		"git://github.com/org/repo.git",
		"ext::sh -c id",
		"https://github.com/org/repo.git?token=secret",
		"https://github.com/org/repo.git#frag",
		"https://github.com/org/../other.git",
		"https://github.com/",
		"https:///org/repo.git",
		"-uhttps://github.com/org/repo.git",
		"",
	}
	for _, raw := range bad {
		_, err := remoterepo.ParseURL(raw)
		if err == nil {
			t.Errorf("%q が通った", raw)
			continue
		}
		if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "token") {
			t.Errorf("%q のエラーに資格情報が漏れた: %v", raw, err)
		}
	}
}

func TestResolveRemoteReposWhitelist(t *testing.T) {
	dir := t.TempDir()
	fileRepo := filepath.Join(dir, "allowed", "repo.git")
	allowed := []string{
		"GitHub.COM/",            // 大文字・末尾スラッシュ
		"gitea.example.com:8443", // 非既定ポート
		"git.example.com/org/prefix",
		"file://" + filepath.Join(dir, "allowed"),
	}
	ok := []string{
		"https://github.com/org/repo.git",
		"https://GitHub.COM:443/org/repo.git/",
		"https://github.com./org/repo",
		"ssh://git@github.com/org/repo.git",
		"ssh://git@github.com:22/org/repo.git",
		"git@github.com:org/repo.git",
		"git@GitHub.COM.:org/repo.git",
		"https://gitea.example.com:8443/org/repo.git",
		"ssh://git@gitea.example.com:8443/org/repo.git",
		"https://git.example.com/org/prefix/repo.git",
		"git@git.example.com:org/prefix/sub/repo.git",
		"file://" + fileRepo,
	}
	for _, raw := range ok {
		if _, err := resolveRemoteRepos([]string{raw}, allowed, ""); err != nil {
			t.Errorf("許可されるはずの %s が拒否された: %v", raw, err)
		}
	}
	ng := []string{
		"https://github.com:8443/org/repo.git",
		"https://github.com.evil/org/repo.git",
		"https://notgithub.com/org/repo.git",
		"https://git.example.com/org/prefixx/repo.git",
		"https://git.example.com/org/other/repo.git",
		"https://gitea.example.com/org/repo.git",
		"file://" + filepath.Join(dir, "allowed2", "repo.git"),
		"file://" + filepath.Join(dir, "other", "repo.git"),
	}
	for _, raw := range ng {
		if _, err := resolveRemoteRepos([]string{raw}, allowed, ""); err == nil {
			t.Errorf("許可されないはずの %s が通った", raw)
		}
	}
}

func TestResolveRemoteReposEmptyAllowListDeniesAll(t *testing.T) {
	for _, allowed := range [][]string{nil, {}} {
		if _, err := resolveRemoteRepos([]string{"https://github.com/org/repo.git"}, allowed, ""); err == nil {
			t.Fatal("allowed_hosts が空なのにリモートスポーンが通った")
		} else if !strings.Contains(err.Error(), "allowed_hosts") {
			t.Errorf("エラーに allowed_hosts が無い: %v", err)
		}
	}
}

func TestResolveRemoteReposFileNeedsExplicitRule(t *testing.T) {
	dir := t.TempDir()
	url := "file://" + filepath.Join(dir, "repo.git")
	if _, err := resolveRemoteRepos([]string{url}, []string{"github.com"}, ""); err == nil {
		t.Fatal("file:// が明示の許可なしで通った")
	}
	if _, err := resolveRemoteRepos([]string{url}, []string{"file://" + dir}, ""); err != nil {
		t.Fatalf("file:// が明示の許可で通らない: %v", err)
	}
}

// TestResolveRemoteReposRuleVariants は allowed_hosts 側の表記ゆれ (末尾の
// スラッシュや .git、既定ポート) を同じものとして照合することを確かめる。
func TestResolveRemoteReposRuleVariants(t *testing.T) {
	allowed := []string{"example.com/Org/Repo.git/", "github.com:443", "gitea.example.com:22"}
	ok := []string{
		"https://example.com/Org/Repo",
		"ssh://git@example.com/Org/Repo.git",
		"git@example.com:Org/Repo.git",
		"https://github.com/org/other.git",
		"git@github.com:org/other.git",
		"ssh://git@gitea.example.com/org/other.git",
	}
	for _, raw := range ok {
		if _, err := resolveRemoteRepos([]string{raw}, allowed, ""); err != nil {
			t.Errorf("許可されるはずの %s が拒否された: %v", raw, err)
		}
	}
	ng := []string{
		"https://example.com/org/repo", // パスの大文字小文字は区別する
		"https://example.com/Org/Repo2",
	}
	for _, raw := range ng {
		if _, err := resolveRemoteRepos([]string{raw}, allowed, ""); err == nil {
			t.Errorf("許可されないはずの %s が通った", raw)
		}
	}
}

func TestResolveRemoteReposNoCredentialLeak(t *testing.T) {
	bad := []string{
		"https://user:secret@github.com/org/repo.git",
		"https://github.com/org/repo.git?token=secret",
		"https://github.com/org/repo.git#secret",
		"ssh://git:secret@github.com/org/repo.git",
		"git:secret@github.com:org/repo.git",
	}
	for _, raw := range bad {
		_, err := resolveRemoteRepos([]string{raw}, []string{"github.com"}, "")
		if err == nil {
			t.Errorf("資格情報入り URL が通った: %s", raw)
			continue
		}
		if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "token") {
			t.Errorf("%s のエラーに資格情報が漏れた: %v", raw, err)
		}
	}
	// allowed_hosts に資格情報を書いた場合もエラーに漏らさない。
	_, err := resolveRemoteRepos([]string{"https://github.com/org/repo.git"}, []string{"https://user:secret@github.com"}, "")
	if err == nil {
		t.Fatal("allowed_hosts の資格情報が通った")
	}
	if strings.Contains(err.Error(), "secret") {
		t.Errorf("allowed_hosts のエラーに資格情報が漏れた: %v", err)
	}
	// 許可外のホストのエラーにも query のトークンを出さない。
	_, err = resolveRemoteRepos([]string{"https://evil.example/org/repo.git?token=secret"}, []string{"github.com"}, "")
	if err == nil {
		t.Fatal("許可外のホストが通った")
	}
	if strings.Contains(err.Error(), "secret") {
		t.Errorf("許可外ホストのエラーがトークンを漏らした: %v", err)
	}
}

func TestResolveRemoteReposNames(t *testing.T) {
	specs, err := resolveRemoteRepos(
		[]string{"https://github.com/org/main-repo.git", "git@github.com:org/lib.git"},
		[]string{"github.com"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != 2 || specs[0].Name != "main-repo" || specs[1].Name != "lib" {
		t.Fatalf("specs = %+v", specs)
	}
	if specs[1].URL != "git@github.com:org/lib.git" {
		t.Errorf("ssh の表示 URL = %q", specs[1].URL)
	}
	if _, err := resolveRemoteRepos([]string{"https://github.com/a/repo", "https://github.com/b/repo"}, []string{"github.com"}, ""); err == nil {
		t.Fatal("同名のリモートリポジトリが通った")
	}
	// 名前の検証は既存の validateRepoName と同じ (.tmp は /work/.tmp と重なる)。
	if _, err := resolveRemoteRepos([]string{"https://github.com/org/.tmp"}, []string{"github.com"}, ""); err == nil {
		t.Fatal(".tmp という名前のリモートリポジトリが通った")
	}
}

func TestRemoteRepoInputsAndOptions(t *testing.T) {
	cfg := &config.Config{RemoteRepos: &config.RemoteReposPolicy{
		AllowedHosts: []string{"github.com"},
		URLs:         []string{"https://github.com/org/from-config.git"},
	}}
	// CLI の --remote-repo が設定より優先。
	got, err := remoteRepoInputs(runOpts{RemoteRepos: []string{"https://github.com/org/cli.git"}}, cfg)
	if err != nil || len(got) != 1 || got[0] != "https://github.com/org/cli.git" {
		t.Fatalf("CLI: %v, %v", got, err)
	}
	// ローカル指定が無ければ設定の urls を使う。
	got, err = remoteRepoInputs(runOpts{}, cfg)
	if err != nil || len(got) != 1 || got[0] != "https://github.com/org/from-config.git" {
		t.Fatalf("config: %v, %v", got, err)
	}
	// --repo があれば設定の urls は使わない (ローカルが優先)。
	if got, err := remoteRepoInputs(runOpts{Repos: []string{"."}}, cfg); err != nil || got != nil {
		t.Fatalf("local: %v, %v", got, err)
	}
	// --copy / --mount-tmp / --local-head もローカル扱いなので、設定の urls で
	// 上書きせず併用エラーにもしない。
	for name, o := range map[string]runOpts{
		"copy":      {Copy: true},
		"mount-tmp": {MountTmp: true},
		"local":     {LocalHead: true},
	} {
		if got, err := remoteRepoInputs(o, cfg); err != nil || got != nil {
			t.Fatalf("ローカルフラグ %s: %v, %v", name, got, err)
		}
	}
	if _, err := remoteRepoInputs(runOpts{RemoteRepos: []string{"https://github.com/org/x"}, Repo: "."}, cfg); err == nil {
		t.Fatal("--repo と --remote-repo の併用が通った")
	}
	for name, o := range map[string]runOpts{
		"copy":      {Copy: true},
		"mount-tmp": {MountTmp: true},
		"local":     {LocalHead: true},
	} {
		if err := validateRemoteRepoUse(o); err == nil {
			t.Errorf("%s: リモートスポーンとの併用が通った", name)
		}
	}
	if err := validateRemoteRepoUse(runOpts{}); err != nil {
		t.Errorf("既定のオプションが拒否された: %v", err)
	}
}

func TestRemoteRepoTargetsPlacement(t *testing.T) {
	prepared := []remoteRepoPrepared{
		{remoteRepoSpec: remoteRepoSpec{URL: "https://github.com/org/main.git", Name: "main"}, Mirror: "/tmp/m/mirror.git"},
		{remoteRepoSpec: remoteRepoSpec{URL: "git@github.com:org/lib.git", Name: "lib"}, Mirror: "/tmp/l/mirror.git"},
	}
	targets, err := remoteRepoTargets(prepared)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 2 {
		t.Fatalf("targets = %+v", targets)
	}
	if targets[0].GuestPath != "/work/main" || targets[1].GuestPath != "/work/lib" {
		t.Errorf("複数の配置 = %q, %q (want /work/main, /work/lib)", targets[0].GuestPath, targets[1].GuestPath)
	}
	if targets[0].Name != "main" || targets[1].Name != "lib" {
		t.Errorf("targets = %+v", targets)
	}
	if targets[0].RemoteURL != prepared[0].URL || targets[1].RemoteURL != prepared[1].URL {
		t.Errorf("RemoteURL が入っていない: %+v", targets)
	}
	if targets[0].Display() != prepared[0].URL || targets[1].Display() != prepared[1].URL {
		t.Errorf("Display が URL になっていない: %q %q", targets[0].Display(), targets[1].Display())
	}
	if targets[0].DisplayName() != prepared[0].URL || targets[1].DisplayName() != prepared[1].URL {
		t.Errorf("DisplayName が URL になっていない: %q %q", targets[0].DisplayName(), targets[1].DisplayName())
	}
	// 1 件だけならローカルと同じく /work 直下に置く。
	single, err := remoteRepoTargets(prepared[:1])
	if err != nil {
		t.Fatal(err)
	}
	if len(single) != 1 || single[0].GuestPath != "/work" {
		t.Errorf("単一の配置 = %+v", single)
	}
}

// TestRemoteCloneBundleImport はローカルの git リポジトリを file:// の remote に
// 見立てて、mirror clone → bundle → VM 側の取り込み (同じスクリプト) までを結合で確かめる。
func TestRemoteCloneBundleImport(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git が無い")
	}
	base := t.TempDir()
	makeOrigin := func(name, branch, file, content string) string {
		t.Helper()
		bare := filepath.Join(base, name+".git")
		gitT(t, base, "init", "-q", "--bare", "-b", branch, bare)
		src := filepath.Join(base, name+"-src")
		gitT(t, base, "init", "-q", "-b", branch, src)
		if err := os.WriteFile(filepath.Join(src, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		gitT(t, src, "add", file)
		gitT(t, src, "commit", "-q", "-m", "first "+name)
		gitT(t, src, "remote", "add", "origin", bare)
		gitT(t, src, "push", "-q", "origin", branch)
		return bare
	}
	mainOrigin := makeOrigin("alpha", "main", "a.txt", "alpha\n")
	// 既定ブランチが main 以外のリポジトリも扱えること。
	otherOrigin := makeOrigin("beta", "trunk", "b.txt", "beta\n")
	// 既定ブランチ以外は bundle に載せない (v1 は既定ブランチだけ)。
	src := filepath.Join(base, "alpha-src")
	gitT(t, src, "switch", "-q", "-c", "other")
	gitT(t, src, "commit", "-q", "--allow-empty", "-m", "other")
	gitT(t, src, "push", "-q", "origin", "other")

	urls := []string{"file://" + mainOrigin, "file://" + otherOrigin}
	specs, err := resolveRemoteRepos(urls, []string{"file://" + base}, "")
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	prepared, cleanup, err := prepareRemoteRepos(specs, work)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if len(prepared) != 2 || prepared[0].Branch != "main" || prepared[1].Branch != "trunk" {
		t.Fatalf("prepared = %+v", prepared)
	}
	// bundle には既定ブランチの ref だけが載る。
	heads, err := runGitHost("", 0, "bundle", "list-heads", prepared[0].Bundle)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(heads, "refs/remotes/origin/main") || strings.Contains(heads, "other") {
		t.Errorf("bundle の中身 = %q", heads)
	}
	// VM 側の取り込みと同じスクリプトをローカルの一時ディレクトリで実行する。
	importGuest := func(p remoteRepoPrepared) string {
		t.Helper()
		guest := filepath.Join(t.TempDir(), p.Name)
		if err := os.MkdirAll(guest, 0o755); err != nil {
			t.Fatal(err)
		}
		// 転送で /tmp/repo.bundle に置かれるのと同じく、bundle を別の場所へ写してから使う。
		copied := filepath.Join(t.TempDir(), "repo.bundle")
		b, err := os.ReadFile(p.Bundle)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(copied, b, 0o600); err != nil {
			t.Fatal(err)
		}
		script := "set -e\n" + repoImportScript(copied, guest, "t", "t@example", nil, p.Src, p.Dst, p.Checkout)
		cmd := exec.Command("bash", "-lc", script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("取り込みスクリプト: %v: %s", err, out)
		}
		if _, err := os.Stat(copied); !os.IsNotExist(err) {
			t.Errorf("取り込み後に bundle が残っている: %v", err)
		}
		return guest
	}
	alphaGuest := importGuest(prepared[0])
	if got := gitT(t, alphaGuest, "rev-parse", "--abbrev-ref", "HEAD"); got != "main" {
		t.Errorf("alpha のブランチ = %q", got)
	}
	if b, err := os.ReadFile(filepath.Join(alphaGuest, "a.txt")); err != nil || string(b) != "alpha\n" {
		t.Errorf("alpha の a.txt = %q (%v)", b, err)
	}
	if _, err := os.Stat(filepath.Join(alphaGuest, ".git", "refs", "remotes", "origin", "main")); err != nil {
		t.Errorf("origin/main が無い: %v", err)
	}
	betaGuest := importGuest(prepared[1])
	if got := gitT(t, betaGuest, "rev-parse", "--abbrev-ref", "HEAD"); got != "trunk" {
		t.Errorf("beta のブランチ = %q", got)
	}
	if b, err := os.ReadFile(filepath.Join(betaGuest, "b.txt")); err != nil || string(b) != "beta\n" {
		t.Errorf("beta の b.txt = %q (%v)", b, err)
	}
	// PR の既定 base を引くための origin/HEAD が mirror にある。
	if out, err := runGitHost("", 0, "-C", prepared[0].Mirror, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err != nil || out != "origin/main" {
		t.Errorf("origin/HEAD = %q (%v)", out, err)
	}
	cleanup()
	if _, err := os.Stat(filepath.Join(work, "remotes")); !os.IsNotExist(err) {
		t.Errorf("一時領域が片付いていない: %v", err)
	}
}

// TestPrepareRemoteReposCleanupOnError は 2 件目以降の取得に失敗したときも、
// 途中まで作った host 側の一時領域が残らないことを確かめる。
func TestPrepareRemoteReposCleanupOnError(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git が無い")
	}
	base := t.TempDir()
	origin := filepath.Join(base, "good.git")
	gitT(t, base, "init", "-q", "--bare", "-b", "main", origin)
	src := filepath.Join(base, "good-src")
	gitT(t, base, "init", "-q", "-b", "main", src)
	gitT(t, src, "commit", "-q", "--allow-empty", "-m", "first")
	gitT(t, src, "remote", "add", "origin", origin)
	gitT(t, src, "push", "-q", "origin", "main")

	missing := filepath.Join(base, "missing.git")
	specs, err := resolveRemoteRepos(
		[]string{"file://" + origin, "file://" + missing}, []string{"file://" + base}, "")
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	if _, _, err := prepareRemoteRepos(specs, work); err == nil {
		t.Fatal("存在しない remote の取得が通った")
	}
	if _, err := os.Stat(filepath.Join(work, "remotes")); !os.IsNotExist(err) {
		t.Errorf("失敗後に一時領域が残っている: %v", err)
	}
}

func TestLooksLikeRemoteURL(t *testing.T) {
	yes := []string{
		"https://github.com/org/repo.git",
		"file:///tmp/repo.git",
		"git@github.com:org/repo.git",
	}
	for _, s := range yes {
		if !looksLikeRemoteURL(s) {
			t.Errorf("%q が URL と判定されない", s)
		}
	}
	no := []string{"/srv/repos/foo", "./repo", "../repo", "/home/someone/repos/lib"}
	for _, s := range no {
		if looksLikeRemoteURL(s) {
			t.Errorf("%q が URL と判定された", s)
		}
	}
	// 資格情報は表示に混ぜない。
	if got := repoDisplayName("https://user:secret@example.com/org/repo.git"); strings.Contains(got, "secret") || got != "https://example.com/org/repo.git" {
		t.Errorf("repoDisplayName に資格情報が漏れた: %q", got)
	}
}

// TestRemoteCloneBundleImportBranch はブランチを指定したとき、そのブランチが
// bundle に載って VM 側で checkout されることを確かめる。
func TestRemoteCloneBundleImportBranch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git が無い")
	}
	base := t.TempDir()
	bare := filepath.Join(base, "gamma.git")
	gitT(t, base, "init", "-q", "--bare", "-b", "main", bare)
	src := filepath.Join(base, "gamma-src")
	gitT(t, base, "init", "-q", "-b", "main", src)
	if err := os.WriteFile(filepath.Join(src, "g.txt"), []byte("gamma\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, src, "add", "g.txt")
	gitT(t, src, "commit", "-q", "-m", "first")
	gitT(t, src, "remote", "add", "origin", bare)
	gitT(t, src, "push", "-q", "origin", "main")
	gitT(t, src, "switch", "-q", "-c", "feat/work")
	if err := os.WriteFile(filepath.Join(src, "feat.txt"), []byte("feat\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, src, "add", "feat.txt")
	gitT(t, src, "commit", "-q", "-m", "feat")
	gitT(t, src, "push", "-q", "origin", "feat/work")

	url := "file://" + bare
	allowed := []string{"file://" + base}

	// 壊れたブランチ名は解決の段階で落ちる。
	for _, bad := range []string{"-x", "a..b", "a//b", "a.lock/", "a b"} {
		if _, err := resolveRemoteRepos([]string{url}, allowed, bad); err == nil {
			t.Errorf("ブランチ %q が通った", bad)
		}
	}

	specs, err := resolveRemoteRepos([]string{url}, allowed, "feat/work")
	if err != nil {
		t.Fatal(err)
	}
	if specs[0].Branch != "feat/work" {
		t.Fatalf("spec.Branch = %q", specs[0].Branch)
	}
	work := t.TempDir()
	prepared, cleanup, err := prepareRemoteRepos(specs, work)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if prepared[0].Branch != "feat/work" || prepared[0].Checkout != "'feat/work'" {
		t.Fatalf("prepared = %+v", prepared[0])
	}
	heads, err := runGitHost("", 0, "bundle", "list-heads", prepared[0].Bundle)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(heads, "refs/remotes/origin/feat/work") || strings.Contains(heads, "origin/main") {
		t.Errorf("bundle の中身 = %q", heads)
	}

	// 無いブランチは prepare で落ちる。
	missing, err := resolveRemoteRepos([]string{url}, allowed, "nope")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := prepareRemoteRepos(missing, t.TempDir()); err == nil {
		t.Error("無いブランチの prepare が通った")
	}
}
