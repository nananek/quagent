package hub

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestIsPaste(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want bool
	}{
		{"1 文字", []byte("a"), false},
		{"矢印キー", []byte("\x1b[A"), false},
		{"短い文字列", []byte("hello"), false},
		{"しきい値と同じ大きさ", bytes.Repeat([]byte("x"), pasteThreshold), true},
		{"ブラケットペースト", []byte("\x1b[200~hi\x1b[201~"), true},
	}
	for _, c := range cases {
		if got := isPaste(c.in); got != c.want {
			t.Errorf("%s: isPaste = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestWindowSizeCommand は共有ウィンドウを小さい方に合わせる設定を確かめる。
// largest だと実端末が web UI の大きさで描画されて見切れる。
func TestWindowSizeCommand(t *testing.T) {
	got := windowSizeCommand("quagent-x")
	want := "set-option -t 'quagent-x' window-size smallest"
	if got != want {
		t.Errorf("windowSizeCommand = %q, want %q", got, want)
	}
}

func TestDecodeControl(t *testing.T) {
	cases := map[string]string{
		"plain": "plain",
		// tmux は非可印バイトと \ を 3 桁八進でエスケープする。
		`A\033[31mR\033[0mB\007C\134D\015\012`: "A\x1b[31mR\x1b[0mB\x07C\\D\r\n",
		"jp=日本語":                               "jp=日本語",   // 高位バイトはエスケープされない
		`trail\03`:                             `trail\03`, // 3 桁未満はそのまま
		`bad\089`:                              `bad\089`,  // 八進でない桁はそのまま
		`end\`:                                 `end\`,
	}
	for in, want := range cases {
		if got := string(decodeControl([]byte(in))); got != want {
			t.Errorf("decodeControl(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseOutput(t *testing.T) {
	pane, data, ok := parseOutput(`%output %0 hi\033there`)
	if !ok || pane != "%0" || string(data) != "hi\x1bthere" {
		t.Fatalf("parseOutput: pane=%q data=%q ok=%v", pane, data, ok)
	}
	if _, _, ok := parseOutput("%begin 1 2 3"); ok {
		t.Error("begin 行を output として扱ってしまった")
	}
	if _, _, ok := parseOutput("%output %0"); ok {
		t.Error("データの無い行を有効として扱ってしまった")
	}
}

// isolateTmux は利用者の tmux サーバーに触れないよう、TMUX を空にして
// 専用の TMUX_TMPDIR を使う。TMUX が残っていると tmux は TMUX_TMPDIR を
// 無視し、利用中のサーバー (kill-server を含む) に接続してしまう。
func isolateTmux(t *testing.T) {
	t.Helper()
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("TMUX_TMPDIR", t.TempDir())
}

// TestControlClient は実物の tmux で control mode クライアントを検証する。
// tmux が無い環境ではスキップする。
func TestControlClient(t *testing.T) {
	if _, err := exec.LookPath(tmuxBinary); err != nil {
		t.Skip("tmux が無いのでスキップ")
	}
	isolateTmux(t)
	// TERM が無い環境 (CI など) でも tmux が動くようにしておく。
	if os.Getenv("TERM") == "" {
		t.Setenv("TERM", "xterm-256color")
	}
	session := "quagent-hubtest"

	if out, err := exec.Command(tmuxBinary, "new-session", "-d", "-s", session, "-x", "80", "-y", "24",
		"sh", "-c", `printf 'HELLO\033[31mRED\033[0m\n'; while read x; do printf 'GOT:%s\n' "$x"; done`).CombinedOutput(); err != nil {
		t.Fatalf("tmux new-session: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command(tmuxBinary, "kill-server").Run() })

	out := make(chan []byte, 64)
	cc, err := startControl(session, func(b []byte) {
		select {
		case out <- append([]byte(nil), b...):
		default:
		}
	})
	if err != nil {
		t.Fatalf("startControl: %v", err)
	}
	defer cc.Close()
	if cc.Pane() == "" {
		t.Fatal("ペインが取れていない")
	}

	// 実端末と web UI が同時に見るときは小さい方に合わせる (window-size smallest)。
	// largest だと実端末が web UI の大きさで描画されて見切れる。
	if out, err := exec.Command(tmuxBinary, "show-options", "-t", session, "window-size").CombinedOutput(); err != nil {
		t.Fatalf("show-options: %v: %s", err, out)
	} else if got := strings.TrimSpace(string(out)); got != "window-size smallest" {
		t.Errorf("window-size = %q, want %q", got, "window-size smallest")
	}

	// 初期画面には先に出た出力が残っている。ペインのシェルが動き出して最初の行を
	// 書くまでには数十ミリ秒かかるので、出るまで待ってから見る (待たずに取りに行くと
	// 空の画面を掴む)。
	screen := waitForCapture(t, cc, "HELLO", 5*time.Second)
	if !bytes.Contains(screen, []byte("\x1b[31m")) {
		t.Errorf("色のエスケープが保持されていない: %q", screen)
	}

	// 入力を送ると、ペインがその行を処理して出力する。
	if err := cc.Send([]byte("hi\n")); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if !waitForOutput(out, "GOT:hi", 5*time.Second) {
		t.Fatal("入力がペインに届いていない")
	}

	if err := cc.Resize(100, 30); err != nil {
		t.Fatalf("Resize: %v", err)
	}
}

// TestControlClientPaste は実物の tmux でバッファ経由の貼り付け (Paste) を検証する。
// send-keys のキー注入を経由せず、バイト列がそのままペインへ届くことを確かめる。
// tmux が無い環境ではスキップする。
func TestControlClientPaste(t *testing.T) {
	if _, err := exec.LookPath(tmuxBinary); err != nil {
		t.Skip("tmux が無いのでスキップ")
	}
	isolateTmux(t)
	if os.Getenv("TERM") == "" {
		t.Setenv("TERM", "xterm-256color")
	}
	session := "quagent-hubtest-paste"

	// 改行とブラケットペーストのマーカーを含むバイト列。ペインは生モードで同じ
	// 長さだけ読み、16 進で表示する (エコーや端末の解釈を挟まない)。
	payload := []byte("line1\nline2\n\x1b[200~貼り付け\x1b[201~")
	script := fmt.Sprintf("stty raw -echo; printf 'READY\\n'; head -c %d | od -An -tx1; sleep 3", len(payload))
	if out, err := exec.Command(tmuxBinary, "new-session", "-d", "-s", session, "-x", "80", "-y", "24",
		"sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("tmux new-session: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command(tmuxBinary, "kill-server").Run() })

	out := make(chan []byte, 256)
	cc, err := startControl(session, func(b []byte) {
		select {
		case out <- append([]byte(nil), b...):
		default:
		}
	})
	if err != nil {
		t.Fatalf("startControl: %v", err)
	}
	defer cc.Close()

	// ペインが生モードに入る (READY を出す) のを待ってから貼り付ける。起動直後に
	// 出るため、control client の接続が間に合えば sink に、遅ければ初期画面に現れる。
	screen, err := cc.Capture()
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	if !strings.Contains(string(screen), "READY") && !waitForOutput(out, "READY", 5*time.Second) {
		t.Fatal("ペインが READY にならない")
	}
	if err := cc.Paste(payload); err != nil {
		t.Fatalf("Paste: %v", err)
	}

	want := hex.EncodeToString(payload)
	deadline := time.After(5 * time.Second)
	var acc []byte
	for {
		select {
		case b := <-out:
			acc = append(acc, b...)
			if got := strings.Join(strings.Fields(string(acc)), ""); strings.Contains(got, want) {
				return
			}
		case <-deadline:
			got := strings.Join(strings.Fields(string(acc)), "")
			t.Fatalf("貼り付けたバイトが一致しない\n want: %s\n got:  %s", want, got)
		}
	}
}

// TestHasShortFlag は paste-buffer の -S 判定を確かめる。tmux 3.7 以降は usage の
// フラグ群に -S が入り、3.6 以前には無い。
func TestHasShortFlag(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		{"paste-buffer (pasteb) [-dprS] [-s separator] [-b buffer-name] [-t target-pane]", true},
		{"paste-buffer (pasteb) [-dp] [-s separator] [-b buffer-name] [-t target-pane]", false},
		{"paste-buffer (pasteb) [separator S]", false}, // フラグ群でない括弧は見ない
		{"", false},
	}
	for _, c := range cases {
		if got := hasShortFlag(c.line, 'S'); got != c.want {
			t.Errorf("hasShortFlag(%q) = %v, want %v", c.line, got, c.want)
		}
	}
}

// waitForCapture はペインの初期画面に want が現れるまで Capture を繰り返し、
// 現れた画面を返す。control mode の attach 直後はペイン側のシェルがまだ最初の
// 行を書いていないことがあり、その時点の capture-pane は空になる。
func waitForCapture(t *testing.T, cc *controlClient, want string, d time.Duration) []byte {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		screen, err := cc.Capture()
		if err != nil {
			t.Fatalf("Capture: %v", err)
		}
		if strings.Contains(string(screen), want) {
			return screen
		}
		if time.Now().After(deadline) {
			t.Fatalf("初期画面に %s が現れない: %q", want, screen)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForOutput(ch <-chan []byte, want string, d time.Duration) bool {
	deadline := time.After(d)
	var acc []byte
	for {
		select {
		case b := <-ch:
			acc = append(acc, b...)
			if strings.Contains(string(acc), want) {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

func TestParseTerminalModes(t *testing.T) {
	m := parseTerminalModes("1|1|1|0|0|1|1|0|0|0|1|0|5|6")
	if !m.alternate || !m.mouseAny || !m.mouseStandard || m.mouseButton ||
		m.mouseUTF8 || !m.mouseSGR || !m.bracketPaste || !m.bracketPasteKnown || m.cursorVisible ||
		m.keypadCursor || m.keypad || !m.wrap || m.insert ||
		!m.hasCursor || m.cursorX != 5 || m.cursorY != 6 {
		t.Fatalf("parseTerminalModes = %+v", m)
	}
	// bracket_paste_flag を持たない tmux では空になる。
	if old := parseTerminalModes("1|1|1|0|0|1||1"); old.bracketPaste || old.bracketPasteKnown {
		t.Fatalf("bracket_paste_flag が無いときの parseTerminalModes = %+v", old)
	}
}

func TestTerminalInitSequence(t *testing.T) {
	m := terminalModes{
		alternate: true, mouseAny: true, mouseStandard: true, mouseSGR: true,
		bracketPaste: true, bracketPasteKnown: true, cursorVisible: false, wrap: true,
		cursorX: 2, cursorY: 3, hasCursor: true,
	}
	got := string(terminalInitSequence(m, []string{"line1", "line2"}))
	for _, want := range []string{
		"\x1b[?1049h", "\x1b[?1000h", "\x1b[?1006h", "\x1b[?2004h",
		"\x1b[0m\x1b[2J\x1b[H", "line1\r\nline2", "\x1b[4;3H", "\x1b[?25l",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("初期化シーケンスに %q が無い: %q", want, got)
		}
	}
	if strings.Contains(got, "\x1b[?1002h") || strings.Contains(got, "\x1b[?1003h") {
		t.Errorf("押下モード以外を有効にしている: %q", got)
	}
	// bracket_paste_flag が無い tmux では状態が分からないので触らない。
	legacy := parseTerminalModes("1|1|1|0|0|1||1")
	legacyGot := string(terminalInitSequence(legacy, nil))
	if strings.Contains(legacyGot, "\x1b[?2004") {
		t.Errorf("bracket_paste_flag が無いのに ?2004 を送っている: %q", legacyGot)
	}
}

// TestCaptureWithSeqSyncsModes は起動後に有効になったマウス・ブラケット
// ペースト・代替画面を、後から繋いだ端末向けのスナップショットにも入れる
// ことを実物の tmux で確かめる。
func TestCaptureWithSeqSyncsModes(t *testing.T) {
	if _, err := exec.LookPath(tmuxBinary); err != nil {
		t.Skip("tmux が無いのでスキップ")
	}
	isolateTmux(t)
	if os.Getenv("TERM") == "" {
		t.Setenv("TERM", "xterm-256color")
	}
	session := "quagent-hubmodes"
	script := `sleep 0.3; printf '\033[?1000h\033[?1006h\033[?2004h\033[?1049hMOUSE_READY\r\n'; sleep 5`
	if out, err := exec.Command(tmuxBinary, "new-session", "-d", "-s", session, "-x", "80", "-y", "24",
		"sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("tmux new-session: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command(tmuxBinary, "kill-server").Run() })
	// bracket_paste_flag を持たない tmux では空になるため、その環境では
	// ブラケットペーストの状態を申告できず、その項目だけ判定から外す。
	supportsBracketPaste := false
	if out, err := exec.Command(tmuxBinary, "display-message", "-p", "-t", session,
		"#{bracket_paste_flag}").Output(); err == nil {
		v := strings.TrimSpace(string(out))
		supportsBracketPaste = v == "0" || v == "1"
	}

	out := make(chan []byte, 64)
	cc, err := startControl(session, func(b []byte) {
		select {
		case out <- append([]byte(nil), b...):
		default:
		}
	})
	if err != nil {
		t.Fatalf("startControl: %v", err)
	}
	defer cc.Close()

	select {
	case <-out:
	case <-time.After(5 * time.Second):
		t.Fatal("起動後の出力が control mode に流れない")
	}
	screen, snapSeq, err := cc.CaptureWithSeq()
	if err != nil {
		t.Fatalf("CaptureWithSeq: %v", err)
	}
	if snapSeq == 0 {
		t.Error("スナップショットに反映済みの出力番号が無い")
	}
	got := string(screen)
	wants := []string{"\x1b[?1000h", "\x1b[?1006h", "\x1b[?1049h", "MOUSE_READY"}
	if supportsBracketPaste {
		wants = append(wants, "\x1b[?2004h")
	} else if strings.Contains(got, "\x1b[?2004l") {
		t.Errorf("bracket_paste_flag が無い tmux で ?2004l を送っている: %q", got)
	}
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("スナップショットに %q が無い: %q", want, got)
		}
	}
}
