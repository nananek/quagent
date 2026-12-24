package hub

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nananek/quagent/internal/randutil"
)

// tmuxBinary は control mode に使う tmux。テストで差し替える。
var tmuxBinary = "tmux"

// controlClient は tmux control mode (tmux -C) でエージェントのペインを中継する。
//
//	%output %<pane> <data>        出力 (data は非可印バイトと \ を \ooo でエスケープ)
//	%begin <ts> <num> <flags> … %end   コマンドの返答
//	%exit                         tmux 側が終了
//
// 入力は send-keys -t <pane> -H <hex...> で生バイトのまま送り、リサイズは
// refresh-client -C で伝える。
type controlClient struct {
	session string
	pane    string

	cmd   *exec.Cmd
	stdin io.WriteCloser

	sink func([]byte)

	cmdMu   sync.Mutex // コマンドは 1 つずつ流す
	replies chan controlReply

	// outSeq は read ゴルーチンだけが触る、sink へ渡した出力の通し番号。
	// 応答ブロックにもこの時点の番号を付けて、画面スナップショットに
	// 取り込まれた出力とそれ以降の出力を区別できるようにする。
	outSeq uint64

	pasteOnce sync.Once
	pasteRaw  bool // paste-buffer が -S を受け付けるか

	captureOnce sync.Once
	capturePad  bool // capture-pane が -N (末尾の空白を保つ) を受け付けるか

	closeOnce sync.Once
	done      chan struct{}
	waitErr   error
}

// errControlClosed は control client が終了しているときのエラー。
var errControlClosed = errors.New("tmux の control client が終了している")

// controlReply は tmux コマンドの返答ブロックと、その返答を読んだ時点の
// sink 出力番号。
type controlReply struct {
	lines []string
	seq   uint64
}

// startControl は session に control mode で接続し、エージェントのペイン (index 0) を
// 特定する。sink はペインの出力を順に受け取る (nil なら捨てる)。
func startControl(session string, sink func([]byte)) (*controlClient, error) {
	c := &controlClient{
		session: session,
		sink:    sink,
		replies: make(chan controlReply, 16),
		done:    make(chan struct{}),
	}
	cmd := exec.Command(tmuxBinary, "-C", "attach-session", "-t", session)
	// control mode は端末 (tty) を必要としない。stdout/stderr はパイプで読む。
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("tmux を起動できない: %w", err)
	}
	c.cmd, c.stdin = cmd, in
	go c.read(out)
	go func() {
		c.waitErr = cmd.Wait()
		close(c.done)
	}()

	if err := c.resolvePane(); err != nil {
		c.Close()
		return nil, err
	}
	// 共有ウィンドウの大きさを「複数のクライアントのうち小さい方」に合わせる。
	_ = c.fire(windowSizeCommand(c.session))
	return c, nil
}

// windowSizeCommand は共有ウィンドウの大きさを「複数のクライアントのうち小さい方」
// に合わせる設定を組み立てる。tmux の既定は latest で、最後にサイズを変えたクライアント
// (web UI) が共有ウィンドウを決めてしまい、実端末の表示がその大きさで描画されて見切れる。
func windowSizeCommand(session string) string {
	return fmt.Sprintf("set-option -t %s window-size smallest", quote(session))
}

// resolvePane はペイン index 0 (エージェント) の pane id を調べる。
func (c *controlClient) resolvePane() error {
	lines, err := c.run(fmt.Sprintf("list-panes -t %s -F '#{pane_index} #{pane_id}'", quote(c.session)))
	if err != nil {
		return err
	}
	for _, ln := range lines {
		f := strings.Fields(ln)
		if len(f) == 2 && f[0] == "0" {
			c.pane = f[1]
			return nil
		}
	}
	return fmt.Errorf("エージェントのペイン (index 0) が見つからない")
}

// Pane はエージェントの pane id (例 "%0") を返す。
func (c *controlClient) Pane() string { return c.pane }

// Done は tmux 側が終了したときに閉じる。
func (c *controlClient) Done() <-chan struct{} { return c.done }

