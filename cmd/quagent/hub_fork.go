package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/nananek/quagent/internal/hub"
)

// --hub 付きの run を、VM 起動と hub 登録が済んだ時点で端末から切り離して
// バックグラウンドへ移す。
//
// Go には fork() が無いので、起動時に同じ実行ファイルを子プロセスとして
// 起動し直し (re-exec)、子が VM とセッションを持ったまま親は起動結果だけを
// 待つ。成功したら子は setsid と標準入出力の付け替えで端末から離れ、親は
// 終了する。登録できなかったときは子は端末の TUI をそのまま続け、親は子の
// 終了を待つ (フォークしない)。既に hub が Setsid で起動した子
// (QUAGENT_LAUNCH_ID あり) は再フォークせず、そのままバックグラウンドで動く。
const (
	// forkChildEnv は re-exec した子であることを示す内部マーカー。
	// 利用者が値を偽装してフォークを抑止できるが、これは UX のための目印で
	// 権限境界ではない。
	forkChildEnv = "QUAGENT_HUB_FORK_CHILD"
	// forkReadyFD は子から親への起動状態の書き込み口 (ExtraFiles の fd 3)。
	forkReadyFD = 3

	forkStatusReady = "ready"
	forkStatusStay  = "stay"

	// hubForkReadyTimeout は起動完了 (VM 起動 + hub 登録) を待つ上限。
	// VM の起動待ちや cloud-init の待ちを十分に含める。
	hubForkReadyTimeout = 20 * time.Minute
)

var (
	errForkEndedBeforeStatus = errors.New("子プロセスが起動状態を返す前に終了した")
	errForkTimeout           = errors.New("起動の完了を待つ時間を過ぎた")
)

// shouldForkHub は run を fork すべきかを返す。--hub 付きで対話起動のときだけ
// fork し、既に fork した子や hub が起動した子では繰り返さない。
func shouldForkHub(hub, interactive, forkChild, hubLaunched bool) bool {
	return hub && interactive && !forkChild && !hubLaunched
}

// ignoreSIGPIPE は SIGPIPE を無視する。hub が起動した run は標準エラーが
// hub へのパイプにつながり、hub の終了で読み口が閉じた後にログを書くと
// SIGPIPE で死ぬ。無視しておけば書き込みは EPIPE のエラーとして返り、
// logf は戻り値を捨てるので処理を続けられる。登録後に標準入出力を
// run.log へ付け替える (detachStdioToLog) までの窓と、付け替えに失敗した
// ときの保険として、run の入口で常時有効にする。
//
// SIG_IGN は exec をまたいで子プロセスへ継承される。run が起動する主な子は
// QEMU と tmux と tailscaled で、いずれもパイプやソケットへの書き込みで
// SIGPIPE に頼る作りではなく、Go 製の子は起動時に無視されていれば EPIPE を
// エラーとして扱う。継承されても「シグナルで死なずエラーが返る」方向に倒れる
// だけなので、子に限定せず run プロセス全体で無視する。
func ignoreSIGPIPE() {
	signal.Ignore(syscall.SIGPIPE)
}

// runMain は run の入口。必要ならバックグラウンドへ re-exec してから run を呼ぶ。
func runMain(o runOpts) error {
	ignoreSIGPIPE()
	forkChild := os.Getenv(forkChildEnv) == "1"
	if forkChild {
		// 子やその先のプロセスへ内部マーカーを引き継がない。
		_ = os.Unsetenv(forkChildEnv)
	}
	hubLaunched := os.Getenv(hub.LaunchIDEnv) != ""
	if hubLaunched {
		o.hubLaunched = true
	}
	if shouldForkHub(o.Hub, o.Interactive, forkChild, hubLaunched) {
		return forkHubRun(o)
	}
	if forkChild {
		o.forkReady = os.NewFile(forkReadyFD, "hub-fork-status")
	}
	if hubLaunched {
		// hub が Setsid で起動した子は端末を持たない。tmux セッションは作るが
		// 端末へ attach せず、終了だけを待つ。
		o.Interactive = true
		o.headless = true
	}
	return run(o)
}

// forkHubRun は自分自身を子プロセスとして起動し直し、子が VM の起動と hub 登録を
// 終えるまで待つ。子には端末をそのまま引き継がせる (起動ログを見せ、登録に失敗
// したときは TUI をそのまま続けられるようにするため)。成功時は子が自分で setsid
// と標準入出力の付け替えを行ってから "ready" を返す。
func forkHubRun(o runOpts) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, forkRunArgs(o)...)
	cmd.Env = append(envWithout(os.Environ(), forkChildEnv), forkChildEnv+"=1")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr

	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd.ExtraFiles = []*os.File{pw}
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return err
	}
	_ = pw.Close()

	// 端末の Ctrl-C (SIGINT) は同じプロセスグループの子へ直接届くので、親は
	// 受け取って無視し、子の後始末を待つ。親の PID へ送られた SIGTERM は子へ転送する。
	sigInt := make(chan os.Signal, 1)
	signal.Notify(sigInt, os.Interrupt)
	sigTerm := make(chan os.Signal, 1)
	signal.Notify(sigTerm, syscall.SIGTERM)
	stop := make(chan struct{})
	defer func() {
		close(stop)
		signal.Stop(sigInt)
		signal.Stop(sigTerm)
	}()
	go func() {
		for {
			select {
			case s := <-sigTerm:
				_ = cmd.Process.Signal(s)
			case <-stop:
				return
			}
		}
	}()

	err = superviseForkedChild(cmd, pr, hubForkReadyTimeout)
	_ = pr.Close()
	return err
}

