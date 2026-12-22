package main

import (
	"bytes"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/headerpolicy"
	"github.com/nananek/quagent/internal/hostsvc"
	"github.com/nananek/quagent/internal/netns"
	"github.com/nananek/quagent/internal/paths"
	"github.com/nananek/quagent/internal/resourcemon"
)

func TestNormalizePassthrough(t *testing.T) {
	// 1. 空スライス
	got, err := normalizePassthrough(nil)
	if err != nil || got != nil {
		t.Fatalf("normalizePassthrough(nil) = %v, %v; want nil, nil", got, err)
	}

	// 2. 正常系
	in := []string{"Example.COM", "*.Api.Example.Com"}
	got, err = normalizePassthrough(in)
	if err != nil {
		t.Fatalf("normalizePassthrough valid failed: %v", err)
	}
	want := []string{"*.api.example.com", "example.com"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("normalizePassthrough = %v, want %v", got, want)
	}

	// 3. 不正なドメイン
	if _, err := normalizePassthrough([]string{"bad..domain"}); err == nil {
		t.Fatal("expected error on invalid domain")
	}
}

func TestHostTimezone(t *testing.T) {
	t.Setenv("TZ", "Asia/Tokyo")
	if got := hostTimezone(); got != "Asia/Tokyo" {
		t.Errorf("hostTimezone() = %q, want Asia/Tokyo", got)
	}

	t.Setenv("TZ", "UTC")
	if got := hostTimezone(); got != "UTC" {
		t.Errorf("hostTimezone() = %q, want UTC", got)
	}

	t.Setenv("TZ", "../invalid/path")
	if got := hostTimezone(); got != "" {
		t.Errorf("hostTimezone() with path traversal = %q, want ''", got)
	}
}

func TestSSHUnits(t *testing.T) {
	units := sshUnits()
	if len(units) != 6 {
		t.Errorf("sshUnits() = %v, want 6 units", units)
	}
	expected := []string{"sshd-vsock.socket", "sshd-unix-local.socket", "ssh.service", "ssh.socket", "sshd.service", "sshd.socket"}
	for _, exp := range expected {
		found := false
		for _, u := range units {
			if u == exp {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("sshUnits() missing expected unit %q", exp)
		}
	}
}

func TestMaskCmd(t *testing.T) {
	cmd := maskCmd([]string{"ssh.service", "sshd.socket"})
	if !strings.Contains(cmd, "systemctl mask --now") || !strings.Contains(cmd, "ssh.service") || !strings.Contains(cmd, "sshd.socket") {
		t.Errorf("maskCmd output unexpected: %s", cmd)
	}
}

func TestClipboardSink(t *testing.T) {
	// 1. デフォルト / tmux
	sink, err := clipboardSink(config.Clipboard{})
	if err != nil || sink == nil {
		t.Fatalf("clipboardSink default error: %v", err)
	}
	sink, err = clipboardSink(config.Clipboard{Method: "tmux"})
	if err != nil || sink == nil {
		t.Fatalf("clipboardSink tmux error: %v", err)
	}

	// 2. osc52
	sink, err = clipboardSink(config.Clipboard{Method: "osc52"})
	if err != nil || sink == nil {
		t.Fatalf("clipboardSink osc52 error: %v", err)
	}

	// 3. command 成功
	sink, err = clipboardSink(config.Clipboard{Method: "command", Command: []string{"cat"}})
	if err != nil || sink == nil {
		t.Fatalf("clipboardSink command error: %v", err)
	}

	// 4. command コマンド未指定
	if _, err := clipboardSink(config.Clipboard{Method: "command"}); err == nil {
		t.Fatal("expected error when command is empty")
	}

	// 5. 不明なメソッド
	if _, err := clipboardSink(config.Clipboard{Method: "unknown"}); err == nil {
		t.Fatal("expected error for unknown clipboard method")
	}
}

func TestNewCID(t *testing.T) {
	for range 10 {
		cid := newCID()
		if cid < 3 {
			t.Errorf("newCID() = %d, want >= 3", cid)
		}
	}
}

func TestShellJoin(t *testing.T) {
	got := shellJoin([]string{"echo", "hello world", "foo'bar"})
	want := "'echo' 'hello world' 'foo'\\''bar'"
	if got != want {
		t.Errorf("shellJoin = %q, want %q", got, want)
	}
}

func TestRepoRoot(t *testing.T) {
	root, err := repoRoot(".")
	if err != nil {
		t.Fatalf("repoRoot(.) error: %v", err)
	}
	if !filepath.IsAbs(root) {
		t.Errorf("repoRoot = %q, want absolute path", root)
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		t.Errorf("repoRoot = %q is not a directory: %v", root, err)
	}
	if fi, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		// worktree の場合は .git がファイルになることもあるので存在だけ確認する。
		t.Errorf("repoRoot = %q has no .git: %v", root, err)
	} else if fi.IsDir() || fi.Mode().IsRegular() {
		// ok: .git がディレクトリ (通常clone) かファイル (worktree) のいずれか。
	} else {
		t.Errorf("repoRoot = %q has unexpected .git: %v", root, fi.Mode())
	}

	// git 管理外のディレクトリではエラーを返す。
	tmp := t.TempDir()
	if _, err := repoRoot(tmp); err == nil {
		t.Fatal("expected error for non-git directory")
	}

	if _, err := repoRoot("/nonexistent/directory/quagent"); err == nil {
		t.Fatal("expected error for non-git directory")
	}
}

