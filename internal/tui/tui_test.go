package tui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/paths"
)

// 起動画面のベースイメージは Arch を先頭に並べ、焼いてあるものは目立たせ、
// 未ビルドのものはグレー (dim) にする。
func TestRecipeOptions(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	// arch だけ焼いてあることにする。
	dir := paths.ImagesDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "base-arch-20261007-010203.qcow2"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 未ビルドの利用者レシピを 1 つ置き、グレー表示を確かめられるようにする。
	userRecipe := filepath.Join(filepath.Dir(paths.ConfigFile()), "images", "custom")
	if err := os.MkdirAll(userRecipe, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userRecipe, "recipe.json"), []byte(
		`{"description":"custom","cloud_image_url":"https://example.invalid/x.qcow2","checksum_url":"https://example.invalid/x.qcow2.sha256"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userRecipe, "user-data.yaml"), []byte("#cloud-config\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	opts, err := recipeOptions()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, o := range opts {
		names = append(names, o.value)
	}
	if got := strings.Join(names, ","); got != "arch,custom" {
		t.Fatalf("並び: got %q", got)
	}
	if opts[0].dim {
		t.Fatalf("作成済みがグレーになっている: %q", opts[0].label)
	}
	for _, o := range opts[1:] {
		if !o.dim || !strings.Contains(o.label, "未作成") {
			t.Fatalf("未作成がグレーでない: %q", o.label)
		}
	}
}

func TestPositiveInt(t *testing.T) {
	if err := positiveInt("1"); err != nil {
		t.Errorf("positiveInt(1) error: %v", err)
	}
	if err := positiveInt("4096"); err != nil {
		t.Errorf("positiveInt(4096) error: %v", err)
	}

	for _, bad := range []string{"0", "-1", "abc", "", "1.5"} {
		if err := positiveInt(bad); err == nil {
			t.Errorf("positiveInt(%q) accepted, want error", bad)
		}
	}
}

func TestBuildSettingsPersistence(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	// デフォルト値
	sDefault := loadBuildSettings()
	if sDefault.CPUs != 4 || sDefault.MemMiB != 4096 {
		t.Errorf("default build settings: %+v", sDefault)
	}

	// 保存して再読み込み
	saved := BuildSettings{CPUs: 8, MemMiB: 16384}
	saveBuildSettings(saved)

	loaded := loadBuildSettings()
	if loaded != saved {
		t.Errorf("loaded build settings: %+v, want %+v", loaded, saved)
	}
}

func TestLastLaunchPersistence(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	// デフォルト値
	lDefault := loadLast()
	if lDefault.CPUs != 4 || lDefault.MemMiB != 8192 || !lDefault.PRApproval {
		t.Errorf("default launch: %+v", lDefault)
	}

	// 保存して再読み込み
	saved := Launch{
		Recipe:     "arch",
		CPUs:       12,
		MemMiB:     32768,
		Agent:      "claude",
		PRApproval: false,
	}
	saveLast(saved)

	loaded := loadLast()
	if loaded.Recipe != saved.Recipe || loaded.CPUs != saved.CPUs || loaded.MemMiB != saved.MemMiB || loaded.Agent != saved.Agent || loaded.PRApproval != saved.PRApproval {
		t.Errorf("loaded launch: %+v, want %+v", loaded, saved)
	}
}

func TestGitTop(t *testing.T) {
	// git リポジトリ内: 一時ディレクトリを git init して確認する。
	// 以前は "/work" 決め打ちだったため、CI の作業ディレクトリで失敗した。
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init %s: %v: %s", repo, err, out)
	}
	top := gitTop(repo)
	if top == "" {
		t.Fatal("expected gitTop to return non-empty repository root for git repo")
	}
	// サブディレクトリからもトップレベルに解決される。
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := gitTop(sub); got != top {
		t.Errorf("gitTop(sub) = %q, want %q", got, top)
	}

	// git 管理外のディレクトリ
	plain := t.TempDir()
	if got := gitTop(plain); got != "" {
		t.Errorf("expected empty string for non-git dir, got %q", got)
	}

	// 存在しないディレクトリ
	nonExistent := filepath.Join(t.TempDir(), "nonexistent")
	if got := gitTop(nonExistent); got != "" {
		t.Errorf("expected empty string for nonexistent dir, got %q", got)
	}
}

// defaultTarget は前回の設定を引きずらず、実行したカレントディレクトリから
// 「渡し方」と「対象ディレクトリ」を決める。
func TestDefaultTarget(t *testing.T) {
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init %s: %v: %s", repo, err, out)
	}
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	top := gitTop(sub)
	plain := t.TempDir()

	// git 管理下のカレントなら、前回がコピーモードでも toplevel を git の履歴ごと渡す。
	if got, copyMode := defaultTarget(sub, Launch{Repo: plain, Copy: true}); got != top || copyMode {
		t.Errorf("git 管理下: got (%q, %v), want (%q, false)", got, copyMode, top)
	}

	// git 管理外のカレントなら、前回が git モードでもそのディレクトリをそのまま渡す。
	if got, copyMode := defaultTarget(plain, Launch{Repo: repo, Copy: false}); got != plain || !copyMode {
		t.Errorf("git 管理外: got (%q, %v), want (%q, true)", got, copyMode, plain)
	}

	// カレントを取れないときだけ前回の値を使う。
	if got, copyMode := defaultTarget("", Launch{Repo: repo, Copy: true}); got != repo || !copyMode {
		t.Errorf("カレントなし: got (%q, %v), want (%q, true)", got, copyMode, repo)
	}
}

func TestTargetOptions(t *testing.T) {
	// カレントが git リポジトリなら、カレント自身を初期選択する。
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	opts, defaults := targetOptions(repo)
	if len(opts) != 2 || opts[0].value != repo || opts[1].value != filepath.Join(repo, "src") {
		t.Fatalf("opts = %+v", opts)
	}
	if len(defaults) != 1 || defaults[0] != repo {
		t.Fatalf("defaults = %v", defaults)
	}

	// 親ディレクトリでは、直下の git リポジトリをすべて初期選択する。
	base := t.TempDir()
	var children []string
	for _, name := range []string{"one", "two"} {
		dir := filepath.Join(base, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "init", dir).CombinedOutput(); err != nil {
			t.Fatalf("git init %s: %v: %s", dir, err, out)
		}
		children = append(children, dir)
	}
	if err := os.MkdirAll(filepath.Join(base, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	opts, defaults = targetOptions(base)
	if len(opts) != 4 {
		t.Fatalf("親の選択肢 = %+v", opts)
	}
	if len(defaults) != 2 || defaults[0] != children[0] || defaults[1] != children[1] {
		t.Fatalf("親の初期選択 = %v", defaults)
	}
}

func TestTargetOptionsSanitizesNamesAndSkipsSymlinks(t *testing.T) {
	base := t.TempDir()
	evil := "evil\x1b[2J\u202e\nnext"
	if err := os.Mkdir(filepath.Join(base, evil), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if out, err := exec.Command("git", "init", outside).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	if err := os.Symlink(outside, filepath.Join(base, "linked")); err != nil {
		t.Fatal(err)
	}
	opts, defaults := targetOptions(base)
	for _, o := range opts {
		for _, bad := range []string{"\x1b", "\u202e", "\n"} {
			if strings.Contains(o.label, bad) {
				t.Errorf("ラベルに生の制御文字 %q が残る: %q", bad, o.label)
			}
		}
		if o.value == filepath.Join(base, "linked") || o.value == outside {
			t.Errorf("シンボリックリンク先が選択肢に出た: %+v", o)
		}
	}
	for _, d := range defaults {
		if d == outside || d == filepath.Join(base, "linked") {
			t.Errorf("シンボリックリンク先が初期選択された: %v", defaults)
		}
	}
}

func TestDefaultTargetWorkspaceDir(t *testing.T) {
	base := t.TempDir()
	for _, name := range []string{"one", "two"} {
		dir := filepath.Join(base, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "init", dir).CombinedOutput(); err != nil {
			t.Fatalf("git init %s: %v: %s", dir, err, out)
		}
	}
	if got, copyMode := defaultTarget(base, Launch{}); got != base || copyMode {
		t.Errorf("親ディレクトリ: got (%q, %v), want (%q, false)", got, copyMode, base)
	}
}

func TestHasAnyImage(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	// 初期状態: イメージなし
	if hasAnyImage() {
		t.Error("expected hasAnyImage = false when no images exist")
	}

	// 1つ作成
	dir := paths.ImagesDir()
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, "base-arch-20261008-120000.qcow2"), []byte("data"), 0o644)
	if !hasAnyImage() {
		t.Error("expected hasAnyImage = true when an image exists")
	}
}

func TestAgentRestartOptions(t *testing.T) {
	agents := []string{"opencode", "claude", "agy", "codex"}
	opts := agentRestartOptions(agents)

	if len(opts) != len(agents)+1 {
		t.Fatalf("len(opts) = %d, want %d", len(opts), len(agents)+1)
	}

	for i, a := range agents {
		if opts[i].value != a || opts[i].label != a {
			t.Errorf("opts[%d] = label:%q value:%q, want %q", i, opts[i].label, opts[i].value, a)
		}
	}

	last := opts[len(opts)-1]
	if last.value != "back" {
		t.Errorf("last option value = %q, want %q", last.value, "back")
	}
	if last.label != "(再起動をやめて) 戻る" {
		t.Errorf("last option label = %q, want %q", last.label, "(再起動をやめて) 戻る")
	}
}

func TestInitialAgentChoice(t *testing.T) {
	agents := []string{"opencode", "claude", "agy"}

	// picked が有効な場合
	if got := initialAgentChoice(agents, "opencode", "claude"); got != "claude" {
		t.Errorf("initialAgentChoice with valid picked = %q, want %q", got, "claude")
	}

	// picked が "back" の場合は current に戻る
	if got := initialAgentChoice(agents, "opencode", "back"); got != "opencode" {
		t.Errorf("initialAgentChoice with 'back' picked = %q, want %q", got, "opencode")
	}

	// picked が空文字の場合は current になる
	if got := initialAgentChoice(agents, "agy", ""); got != "agy" {
		t.Errorf("initialAgentChoice with empty picked = %q, want %q", got, "agy")
	}

	// current がリストにない場合は先頭のエージェントになる
	if got := initialAgentChoice(agents, "unknown", ""); got != "opencode" {
		t.Errorf("initialAgentChoice with unknown current = %q, want %q", got, "opencode")
	}

	// エージェントリストが空の場合
	if got := initialAgentChoice(nil, "current", ""); got != "" {
		t.Errorf("initialAgentChoice with empty agents = %q, want empty string", got)
	}
}

func TestAgentLabelRemote(t *testing.T) {
	opts := agentRestartOptions([]string{"opencode", "remote"})
	if opts[0].label != "opencode" || opts[1].label != "remote agent" || opts[1].value != "remote" {
		t.Fatalf("opts = %+v", opts)
	}
}

func TestInitialToolSelection(t *testing.T) {
	tools := []config.ExternalTool{
		{Name: "a", Kind: config.ExternalToolMCP, Enabled: true},
		{Name: "b", Kind: config.ExternalToolOpenAPI, Enabled: false},
		{Name: "c", Kind: config.ExternalToolMCP, Enabled: true},
	}
	if got := initialToolSelection(tools, nil, false); strings.Join(got, ",") != "a,c" {
		t.Fatalf("default = %v", got)
	}
	// 前回の選択があればそれを使い、設定から消えた名前は落とす。
	if got := initialToolSelection(tools, []string{"b", "gone"}, true); strings.Join(got, ",") != "b" {
		t.Fatalf("saved = %v", got)
	}
	if got := initialToolSelection(tools, []string{}, true); len(got) != 0 {
		t.Fatalf("saved none = %v", got)
	}
	opts := toolOptions(tools)
	if len(opts) != 3 || opts[0].label != "a (MCP)" || opts[1].label != "b (OpenAPI)" {
		t.Fatalf("options = %+v", opts)
	}
}