// forkRunArgs は runOpts を子プロセス用の `quagent run ...` 引数へ組み立てる。
// TUI から起動した場合も同じ引数で再実行できるよう、指定された値だけを渡す。
func forkRunArgs(o runOpts) []string {
	args := []string{"run"}
	if len(o.Repos) > 0 {
		for _, r := range o.Repos {
			args = append(args, "--repo", r)
		}
	} else if o.Repo != "" {
		args = append(args, "--repo", o.Repo)
	}
	for _, u := range o.RemoteRepos {
		args = append(args, "--remote-repo", u)
	}
	if o.Branch != "" {
		args = append(args, "--branch", o.Branch)
	}
	if o.Recipe != "" {
		args = append(args, "--image", o.Recipe)
	}
	if o.CPUs != 0 {
		args = append(args, "--cpus", strconv.Itoa(o.CPUs))
	}
	if o.MemMiB != 0 {
		args = append(args, "--mem", strconv.Itoa(o.MemMiB))
	}
	if len(o.Allow) > 0 {
		args = append(args, "--allow", strings.Join(o.Allow, " "))
	}
	if o.Copy {
		args = append(args, "--copy")
	}
	if o.WorkSize != "" {
		args = append(args, "--work-size", o.WorkSize)
	}
	if o.MountTmp {
		args = append(args, "--mount-tmp")
	}
	if o.NestedVirt {
		args = append(args, "--nested-virt")
	}
	if o.LocalHead {
		args = append(args, "--local-head")
	}
	if o.Agent != "" {
		args = append(args, "--agent", o.Agent)
	}
	if o.PRApproval {
		args = append(args, "--pr-approval=true")
	} else {
		args = append(args, "--pr-approval=false")
	}
	if o.ToolsSet {
		if len(o.Tools) == 0 {
			args = append(args, "--tools=none")
		} else {
			args = append(args, "--tools="+strings.Join(o.Tools, ","))
		}
	}
	for _, t := range o.WithTools {
		args = append(args, "--with-tool", t)
	}
	for _, t := range o.WithoutTools {
		args = append(args, "--without-tool", t)
	}
	if o.Hub {
		args = append(args, "--hub")
	}
	if o.TermTheme != "" {
		args = append(args, "--term-theme", o.TermTheme)
	}
	return args
}

// superviseForkedChild は子の起動状態を待ち、結果に応じて親の終了方法を決める。
//   - ready: 子を切り離して親は成功で戻る (子はバックグラウンドで継続)
//   - stay:  子は端末の TUI を続けるので、親は子の終了まで待つ
//   - 状態を返さず終了: 起動失敗として非 0 のエラーを返す
//   - タイムアウト: 子を終了させてエラーを返す
func superviseForkedChild(cmd *exec.Cmd, pr *os.File, timeout time.Duration) error {
	status, err := awaitForkStatus(pr, timeout)
	switch {
	case err == nil && (status == forkStatusReady || strings.HasPrefix(status, forkStatusReady+" ")):
		if err := cmd.Process.Release(); err != nil {
			return fmt.Errorf("バックグラウンドの子プロセスを切り離せない: %w", err)
		}
		logf("バックグラウンドで起動した (端末から切り離した)")
		if u := strings.TrimSpace(strings.TrimPrefix(status, forkStatusReady)); u != "" {
			logf("hub のセッション画面: %s", u)
		}
		return nil
	case err == nil && status == forkStatusStay:
		return waitForkChildExit(cmd)
	case err == nil:
		terminateForkChild(cmd)
		return fmt.Errorf("子プロセスから不明な起動状態を受け取った")
	case errors.Is(err, errForkEndedBeforeStatus):
		return waitForkChildBeforeStatus(cmd)
	default:
		terminateForkChild(cmd)
		return err
	}
}

// awaitForkStatus は子からの 1 行 (ready / stay) を待つ。子が何も書かずに
// 終了したら errForkEndedBeforeStatus、時間切れなら errForkTimeout を返す。
func awaitForkStatus(r io.Reader, timeout time.Duration) (string, error) {
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		line, err := bufio.NewReader(r).ReadString('\n')
		ch <- result{line: strings.TrimSpace(line), err: err}
	}()
	var timerC <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timerC = timer.C
	}
	select {
	case res := <-ch:
		if res.line != "" && (res.err == nil || errors.Is(res.err, io.EOF)) {
			return res.line, nil
		}
		if res.err == nil || errors.Is(res.err, io.EOF) {
			return "", errForkEndedBeforeStatus
		}
		return "", fmt.Errorf("子プロセスからの応答を読めない: %w", res.err)
	case <-timerC:
		return "", errForkTimeout
	}
}