// read は control mode の行を読み、出力とコマンドの返答を振り分ける。
func (c *controlClient) read(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	var block []string
	inBlock := false
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "%output "):
			pane, data, ok := parseOutput(line)
			if ok && pane == c.pane && c.sink != nil && len(data) > 0 {
				c.outSeq++
				c.sink(data)
			}
		case strings.HasPrefix(line, "%begin "):
			inBlock, block = true, block[:0]
		case strings.HasPrefix(line, "%end "), strings.HasPrefix(line, "%error"):
			if inBlock {
				c.pushReply(block, c.outSeq)
				inBlock = false
			}
		case strings.HasPrefix(line, "%exit"):
			return
		default:
			if inBlock {
				block = append(block, line)
			}
			// それ以外の %通知 (layout-change など) は使わない。
		}
	}
}

// pushReply は返答ブロックを送る。受信側が詰まっていれば捨てる (出力の処理を止めない)。
func (c *controlClient) pushReply(block []string, seq uint64) {
	cp := append([]string(nil), block...)
	select {
	case c.replies <- controlReply{lines: cp, seq: seq}:
	default:
	}
}

// run は cmd を実行し、その返答行を返す。標識 (marker) を付けて他の返答と区別する。
func (c *controlClient) run(cmd string) ([]string, error) {
	lines, _, err := c.runWithSeq(cmd)
	return lines, err
}

// runWithSeq は run と同じだが、返答を読んだ時点の sink 出力番号も返す。
// その番号以下の出力は返答より前に sink へ渡されており、コマンドの結果
// (画面スナップショットなど) に反映済みとみなせる。
func (c *controlClient) runWithSeq(cmd string) ([]string, uint64, error) {
	c.cmdMu.Lock()
	defer c.cmdMu.Unlock()
	select {
	case <-c.done:
		return nil, 0, errControlClosed
	default:
	}
	// 前のコマンドの残りの返答を捨てる。
	drain(c.replies)
	marker := "quagent-reply-" + randutil.RandomHex(8)
	full := cmd + " ; display-message -p '" + marker + "'"
	if _, err := io.WriteString(c.stdin, full+"\n"); err != nil {
		return nil, 0, err
	}
	var out []string
	t := time.NewTimer(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return nil, 0, errControlClosed
		case <-t.C:
			return nil, 0, fmt.Errorf("tmux の応答が無い: %s", cmd)
		case reply := <-c.replies:
			if containsLine(reply.lines, marker) {
				return out, reply.seq, nil
			}
			out = append(out, reply.lines...)
		}
	}
}

// fire は返答を待たないコマンドを送る。
func (c *controlClient) fire(cmd string) error {
	c.cmdMu.Lock()
	defer c.cmdMu.Unlock()
	select {
	case <-c.done:
		return errControlClosed
	default:
	}
	_, err := io.WriteString(c.stdin, cmd+"\n")
	return err
}

// maxKeysPerSend は 1 回の send-keys で送るバイト数の上限。
const maxKeysPerSend = 512

// pasteThreshold は send-keys ではなく tmux のバッファ経由 (Paste) に切り替える
// 入力の大きさ。キーストローク (数バイト) は send-keys のままにする。
const pasteThreshold = 256

// bracketedPasteStart は xterm.js が貼り付けに付けるブラケットペーストの開始
// マーカー (ESC [ 2 0 0 ~)。
const bracketedPasteStart = "\x1b[200~"

// isPaste はブラウザからの入力を貼り付けとみなすかを返す。xterm.js は貼り付けを
// 1 回の onData で送るので、大きさかブラケットペーストのマーカーで判別できる。
func isPaste(data []byte) bool {
	return len(data) >= pasteThreshold || bytes.Contains(data, []byte(bracketedPasteStart))
}

// Send はブラウザからの入力を生バイトのままペインへ送る。キーストローク向け。
func (c *controlClient) Send(data []byte) error {
	for off := 0; off < len(data); off += maxKeysPerSend {
		chunk := data[off:min(off+maxKeysPerSend, len(data))]
		hexes := make([]string, 0, len(chunk))
		for _, b := range chunk {
			hexes = append(hexes, hex.EncodeToString([]byte{b}))
		}
		if err := c.fire(fmt.Sprintf("send-keys -t %s -H %s", c.pane, strings.Join(hexes, " "))); err != nil {
			return err
		}
	}
	return nil
}

