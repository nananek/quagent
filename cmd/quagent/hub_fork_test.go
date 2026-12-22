package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestShouldForkHub は fork の判定表を確かめる。
func TestShouldForkHub(t *testing.T) {
	cases := []struct {
		name        string
		hub         bool
		interactive bool
		forkChild   bool
		hubLaunched bool
		want        bool
	}{
		{"hub+対話", true, true, false, false, true},
		{"hub なし", false, true, false, false, false},
		{"hub だが非対話", true, false, false, false, false},
		{"既に fork した子", true, true, true, false, false},
		{"hub が起動した子", true, true, false, true, false},
		{"fork 子かつ hub 起動", true, true, true, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldForkHub(tc.hub, tc.interactive, tc.forkChild, tc.hubLaunched); got != tc.want {
				t.Errorf("shouldForkHub(%v,%v,%v,%v) = %v, want %v",
					tc.hub, tc.interactive, tc.forkChild, tc.hubLaunched, got, tc.want)
			}
		})
	}
}

// TestForkRunArgs は runOpts を子プロセス用の引数へ組み立てるときに、
// TUI / CLI の指定が落ちないことを確かめる。
func TestForkRunArgs(t *testing.T) {
	o := runOpts{
		Repos:        []string{"/r/a", "/r/b"},
		Recipe:       "arch",
		CPUs:         4,
		MemMiB:       8192,
		Allow:        []string{"example.com", "*.example.org"},
		Interactive:  true,
		MountTmp:     true,
		Copy:         true,
		WorkSize:     "20G",
		NestedVirt:   true,
		LocalHead:    true,
		Agent:        "codex",
		PRApproval:   false,
		ToolsSet:     true,
		Tools:        []string{"docs", "search"},
		WithTools:    []string{"extra"},
		WithoutTools: []string{"skip"},
		Hub:          true,
		TermTheme:    "light",
	}
	want := []string{
		"run",
		"--repo", "/r/a",
		"--repo", "/r/b",
		"--image", "arch",
		"--cpus", "4",
		"--mem", "8192",
		"--allow", "example.com *.example.org",
		"--copy",
		"--work-size", "20G",
		"--mount-tmp",
		"--nested-virt",
		"--local-head",
		"--agent", "codex",
		"--pr-approval=false",
		"--tools=docs,search",
		"--with-tool", "extra",
		"--without-tool", "skip",
		"--hub",
		"--term-theme", "light",
	}
	got := forkRunArgs(o)
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("forkRunArgs =\n%q\nwant\n%q", got, want)
	}

	// 単一 repo とリモート repo、外部ツールなしも保つ。
	got = forkRunArgs(runOpts{
		Repo:        "/only",
		RemoteRepos: []string{"https://github.com/org/repo.git"},
		PRApproval:  true,
		ToolsSet:    true,
		Tools:       []string{},
		Hub:         true,
	})
	want = []string{
		"run",
		"--repo", "/only",
		"--remote-repo", "https://github.com/org/repo.git",
		"--pr-approval=true",
		"--tools=none",
		"--hub",
	}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("forkRunArgs (単一 repo) =\n%q\nwant\n%q", got, want)
	}
}

// TestAwaitForkStatus は ready / stay / 終了 / タイムアウトの扱いを確かめる。
func TestAwaitForkStatus(t *testing.T) {
	t.Run("ready", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer pr.Close()
		go func() {
			_, _ = pw.WriteString("ready\n")
			_ = pw.Close()
		}()
		got, err := awaitForkStatus(pr, time.Second)
		if err != nil || got != forkStatusReady {
			t.Fatalf("awaitForkStatus = %q, %v", got, err)
		}
	})
	t.Run("改行なしでも状態を読む", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer pr.Close()
		go func() {
			_, _ = pw.WriteString("stay")
			_ = pw.Close()
		}()
		got, err := awaitForkStatus(pr, time.Second)
		if err != nil || got != forkStatusStay {
			t.Fatalf("awaitForkStatus = %q, %v", got, err)
		}
	})
	t.Run("状態なしで終了", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer pr.Close()
		_ = pw.Close()
		if _, err := awaitForkStatus(pr, time.Second); !errors.Is(err, errForkEndedBeforeStatus) {
			t.Fatalf("err = %v, want errForkEndedBeforeStatus", err)
		}
	})
	t.Run("タイムアウト", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer pr.Close()
		defer pw.Close()
		start := time.Now()
		if _, err := awaitForkStatus(pr, 50*time.Millisecond); !errors.Is(err, errForkTimeout) {
			t.Fatalf("err = %v, want errForkTimeout", err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("タイムアウトに時間がかかりすぎた: %v", time.Since(start))
		}
	})
}

// forkTestCommand は fd 3 へ状態を書く子プロセス用のコマンドを作る。
func forkTestCommand(t *testing.T, script string) (*exec.Cmd, *os.File) {
	t.Helper()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", script)
	cmd.ExtraFiles = []*os.File{pw}
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		t.Fatalf("子プロセスを起動できない: %v", err)
	}
	_ = pw.Close()
	return cmd, pr
}