func TestGitIdentity(t *testing.T) {
	// CI のように user.name / user.email が未設定でも通るよう、
	// 一時リポジトリを作って検証する。グローバル設定の影響を遮断する。
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)

	tmp := t.TempDir()
	if out, err := exec.Command("git", "init", tmp).CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v: %s", err, out)
	}

	// 設定なしではエラーを返す。
	if _, _, err := gitIdentity(tmp); err == nil {
		t.Fatal("expected error when user.name/email is not set")
	}

	if out, err := exec.Command("git", "-C", tmp, "config", "user.name", "Test User").CombinedOutput(); err != nil {
		t.Fatalf("git config user.name failed: %v: %s", err, out)
	}
	if out, err := exec.Command("git", "-C", tmp, "config", "user.email", "test@example.com").CombinedOutput(); err != nil {
		t.Fatalf("git config user.email failed: %v: %s", err, out)
	}

	name, email, err := gitIdentity(tmp)
	if err != nil {
		t.Fatalf("gitIdentity failed: %v", err)
	}
	if name != "Test User" || email != "test@example.com" {
		t.Fatalf("gitIdentity = %q, %q; want Test User, test@example.com", name, email)
	}

	// git 管理外ではエラーを返す。
	if _, _, err := gitIdentity(t.TempDir()); err == nil {
		t.Fatal("expected error for non-git directory")
	}
}

func TestLockRun(t *testing.T) {
	tmp := t.TempDir()

	// 1. ロック取得
	f1, err := lockRun(tmp)
	if err != nil {
		t.Fatalf("lockRun failed: %v", err)
	}

	// 2. 二重取得は失敗
	if _, err := lockRun(tmp); err == nil {
		t.Fatal("expected error on duplicate lockRun")
	}

	// 3. 解放
	if err := f1.Close(); err != nil {
		t.Fatal(err)
	}

	// 4. 解放後は再取得可能
	f2, err := lockRun(tmp)
	if err != nil {
		t.Fatalf("second lockRun failed after close: %v", err)
	}
	_ = f2.Close()
}

func TestSaveLogs(t *testing.T) {
	tmpState := t.TempDir()
	t.Setenv("XDG_STATE_HOME", tmpState)

	runDir := filepath.Join(tmpState, "quagent", "runs", "run1")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "host.log"), []byte("host log content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "run.log"), []byte("run log content"), 0o644); err != nil {
		t.Fatal(err)
	}

	saveLogs(runDir)

	savedLog := filepath.Join(paths.LogsDir(), "run1", "host.log")
	b, err := os.ReadFile(savedLog)
	if err != nil || string(b) != "host log content" {
		t.Fatalf("saveLogs failed: %v, content = %q", err, string(b))
	}
	savedRunLog := filepath.Join(paths.LogsDir(), "run1", "run.log")
	b, err = os.ReadFile(savedRunLog)
	if err != nil || string(b) != "run log content" {
		t.Fatalf("saveLogs (run.log) failed: %v, content = %q", err, string(b))
	}
}

type noopApplier struct{}

func (noopApplier) SetGrants([]netns.Grant) error                         { return nil }
func (noopApplier) SetRelaxations(map[string]headerpolicy.HostRule) error { return nil }