// Paste はまとまった入力を tmux のバッファ経由でペインへ一括して送る。
//
// send-keys は 512 バイトごとに 1 コマンドを流し、その各バイトをキー入力として
// 1 つずつ注入するため、長い貼り付けほど遅くなる (実測で paste-buffer の 2〜5 倍)。
// paste-buffer はバッファの中身をまとめてペインへ書くため、貼り付けをそのまま速く
// 流せる。ブラウザが付けたブラケットペーストのマーカーはそのまま通し、tmux 側では
// 付け直さない (-p なし)。
func (c *controlClient) Paste(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	// tmux はファイルからしかバッファへ読み込めない (control mode の stdin は
	// コマンド列に使う)。0600 の一時ファイルに書いて load-buffer に読ませる。
	f, err := os.CreateTemp("", "quagent-paste-*")
	if err != nil {
		return err
	}
	path := f.Name()
	defer os.Remove(path)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	name := "quagent-paste-" + randutil.RandomHex(8)
	// load-buffer / paste-buffer は成功時に何も出力しない。返答が空でなければ
	// tmux のエラーなので、その内容をエラーとして返す。
	if out, err := c.run(fmt.Sprintf("load-buffer -b %s %s", quote(name), quote(path))); err != nil {
		return err
	} else if len(out) > 0 {
		return fmt.Errorf("load-buffer に失敗した: %s", strings.Join(out, "; "))
	}
	// -r で改行をそのまま渡し、-d で使い終わったバッファを消す。-S は tmux 3.7
	// 以降の vis(3) 経由の変換 (ESC が "^[" になる) を止めるために付ける。
	out, err := c.run(fmt.Sprintf("paste-buffer -d -r%s -b %s -t %s", c.pasteRawFlag(), quote(name), quote(c.pane)))
	if err != nil || len(out) > 0 {
		// 失敗するとバッファが残るので消しておく。
		_, _ = c.run(fmt.Sprintf("delete-buffer -b %s", quote(name)))
	}
	if err != nil {
		return err
	}
	if len(out) > 0 {
		return fmt.Errorf("paste-buffer に失敗した: %s", strings.Join(out, "; "))
	}
	return nil
}

// pasteRawFlag は paste-buffer に付ける -S の有無を返す。tmux 3.7 以降は
// 貼り付けたバッファを vis(3) に通すため、ESC などの制御文字が "^[" に置き換わり、
// ブラケットペーストのマーカー (ESC[200~) も壊れる。-S でその変換を止める。
// 3.7 より前の tmux は変換自体を行わないので、フラグの有無だけを見て決める。
func (c *controlClient) pasteRawFlag() string {
	c.pasteOnce.Do(func() {
		lines, err := c.run("list-commands paste-buffer")
		if err != nil {
			return
		}
		for _, ln := range lines {
			if hasShortFlag(ln, 'S') {
				c.pasteRaw = true
				return
			}
		}
	})
	if c.pasteRaw {
		return " -S"
	}
	return ""
}

// hasShortFlag は tmux の usage 行 ("paste-buffer (pasteb) [-dprS] …") の
// フラグ群に want が含まれるかを返す。
func hasShortFlag(line string, want byte) bool {
	for {
		i := strings.IndexByte(line, '[')
		if i < 0 {
			return false
		}
		line = line[i+1:]
		j := strings.IndexByte(line, ']')
		if j < 0 {
			return false
		}
		group := line[:j]
		if strings.HasPrefix(group, "-") && strings.IndexByte(group[1:], want) >= 0 {
			return true
		}
		line = line[j+1:]
	}
}

// Resize は control クライアントのサイズを伝える (バリデーション付き)。
func (c *controlClient) Resize(cols, rows int) error {
	if cols <= 0 || rows <= 0 {
		return nil
	}
	if cols > maxTermSize {
		cols = maxTermSize
	}
	if rows > maxTermSize {
		rows = maxTermSize
	}
	return c.fire(fmt.Sprintf("refresh-client -C %dx%d", cols, rows))
}

