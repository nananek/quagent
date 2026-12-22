package main

import (
	"os"
	"path/filepath"
	"testing"
)

func initRepoAt(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "init", "-q", "-b", "main")
}

func TestResolveRepoTargetsSingle(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "backend")
	initRepoAt(t, repo)
	targets, err := resolveRepoTargets([]string{repo}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].Host != repo || targets[0].Name != "backend" || targets[0].GuestPath != "/work" {
		t.Fatalf("targets = %+v", targets)
	}
}

func TestResolveRepoTargetsMultipleSideBySide(t *testing.T) {
	base := t.TempDir()
	a := filepath.Join(base, "alpha")
	b := filepath.Join(base, "beta")
	initRepoAt(t, a)
	initRepoAt(t, b)

	targets, err := resolveRepoTargets([]string{a, b}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 2 {
		t.Fatalf("targets = %+v", targets)
	}
	if targets[0].Name != "alpha" || targets[0].GuestPath != "/work/alpha" ||
		targets[1].Name != "beta" || targets[1].GuestPath != "/work/beta" {
		t.Fatalf("targets = %+v", targets)
	}
}

func TestResolveRepoTargetsWorkspaceDir(t *testing.T) {
	base := t.TempDir()
	initRepoAt(t, filepath.Join(base, "one"))
	initRepoAt(t, filepath.Join(base, "two"))
	if err := os.MkdirAll(filepath.Join(base, "not-a-repo"), 0o755); err != nil {
		t.Fatal(err)
	}

	targets, err := resolveRepoTargets([]string{base}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 2 || targets[0].Name != "one" || targets[0].GuestPath != "/work/one" ||
		targets[1].Name != "two" || targets[1].GuestPath != "/work/two" {
		t.Fatalf("targets = %+v", targets)
	}
}

func TestResolveRepoTargetsWorkspaceSkipsSymlink(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	initRepoAt(t, real)
	outside := t.TempDir()
	outsideRepo := filepath.Join(outside, "secret")
	initRepoAt(t, outsideRepo)
	if err := os.Symlink(outsideRepo, filepath.Join(base, "linked")); err != nil {
		t.Fatal(err)
	}
	targets, err := resolveRepoTargets([]string{base}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].Host != real {
		t.Fatalf("シンボリックリンク先が混入した: %+v", targets)
	}
}

func TestResolveRepoTargetsRejectsDuplicateName(t *testing.T) {
	a := filepath.Join(t.TempDir(), "a", "repo")
	b := filepath.Join(t.TempDir(), "b", "repo")
	initRepoAt(t, a)
	initRepoAt(t, b)
	if _, err := resolveRepoTargets([]string{a, b}, false); err == nil {
		t.Fatal("同名のリポジトリが通った")
	}
}

func TestResolveRepoTargetsCopyMultiple(t *testing.T) {
	base := t.TempDir()
	a := filepath.Join(base, "data")
	b := filepath.Join(base, "assets")
	for _, d := range []string{a, b} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	targets, err := resolveRepoTargets([]string{a, b}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 2 || targets[0].GuestPath != "/work/data" || targets[1].GuestPath != "/work/assets" {
		t.Fatalf("targets = %+v", targets)
	}
}

func TestTmpSourceDir(t *testing.T) {
	base := t.TempDir()
	same := []repoTarget{
		{Host: filepath.Join(base, "a")},
		{Host: filepath.Join(base, "b")},
	}
	if got, err := tmpSourceDir(same); err != nil || got != base {
		t.Fatalf("tmpSourceDir = %q, %v; want %q", got, err, base)
	}
	diff := []repoTarget{
		{Host: filepath.Join(t.TempDir(), "a")},
		{Host: filepath.Join(t.TempDir(), "b")},
	}
	if _, err := tmpSourceDir(diff); err == nil {
		t.Fatal("親が違う複数リポジトリで --mount-tmp が通った")
	}
}

func TestNormalizeRepoRef(t *testing.T) {
	for _, in := range []string{"api", "/work/api", "./api/", " api "} {
		if got := normalizeRepoRef(in); got != "api" {
			t.Errorf("normalizeRepoRef(%q) = %q, want api", in, got)
		}
	}
}

func TestHubRepoDisplay(t *testing.T) {
	base := t.TempDir()

	// origin がある場合は、資格情報を除いた origin の URL を表示する。
	repo := filepath.Join(base, "myrepo")
	initRepoAt(t, repo)
	gitT(t, repo, "remote", "add", "origin", "https://user:secret@example.com/org/myrepo.git")
	if got := hubRepoDisplay([]repoTarget{{Host: repo, Name: "myrepo"}}); got != "https://example.com/org/myrepo.git" {
		t.Errorf("origin あり: got %q", got)
	}

	// origin が無い場合はディレクトリ名へ落とす (ホスト側パスは出さない)。
	plain := filepath.Join(base, "plainrepo")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := hubRepoDisplay([]repoTarget{{Host: plain, Name: "plainrepo"}}); got != "plainrepo" {
		t.Errorf("origin なし: got %q", got)
	}

	// リモートスポーンは RemoteURL をそのまま使う。
	remote := repoTarget{Host: filepath.Join(base, "tmp"), Name: "r", RemoteURL: "https://example.com/org/r.git"}
	if got := hubRepoDisplay([]repoTarget{remote}); got != "https://example.com/org/r.git" {
		t.Errorf("remote: got %q", got)
	}
}