// waitForkChildExit は端末の TUI を続ける子の終了を待つ (透明なラッパー)。
func waitForkChildExit(cmd *exec.Cmd) error {
	err := cmd.Wait()
	if err == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() >= 0 {
		return fmt.Errorf("run が終了コード %d で終了した", exitErr.ExitCode())
	}
	return fmt.Errorf("run の終了を待てなかった: %w", err)
}

// waitForkChildBeforeStatus は起動状態を返さずに終了した子を回収し、起動失敗として返す。
func waitForkChildBeforeStatus(cmd *exec.Cmd) error {
	err := cmd.Wait()
	if err == nil {
		return errors.New("子プロセスが起動状態を返さずに終了した")
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() >= 0 {
		return fmt.Errorf("起動に失敗した (子プロセスが終了コード %d で終了)", exitErr.ExitCode())
	}
	return fmt.Errorf("起動に失敗した: %w", err)
}

// terminateForkChild は応答の無い子を終了させる。SIGTERM で終わらなければ SIGKILL。
func terminateForkChild(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
}

// notifyForkStay は登録できずフォークしないことを親へ伝える。子はそのまま
// 端末の TUI を続ける。
func notifyForkStay(ready *os.File) {
	if ready == nil {
		return
	}
	_, _ = ready.Write([]byte(forkStatusStay + "\n"))
	_ = ready.Close()
}

// detachForkedChild は起動に成功した子を端末から切り離す。新しいセッションへ
// 移り、標準入出力をログファイル (work/run.log) と /dev/null へ付け替えてから
// 親へ ready を返す。以降のログは run.log に残り、終了時にログ保存先へ写される。
// drainTerminalInput は端末入力に残っているバイト列を短時間だけ読み捨てる。
// OSC 11 の応答のように、問い合わせへの返答が切り離しの直後に届くと、親の
// 終了後に利用者のシェルへ漏れて文字の羅列のように見える。静かになるまで
// 最大で 1 秒ほど吸ってから切り離す。
func drainTerminalInput() {
	if !isTerminal(os.Stdin) {
		return
	}
	fd := int(os.Stdin.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return
	}
	defer func() { _ = term.Restore(fd, old) }()
	defer func() { _ = os.Stdin.SetReadDeadline(time.Time{}) }()
	buf := make([]byte, 256)
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if err := os.Stdin.SetReadDeadline(time.Now().Add(120 * time.Millisecond)); err != nil {
			return
		}
		if _, err := os.Stdin.Read(buf); err != nil {
			return // 期限切れ = 静かになった
		}
	}
}

func detachForkedChild(work string, ready *os.File, sessionURL string) error {
	drainTerminalInput()
	if err := detachStdioToLog(work, true); err != nil {
		return err
	}
	if ready != nil {
		line := forkStatusReady
		if sessionURL != "" {
			line += " " + sessionURL
		}
		_, _ = ready.Write([]byte(line + "\n"))
		_ = ready.Close()
	}
	return nil
}

// detachStdioToLog は標準入出力をログファイル (work/run.log) と /dev/null へ
// 付け替える。入力は /dev/null、出力とエラーは run.log へ向け、付け替え前の
// 標準エラーへ移行の案内を 1 行出し、付け替え後の run.log へも 1 行残す。
// setsid が真なら付け替えの前に新しいセッションへ移る (端末から起動した
// フォーク子用)。hub が起動した子は hub 側で Setsid 済みなので偽にする
// (セッションリーダーが再度 Setsid を呼ぶと失敗する)。
func detachStdioToLog(work string, setsid bool) error {
	logPath := filepath.Join(work, "run.log")
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("バックグラウンドのログを開けない: %w", err)
	}
	devnull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		_ = logFile.Close()
		return fmt.Errorf("%s を開けない: %w", os.DevNull, err)
	}
	logf("バックグラウンドへ移る (ログ: %s)", logPath)
	if setsid {
		if _, err := syscall.Setsid(); err != nil {
			_ = devnull.Close()
			_ = logFile.Close()
			return fmt.Errorf("端末から切り離せない: %w", err)
		}
	}
	for _, f := range []struct {
		dst int
		src *os.File
	}{
		{0, devnull},
		{1, logFile},
		{2, logFile},
	} {
		if err := syscall.Dup2(int(f.src.Fd()), f.dst); err != nil {
			_ = devnull.Close()
			_ = logFile.Close()
			return fmt.Errorf("標準入出力を切り離せない: %w", err)
		}
	}
	os.Stdin = devnull
	os.Stdout = logFile
	os.Stderr = logFile
	logf("バックグラウンドで実行中 (ログ: %s)", logPath)
	return nil
}