// termStatePrefix はペインの端末モードを画面と一緒に取り出すときの目印。
const termStatePrefix = "QUAGENT_TERM_STATE|"

// termStateFormat は tmux の表示フォーマット。順番は parseTerminalModes と揃える。
const termStateFormat = termStatePrefix +
	"#{alternate_on}|#{mouse_any_flag}|#{mouse_standard_flag}|#{mouse_button_flag}|" +
	"#{mouse_utf8_flag}|#{mouse_sgr_flag}|#{bracket_paste_flag}|#{cursor_flag}|" +
	"#{keypad_cursor_flag}|#{keypad_flag}|#{wrap_flag}|#{insert_flag}|#{cursor_x}|#{cursor_y}"

// terminalModes はペインが現在有効にしている端末モード。再接続したブラウザの
// xterm.js にも同じモードを入れ直す (マウスやブラケットペースト、代替画面が
// 起動時の出力にしか含まれないと、後から繋いだ端末で効かなくなる)。
type terminalModes struct {
	alternate         bool
	mouseAny          bool
	mouseStandard     bool
	mouseButton       bool
	mouseUTF8         bool
	mouseSGR          bool
	bracketPaste      bool
	bracketPasteKnown bool
	cursorVisible     bool
	keypadCursor      bool
	keypad            bool
	wrap              bool
	insert            bool
	cursorX           int
	cursorY           int
	hasCursor         bool
}

func parseTerminalModes(s string) terminalModes {
	fields := strings.Split(s, "|")
	raw := func(i int) string {
		if i >= len(fields) {
			return ""
		}
		return strings.TrimSpace(fields[i])
	}
	num := func(i int) int {
		n, _ := strconv.Atoi(raw(i))
		return n
	}
	m := terminalModes{
		alternate:         num(0) != 0,
		mouseAny:          num(1) != 0,
		mouseStandard:     num(2) != 0,
		mouseButton:       num(3) != 0,
		mouseUTF8:         num(4) != 0,
		mouseSGR:          num(5) != 0,
		bracketPaste:      num(6) != 0,
		bracketPasteKnown: raw(6) != "",
		cursorVisible:     num(7) != 0,
		keypadCursor:      num(8) != 0,
		keypad:            num(9) != 0,
		wrap:              num(10) != 0,
		insert:            num(11) != 0,
		cursorX:           num(12),
		cursorY:           num(13),
		hasCursor:         len(fields) >= 14,
	}
	return m
}

// terminalInitSequence は画面スナップショットの前に、xterm.js へ現在の端末
// モードを反映して画面をクリアし、内容を描いたあとにカーソルを実際の位置へ
// 置くバイト列を返す。
func terminalInitSequence(m terminalModes, lines []string) []byte {
	var b bytes.Buffer
	if m.alternate {
		b.WriteString("\x1b[?1049h")
	} else {
		b.WriteString("\x1b[?1049l")
	}
	// いったん既定へ戻してから、tmux が把握しているモードだけを有効にする。
	b.WriteString("\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1005l\x1b[?1006l\x1b[?1015l\x1b[?1004l")
	if m.bracketPasteKnown {
		b.WriteString("\x1b[?2004l")
	}
	b.WriteString("\x1b[?25h\x1b[?1l\x1b>\x1b[?7h\x1b[4l\x1b[r")
	if m.mouseAny {
		switch {
		case m.mouseButton:
			b.WriteString("\x1b[?1002h")
		case m.mouseStandard:
			b.WriteString("\x1b[?1000h")
		default:
			b.WriteString("\x1b[?1003h")
		}
		if m.mouseUTF8 {
			b.WriteString("\x1b[?1005h")
		}
		if m.mouseSGR {
			b.WriteString("\x1b[?1006h")
		}
	}
	if m.bracketPaste {
		b.WriteString("\x1b[?2004h")
	}
	if m.keypadCursor {
		b.WriteString("\x1b[?1h")
	}
	if m.keypad {
		b.WriteString("\x1b=")
	}
	if m.wrap {
		b.WriteString("\x1b[?7h")
	}
	if m.insert {
		b.WriteString("\x1b[4h")
	}
	b.WriteString("\x1b[0m\x1b[2J\x1b[H")
	for i, ln := range lines {
		if i > 0 {
			b.WriteString("\r\n")
		}
		b.WriteString(ln)
	}
	if m.hasCursor {
		fmt.Fprintf(&b, "\x1b[%d;%dH", max(1, m.cursorY+1), max(1, m.cursorX+1))
	}
	if m.cursorVisible {
		b.WriteString("\x1b[?25h")
	} else {
		b.WriteString("\x1b[?25l")
	}
	return b.Bytes()
}

