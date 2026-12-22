package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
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

// TestHelperDetachStdioToLog は detachStdioToLog を別プロセスで実行して結果を
// 確かめるための補助テスト。
func TestHelperDetachStdioToLog(t *testing.T) {
	if os.Getenv("QUAGENT_TEST_DETACH_STDIO_HELPER") != "1" {
		t.Skip("helper")
	}
	work := os.Getenv("QUAGENT_TEST_DETACH_WORK")
	if err := detachStdioToLog(work, false); err != nil {
		if os.Getenv("QUAGENT_TEST_DETACH_MODE") == "fail" {
			// 付け替えに失敗しても標準エラーはそのまま使えるはず。
			fmt.Fprintln(os.Stderr, "DETACH_FAILED_MARKER")
			os.Exit(0)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	fmt.Println("STDOUT_AFTER_DETACH")
	logf("STDERR_AFTER_DETACH")
	os.Exit(0)
}

func startDetachStdioHelper(t *testing.T, work, mode string) (*exec.Cmd, io.Reader, io.Reader) {
	t.Helper()
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperDetachStdioToLog$")
	cmd.Env = append(os.Environ(),
		"QUAGENT_TEST_DETACH_STDIO_HELPER=1",
		"QUAGENT_TEST_DETACH_WORK="+work,
		"QUAGENT_TEST_DETACH_MODE="+mode,
	)
	cmd.Stdout = outW
	cmd.Stderr = errW
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = outW.Close()
	_ = errW.Close()
	t.Cleanup(func() {
		_ = outR.Close()
		_ = errR.Close()
	})
	return cmd, outR, errR
}

// TestDetachStdioToLogRedirectsStdio は hub が起動した子と同じ条件 (標準入出力が
// パイプ) で detachStdioToLog が出力を run.log へ移すことを確かめる。
func TestDetachStdioToLogRedirectsStdio(t *testing.T) {
	work := t.TempDir()
	cmd, outR, errR := startDetachStdioHelper(t, work, "ok")
	outBytes, _ := io.ReadAll(outR)
	errBytes, _ := io.ReadAll(errR)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper の終了: %v", err)
	}
	if !strings.Contains(string(errBytes), "バックグラウンドへ移る") {
		t.Errorf("付け替え前の案内がパイプへ出ていない: %q", errBytes)
	}
	if strings.Contains(string(outBytes), "STDOUT_AFTER_DETACH") ||
		strings.Contains(string(errBytes), "STDERR_AFTER_DETACH") {
		t.Errorf("付け替え後の出力がパイプへ漏れている: stdout=%q stderr=%q", outBytes, errBytes)
	}
	logData, err := os.ReadFile(filepath.Join(work, "run.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"バックグラウンドで実行中", "STDOUT_AFTER_DETACH", "STDERR_AFTER_DETACH"} {
		if !strings.Contains(string(logData), want) {
			t.Errorf("run.log に %q が無い: %q", want, logData)
		}
	}
}

// TestDetachStdioToLogFailureKeepsStdio は付け替えに失敗したときにエラーを
// 返し、標準入出力は付け替え前のまま残ることを確かめる。
func TestDetachStdioToLogFailureKeepsStdio(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(blocker, "work") // 親がファイルなので run.log を開けない
	cmd, _, errR := startDetachStdioHelper(t, work, "fail")
	errBytes, _ := io.ReadAll(errR)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper の終了: %v", err)
	}
	if !strings.Contains(string(errBytes), "DETACH_FAILED_MARKER") {
		t.Errorf("付け替え失敗後も標準エラーが生きていない: %q", errBytes)
	}
}

// TestHelperSIGPIPEClosedPipe は閉じたパイプへログを書き続ける補助テスト。
// 親が READY を読んだ直後に標準エラーの読み口を閉じる (hub の終了に相当する)。
func TestHelperSIGPIPEClosedPipe(t *testing.T) {
	if os.Getenv("QUAGENT_TEST_SIGPIPE_HELPER") != "1" {
		t.Skip("helper")
	}
	if os.Getenv("QUAGENT_TEST_SIGPIPE_IGNORE") == "1" {
		ignoreSIGPIPE()
	} else {
		signal.Reset(syscall.SIGPIPE)
	}
	fmt.Println("READY")
	for i := 0; i < 200; i++ {
		logf("tick %d", i)
		time.Sleep(10 * time.Millisecond)
	}
	if result := os.Getenv("QUAGENT_TEST_SIGPIPE_RESULT"); result != "" {
		_ = os.WriteFile(result, []byte("survived"), 0o600)
	}
	os.Exit(0)
}

func runSIGPIPEHelper(t *testing.T, ignore bool) error {
	t.Helper()
	result := filepath.Join(t.TempDir(), "result")
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer outR.Close()
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperSIGPIPEClosedPipe$")
	env := append(os.Environ(),
		"QUAGENT_TEST_SIGPIPE_HELPER=1",
		"QUAGENT_TEST_SIGPIPE_RESULT="+result,
	)
	if ignore {
		env = append(env, "QUAGENT_TEST_SIGPIPE_IGNORE=1")
	}
	cmd.Env = env
	cmd.Stdout = outW
	cmd.Stderr = errW
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = outW.Close()
	_ = errW.Close()
	line, err := bufio.NewReader(outR).ReadString(10)
	if err != nil || strings.TrimSpace(line) != "READY" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("helper の準備ができなかった: %q, %v", line, err)
	}
	// hub の終了に相当する: 標準エラーの読み口を閉じる。
	_ = errR.Close()
	waitErr := cmd.Wait()
	if !ignore {
		return waitErr
	}
	if waitErr != nil {
		return fmt.Errorf("SIGPIPE を無視したのに子が終了した: %w", waitErr)
	}
	if _, err := os.Stat(result); err != nil {
		return fmt.Errorf("子が最後まで書き切っていない: %w", err)
	}
	return nil
}

// TestSIGPIPEIgnoredSurvivesClosedPipe は、run の入口で SIGPIPE を無視して
// おけば、hub の終了で読み口が閉じたパイプへログを書いても死なないことを
// 確かめる。
func TestSIGPIPEIgnoredSurvivesClosedPipe(t *testing.T) {
	if err := runSIGPIPEHelper(t, true); err != nil {
		t.Fatal(err)
	}
}

// TestSIGPIPEDefaultDiesOnClosedPipe は対照実験: 無視しなければ同じ条件で
// SIGPIPE により死ぬことを確かめ、上のテストが無意味でないことを担保する。
func TestSIGPIPEDefaultDiesOnClosedPipe(t *testing.T) {
	err := runSIGPIPEHelper(t, false)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("子はシグナルで死ぬはず: %v", err)
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGPIPE {
		t.Fatalf("死因は SIGPIPE のはず: %v", exitErr)
	}
}