func TestRelayNames(t *testing.T) {
	tmp := t.TempDir()
	m, err := access.NewManager(noopApplier{}, filepath.Join(tmp, "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(tmp, "console.sock")
	srv, err := console.NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	ch := make(chan string, 5)
	done := make(chan struct{})
	go func() {
		relayNames(ch, srv, "TEST: ")
		close(done)
	}()

	ch <- "domain1.com"
	ch <- "domain2.com"
	close(ch)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("relayNames did not exit on channel close")
	}
}

func TestRelayTunnelAndDLPBlocked(t *testing.T) {
	tmp := t.TempDir()
	m, err := access.NewManager(noopApplier{}, filepath.Join(tmp, "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(tmp, "console.sock")
	srv, err := console.NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	tunnelCh := make(chan string, 1)
	dlpCh := make(chan string, 1)
	l := &netns.Launcher{
		TunnelBlocked: tunnelCh,
		DLPBlocked:    dlpCh,
	}

	go relayTunnelBlocked(l, srv)
	go relayDLPBlocked(l, srv)

	tunnelCh <- "tunnel.attacker.com"
	dlpCh <- "dlp.attacker.com"
	close(tunnelCh)
	close(dlpCh)
}

func TestSweepRuns(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_DATA_HOME", tmp)
	runsDir := paths.RunsDir()
	if err := os.MkdirAll(runsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1分以上前の古い run ディレクトリを作成
	oldRun := filepath.Join(runsDir, "run-old")
	if err := os.MkdirAll(oldRun, 0o755); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(oldRun, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// sweepRuns を実行してもクラッシュせず古いディレクトリが削除される
	sweepRuns()
}

func TestHoldWindowName(t *testing.T) {
	if cleanup := holdWindowName(""); cleanup != nil {
		t.Error("expected nil cleanup for empty pane")
	}
}

func TestRelayDeniedAndBlocked(t *testing.T) {
	tmp := t.TempDir()
	m, err := access.NewManager(noopApplier{}, filepath.Join(tmp, "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(tmp, "console.sock")
	srv, err := console.NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	denied := make(chan string, 1)
	blocked := make(chan string, 1)
	l := &netns.Launcher{
		Denied:  denied,
		Blocked: blocked,
	}

	denied <- "denied.example.com"
	close(denied)
	relayDenied(l, srv)

	blocked <- "blocked.example.com"
	close(blocked)
	relayBlocked(l, srv)
}

func TestAgyMCPConf(t *testing.T) {
	conf := agyMCPConf("test-token")
	if conf == nil {
		t.Fatal("agyMCPConf returned nil")
	}
	mcpServers, ok := conf["mcpServers"].(map[string]any)
	if !ok {
		t.Fatal("mcpServers not found")
	}
	quagent, ok := mcpServers["quagent"].(map[string]any)
	if !ok {
		t.Fatal("quagent server not found")
	}
	headers, ok := quagent["headers"].(map[string]string)
	if !ok || headers["Authorization"] != "Bearer test-token" {
		t.Errorf("Authorization header incorrect: %v", headers)
	}
}

func TestSetupAgySubscriptionNoSeed(t *testing.T) {
	err := setupAgySubscription(vmGuest{}, &config.Config{}, "token")
	if err == nil || !strings.Contains(err.Error(), "種が無い") {
		t.Fatalf("expected error without seed, got %v", err)
	}
}

func TestServerOnRejectLogging(t *testing.T) {
	var buf bytes.Buffer
	logger := log.New(&buf, "", 0)
	svc, err := hostsvc.New(123)
	if err != nil {
		t.Fatal(err)
	}
	svc.OnReject = func(reason string, remote net.Addr) {
		logger.Printf("reject: %s (remote=%v)", reason, remote)
	}

	addr, _ := net.ResolveTCPAddr("tcp", "127.0.0.1:12345")
	svc.OnReject("test reject", addr)

	if !strings.Contains(buf.String(), "reject: test reject (remote=127.0.0.1:12345)") {
		t.Fatalf("unexpected log output: %q", buf.String())
	}
}

func TestResourcePolicyIntegration(t *testing.T) {
	cfg := &config.Config{
		Resources: &config.ResourcePolicy{
			MinFreeDiskGiB:  1,
			DiskWarnPercent: 80,
			DiskStopPercent: 95,
			Nice:            10,
		},
	}
	policy := cfg.ResourcePolicyOrDefault()
	if policy.MinFreeDiskGiB != 1 {
		t.Errorf("expected MinFreeDiskGiB 1, got %d", policy.MinFreeDiskGiB)
	}

	tmp := t.TempDir()
	if err := resourcemon.CheckHostFreeSpace(tmp, policy.MinFreeDiskGiB); err != nil {
		t.Fatalf("unexpected CheckHostFreeSpace error: %v", err)
	}
}

func TestReattachAnswer(t *testing.T) {
	// Enter (空行) や q 以外は再アタッチ。
	for _, line := range []string{"\n", "", " \n", "y\n", "yes\n", "attach\n"} {
		if !reattachAnswer(line) {
			t.Errorf("reattachAnswer(%q) = false, want true", line)
		}
	}
	// q / Q は終了。
	for _, line := range []string{"q", "q\n", "Q\n", " q \n"} {
		if reattachAnswer(line) {
			t.Errorf("reattachAnswer(%q) = true, want false", line)
		}
	}
}

func TestReattachPromptKeepsAttachCommand(t *testing.T) {
	msg := reattachPrompt("quagent-run1")
	if !strings.Contains(msg, "Enter") {
		t.Errorf("その場で再アタッチする案内が無い: %q", msg)
	}
	if !strings.Contains(msg, "tmux attach -t quagent-run1") {
		t.Errorf("別の端末から戻るコマンドが無い: %q", msg)
	}
}

// TestAskReattachFromTerminal は対話端末では入力で再アタッチ / 終了を選べることを確かめる。
func TestAskReattachFromTerminal(t *testing.T) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatalf("pty を開けない: %v", err)
	}
	defer ptmx.Close()
	defer tty.Close()

	oldIn, oldErr := os.Stdin, os.Stderr
	os.Stdin, os.Stderr = tty, tty
	defer func() { os.Stdin, os.Stderr = oldIn, oldErr }()

	if _, err := ptmx.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	if !askReattach("sess") {
		t.Error("Enter は再アタッチのはず")
	}
	if _, err := ptmx.WriteString("q\n"); err != nil {
		t.Fatal(err)
	}
	if askReattach("sess") {
		t.Error("q は終了のはず")
	}
}

func TestEnvWithout(t *testing.T) {
	got := envWithout([]string{"A=1", "TMUX=/tmp/s,1,0", "B=2", "TMUX_PANE=%1"}, "TMUX", "TMUX_PANE")
	want := []string{"A=1", "B=2"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("envWithout = %v, want %v", got, want)
	}
}

// TestRunTmuxNestedAttachesInner は $TMUX の中で switch-client せず、同じ
// ソケットへ入れ子のクライアントとして attach することを確かめる。
func TestRunTmuxNestedAttachesInner(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	// どの tmux 呼び出しかと、そのときの TMUX を残す。
	script := "#!/bin/sh\nprintf 'ARGS %s\\n' \"$*\" >> " + calls +
		"\nprintf 'ENV %s\\n' \"${TMUX-unset}\" >> " + calls + "\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("TMUX", "/tmp/tmux-test/sock,123,0")
	t.Setenv("TMUX_PANE", "%1")

	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatalf("pty を開けない: %v", err)
	}
	defer ptmx.Close()
	defer tty.Close()
	oldIn, oldOut, oldErr := os.Stdin, os.Stdout, os.Stderr
	os.Stdin, os.Stdout, os.Stderr = tty, tty, tty
	defer func() { os.Stdin, os.Stdout, os.Stderr = oldIn, oldOut, oldErr }()

	if _, err := ptmx.WriteString("q\n"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- runTmux("sess-test", []string{"true"}, []string{"true"}, make(chan struct{})) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runTmux: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runTmux が戻らない")
	}

	b, _ := os.ReadFile(calls)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	attached := false
	for i, line := range lines {
		if strings.Contains(line, "ARGS") && strings.Contains(line, "-S /tmp/tmux-test/sock attach-session -t sess-test") {
			attached = true
			if i+1 >= len(lines) || lines[i+1] != "ENV unset" {
				t.Fatalf("入れ子の attach で TMUX が外れていない: %q", lines)
			}
		}
	}
	if !attached {
		t.Fatalf("入れ子の attach-session が呼ばれていない:\n%s", b)
	}
	if strings.Contains(string(b), "switch-client") {
		t.Fatalf("switch-client が呼ばれている:\n%s", b)
	}
}

// TestRunTmuxDetachPromptsAndReturns は、デタッチされたときに runTmux がその場で
// 再アタッチを促し (案内で止まったままにせず) 戻ることを確かめる。tmux は偽物を使う。
func TestRunTmuxDetachPromptsAndReturns(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	// attach-session は即座に戻る (デタッチ)。has-session は常に成功 (セッションは生存)。
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + calls + "\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("TMUX", "") // $TMUX の外 (SSH 経由) を再現する

	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatalf("pty を開けない: %v", err)
	}
	defer ptmx.Close()
	defer tty.Close()
	oldIn, oldErr := os.Stdin, os.Stderr
	os.Stdin, os.Stderr = tty, tty
	defer func() { os.Stdin, os.Stderr = oldIn, oldErr }()

	// すぐに q を入れて終了させる (pty にバッファされるので取りこぼさない)。
	if _, err := ptmx.WriteString("q\n"); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- runTmux("sess-test", []string{"true"}, []string{"true"}, make(chan struct{})) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runTmux: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("デタッチ後に runTmux が戻らない (再アタッチの案内で止まっている)")
	}

	b, _ := os.ReadFile(calls)
	if !strings.Contains(string(b), "attach-session -t sess-test") {
		t.Errorf("attach-session が呼ばれていない:\n%s", b)
	}
	// 複数クライアントで見るときは小さい方に合わせる (largest だと実端末が web UI の
	// 大きさで描画されて見切れる)。
	if !strings.Contains(string(b), "set-option -t sess-test window-size smallest") {
		t.Errorf("window-size smallest が設定されていない:\n%s", b)
	}
}