// captureTrailingFlag は capture-pane に付ける -N (末尾の空白も取り出す) の
// 有無を返す。TUI が背景色で画面を埋めているとき、末尾の空白を落とすと
// 右端の背景が欠ける。対応しない tmux では付けない。
func (c *controlClient) captureTrailingFlag() string {
	c.captureOnce.Do(func() {
		lines, err := c.run("list-commands capture-pane")
		if err != nil {
			return
		}
		for _, ln := range lines {
			if hasShortFlag(ln, 'N') {
				c.capturePad = true
				return
			}
		}
	})
	if c.capturePad {
		return " -N"
	}
	return ""
}

// CaptureWithSeq はペインの現在の画面と端末モードを取り出し、その結果に
// 反映済みの出力番号を返す。ブラウザが繋いだ直後の初期表示に使う。
func (c *controlClient) CaptureWithSeq() ([]byte, uint64, error) {
	cmd := fmt.Sprintf("capture-pane -p -e%s -t %s ; display-message -p -t %s %s",
		c.captureTrailingFlag(), quote(c.pane), quote(c.pane), quote(termStateFormat))
	lines, seq, err := c.runWithSeq(cmd)
	if err != nil {
		return nil, 0, err
	}
	modes := terminalModes{cursorVisible: true, wrap: true}
	screen := lines
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(lines[i], termStatePrefix) {
			modes = parseTerminalModes(strings.TrimPrefix(lines[i], termStatePrefix))
			screen = lines[:i]
			break
		}
	}
	return terminalInitSequence(modes, screen), seq, nil
}

// Capture はペインの現在の画面を (色付きで、端末モードも反映して) 取り出す。
func (c *controlClient) Capture() ([]byte, error) {
	b, _, err := c.CaptureWithSeq()
	return b, err
}

// Close は control client を終了する。
func (c *controlClient) Close() {
	c.closeOnce.Do(func() {
		if c.stdin != nil {
			_ = c.stdin.Close()
		}
		select {
		case <-c.done:
		case <-time.After(2 * time.Second):
			if c.cmd != nil && c.cmd.Process != nil {
				_ = c.cmd.Process.Kill()
			}
		}
	})
}

// parseOutput は "%output %<pane-id> <data>" を分解し、data のエスケープを戻す。
func parseOutput(line string) (pane string, data []byte, ok bool) {
	rest, found := strings.CutPrefix(line, "%output ")
	if !found {
		return "", nil, false
	}
	i := strings.IndexByte(rest, ' ')
	if i < 0 {
		return "", nil, false
	}
	return rest[:i], decodeControl([]byte(rest[i+1:])), true
}

// decodeControl は tmux control mode のエスケープ (\ooo の 3 桁八進) を戻す。
// UTF-8 などの高位バイトはエスケープされないため、そのまま通す。
func decodeControl(s []byte) []byte {
	if bytes.IndexByte(s, '\\') < 0 {
		return s
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			a, b, c := s[i+1], s[i+2], s[i+3]
			if isOctal(a) && isOctal(b) && isOctal(c) {
				out = append(out, (a-'0')<<6|(b-'0')<<3|(c-'0'))
				i += 3
				continue
			}
		}
		out = append(out, s[i])
	}
	return out
}

func isOctal(b byte) bool { return b >= '0' && b <= '7' }

func containsLine(lines []string, want string) bool {
	for _, l := range lines {
		if l == want {
			return true
		}
	}
	return false
}

func drain[T any](ch chan T) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// quote は tmux のコマンド引数として安全なよう単一引用符で囲む。
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}