// TestSuperviseForkedChildReady は ready を受け取ったら親が子の終了を待たずに
// 成功で戻り、子が動き続けることを確かめる。
func TestSuperviseForkedChildReady(t *testing.T) {
	cmd, pr := forkTestCommand(t, "printf 'ready\\n' >&3; exec sleep 30")
	defer pr.Close()
	pid := cmd.Process.Pid
	start := time.Now()
	if err := superviseForkedChild(cmd, pr, 2*time.Second); err != nil {
		t.Fatalf("superviseForkedChild: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("ready 後も親が待っている: %v", time.Since(start))
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("子が切り離されて動き続けていない: %v", err)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

// TestSuperviseForkedChildStay は登録失敗でフォークしない子の終了を親が待つことを確かめる。
func TestSuperviseForkedChildStay(t *testing.T) {
	t.Run("正常終了", func(t *testing.T) {
		cmd, pr := forkTestCommand(t, "printf 'stay\\n' >&3; exit 0")
		defer pr.Close()
		if err := superviseForkedChild(cmd, pr, 2*time.Second); err != nil {
			t.Fatalf("superviseForkedChild: %v", err)
		}
	})
	t.Run("異常終了", func(t *testing.T) {
		cmd, pr := forkTestCommand(t, "printf 'stay\\n' >&3; exit 3")
		defer pr.Close()
		err := superviseForkedChild(cmd, pr, 2*time.Second)
		if err == nil || !strings.Contains(err.Error(), "終了コード 3") {
			t.Fatalf("err = %v, want 終了コード 3", err)
		}
	})
}

// TestSuperviseForkedChildFailureBeforeReady は状態を返さずに終了した子を
// 起動失敗として扱い、終了コードを伝えることを確かめる。
func TestSuperviseForkedChildFailureBeforeReady(t *testing.T) {
	t.Run("非 0 終了", func(t *testing.T) {
		cmd, pr := forkTestCommand(t, "exit 5")
		defer pr.Close()
		err := superviseForkedChild(cmd, pr, 2*time.Second)
		if err == nil || !strings.Contains(err.Error(), "終了コード 5") {
			t.Fatalf("err = %v, want 終了コード 5", err)
		}
	})
	t.Run("0 終了でも状態なしは失敗", func(t *testing.T) {
		cmd, pr := forkTestCommand(t, "exit 0")
		defer pr.Close()
		if err := superviseForkedChild(cmd, pr, 2*time.Second); err == nil {
			t.Fatal("状態を返さない子が成功扱いになった")
		}
	})
}

// TestSuperviseForkedChildTimeout は応答の無い子を終了させてタイムアウトを返すことを確かめる。
func TestSuperviseForkedChildTimeout(t *testing.T) {
	cmd, pr := forkTestCommand(t, "exec sleep 30")
	defer pr.Close()
	start := time.Now()
	err := superviseForkedChild(cmd, pr, 100*time.Millisecond)
	if !errors.Is(err, errForkTimeout) {
		t.Fatalf("err = %v, want errForkTimeout", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("タイムアウト後の終了に時間がかかりすぎた: %v", time.Since(start))
	}
}

// TestNotifyForkStay は登録失敗の合図を 1 行書いて閉じることを確かめる。
func TestNotifyForkStay(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	notifyForkStay(pw)
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(pr)
	if buf.String() != forkStatusStay+"\n" {
		t.Fatalf("合図 = %q", buf.String())
	}
}

// TestHelperDetachForkedChild は detachForkedChild を別プロセスで実行して
// 結果を確かめるための補助テスト。
func TestHelperDetachForkedChild(t *testing.T) {
	if os.Getenv("QUAGENT_TEST_DETACH_HELPER") != "1" {
		t.Skip("helper")
	}
	ready := os.NewFile(forkReadyFD, "hub-fork-status")
	if err := detachForkedChild(os.Getenv("QUAGENT_TEST_DETACH_WORK"), ready, ""); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	fmt.Println("AFTER_DETACH_MARKER")
	os.Exit(0)
}

// TestDetachForkedChildRedirectsStdio は detachForkedChild が setsid と標準入出力の
// 付け替えを行い、親へ ready を返し、端末だった出力がログファイルへ移ることを確かめる。
func TestDetachForkedChildRedirectsStdio(t *testing.T) {
	work := t.TempDir()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperDetachForkedChild$")
	cmd.Env = append(os.Environ(),
		"QUAGENT_TEST_DETACH_HELPER=1",
		"QUAGENT_TEST_DETACH_WORK="+work,
	)
	cmd.ExtraFiles = []*os.File{pw}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	status, err := awaitForkStatus(pr, 5*time.Second)
	if err != nil || status != forkStatusReady {
		t.Fatalf("awaitForkStatus = %q, %v", status, err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper の終了: %v\n%s", err, out.String())
	}
	logData, err := os.ReadFile(filepath.Join(work, "run.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "AFTER_DETACH_MARKER") {
		t.Errorf("付け替え後の出力が run.log に無い: %q", logData)
	}
	if strings.Contains(out.String(), "AFTER_DETACH_MARKER") {
		t.Errorf("付け替え後の出力が親の端末へ漏れている: %q", out.String())
	}
}

// TestRunTmuxHeadlessDoesNotAttach は headless では tmux セッションを作るが
// attach-session を呼ばないことを確かめる。
func TestRunTmuxHeadlessDoesNotAttach(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + calls + "\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	quit := make(chan struct{})
	close(quit)
	if err := runTmuxHeadless("sess-headless", []string{"true"}, []string{"true"}, quit); err != nil {
		t.Fatalf("runTmuxHeadless: %v", err)
	}
	b, _ := os.ReadFile(calls)
	got := string(b)
	if !strings.Contains(got, "new-session") {
		t.Errorf("tmux セッションを作っていない:\n%s", got)
	}
	if strings.Contains(got, "attach-session") {
		t.Errorf("headless なのに attach-session を呼んでいる:\n%s", got)
	}
}
