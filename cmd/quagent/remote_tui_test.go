package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/nananek/quagent/internal/remote"
)

func testRemoteInfo() remote.Info {
	return remote.Info{
		Hostname:   "quagent-test",
		DNSName:    "test.tail.ts.net",
		IPs:        []string{"100.64.0.10", "fd7a:115c:a1e0::1"},
		SSHUser:    "agent",
		SSHCommand: "ssh agent@test.tail.ts.net",
		SSHPort:    22,
	}
}

func makeRemoteHistory(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "1700000000\tcmd-%03d", i)
	}
	return b.String()
}

func newRemoteTUITestModel(t *testing.T, width, height int, info remote.Info, repos []string, raw string) remoteStatusModel {
	t.Helper()
	setRemoteColorEnv(t, true)
	m := newRemoteStatusModel(t.TempDir())
	newM, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	m = newM.(remoteStatusModel)
	newM, _ = m.Update(remoteStatusMsg{snap: remoteStatusSnapshot{
		info: info, repos: repos, historyRaw: raw,
	}})
	return newM.(remoteStatusModel)
}

func newRemoteTUITestModelSnapshot(t *testing.T, width, height int, snap remoteStatusSnapshot) remoteStatusModel {
	t.Helper()
	setRemoteColorEnv(t, true)
	m := newRemoteStatusModel(t.TempDir())
	newM, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	m = newM.(remoteStatusModel)
	newM, _ = m.Update(remoteStatusMsg{snap: snap})
	return newM.(remoteStatusModel)
}

func keyRunes(s string) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

func viewHeader(t *testing.T, m remoteStatusModel) (string, []string) {
	t.Helper()
	v := m.View()
	lines := strings.Split(v, "\n")
	l := m.layout()
	if l.viewportY > len(lines) {
		t.Fatalf("viewportY = %d, View の行数 = %d", l.viewportY, len(lines))
	}
	return v, lines[:l.viewportY]
}

func TestRemoteConnectionText(t *testing.T) {
	info := testRemoteInfo()
	got := remoteConnectionText(info, []string{"/srv/repos/foo", "/srv/repos/bar"})
	want := strings.Join([]string{
		"node: quagent-test",
		"dns: test.tail.ts.net",
		"ip: 100.64.0.10, fd7a:115c:a1e0::1",
		"ssh: ssh agent@test.tail.ts.net",
		"repo: /srv/repos/foo",
		"repo: /srv/repos/bar",
	}, "\n")
	if got != want {
		t.Errorf("remoteConnectionText = %q, want %q", got, want)
	}

	minimal := remote.Info{Hostname: "quagent-test", SSHCommand: "ssh agent@quagent-test"}
	got = remoteConnectionText(minimal, nil)
	want = "node: quagent-test\nssh: ssh agent@quagent-test"
	if got != want {
		t.Errorf("最小構成の remoteConnectionText = %q, want %q", got, want)
	}

	empty := remoteConnectionText(remote.Info{}, nil)
	if empty != "" {
		t.Errorf("空の remoteConnectionText = %q, want 空", empty)
	}
}

func TestWriteOSC52(t *testing.T) {
	var buf bytes.Buffer
	text := "node: quagent-test\nssh: ssh agent@quagent-test"
	if err := writeOSC52(&buf, text); err != nil {
		t.Fatal(err)
	}
	want := "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(text)) + "\x07"
	if buf.String() != want {
		t.Errorf("OSC 52 = %q, want %q", buf.String(), want)
	}
}

func TestRemoteHistoryCommandLimit(t *testing.T) {
	cmd := remoteHistoryCommand(remoteHistoryFetch)
	if !strings.Contains(cmd, "tail -n 200") {
		t.Errorf("TUI の履歴取得コマンドが 200 行でない: %q", cmd)
	}
	if remoteHistoryDisplay != 20 {
		t.Errorf("素の表示の履歴行数 = %d, want 20", remoteHistoryDisplay)
	}
}

func TestRemoteStatusTUIButtonClickCopies(t *testing.T) {
	info := testRemoteInfo()
	repos := []string{"/srv/repos/foo", "/srv/repos/bar"}
	m := newRemoteTUITestModel(t, 80, 24, info, repos, makeRemoteHistory(5))

	var copied []string
	m.copier = func(s string) error {
		copied = append(copied, s)
		return nil
	}

	l := m.layout()
	infoX := (0 + l.button1End) / 2
	sshX := (l.button2From + l.button2End) / 2
	infoY, sshY := l.buttonY, l.buttonY

	// 押して同じボタンの上で離すとコピーされる。
	newM, _ := m.Update(tea.MouseMsg{X: infoX, Y: infoY, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	m = newM.(remoteStatusModel)
	newM, _ = m.Update(tea.MouseMsg{X: infoX, Y: infoY, Action: tea.MouseActionRelease})
	m = newM.(remoteStatusModel)
	if len(copied) != 1 || copied[0] != remoteConnectionText(info, repos) {
		t.Fatalf("接続情報のコピー = %q", copied)
	}
	if !strings.Contains(m.View(), "コピーしました") {
		t.Errorf("コピー後の表示に「コピーしました」が無い:\n%s", m.View())
	}
	if strings.Contains(copied[0], "cmd-") {
		t.Errorf("履歴文字列がクリップボードへ入っている: %q", copied[0])
	}

	// 時間経過の通知で消える。
	newM, _ = m.Update(remoteNoticeExpiredMsg{seq: m.noticeSeq})
	m = newM.(remoteStatusModel)
	if strings.Contains(m.View(), "コピーしました") {
		t.Errorf("通知が時間経過で消えない:\n%s", m.View())
	}

	// SSH コマンドのボタン。
	newM, _ = m.Update(tea.MouseMsg{X: sshX, Y: sshY, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	m = newM.(remoteStatusModel)
	newM, _ = m.Update(tea.MouseMsg{X: sshX, Y: sshY, Action: tea.MouseActionRelease})
	m = newM.(remoteStatusModel)
	if len(copied) != 2 || copied[1] != info.SSHCommand {
		t.Fatalf("SSH コマンドのコピー = %q", copied)
	}

	// 別のボタンで離した場合はコピーしない。
	newM, _ = m.Update(tea.MouseMsg{X: infoX, Y: infoY, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	m = newM.(remoteStatusModel)
	newM, _ = m.Update(tea.MouseMsg{X: sshX, Y: sshY, Action: tea.MouseActionRelease})
	m = newM.(remoteStatusModel)
	if len(copied) != 2 {
		t.Errorf("別のボタンで離してもコピーされた: %q", copied)
	}

	// 押していない場所で離してもコピーしない。
	newM, _ = m.Update(tea.MouseMsg{X: infoX, Y: infoY, Action: tea.MouseActionRelease})
	m = newM.(remoteStatusModel)
	if len(copied) != 2 {
		t.Errorf("押していないのにコピーされた: %q", copied)
	}

	// キーボードの c / s でもコピーできる。
	newM, _ = m.Update(keyRunes("c"))
	m = newM.(remoteStatusModel)
	if len(copied) != 3 || copied[2] != remoteConnectionText(info, repos) {
		t.Errorf("c キーのコピー = %q", copied)
	}
	newM, _ = m.Update(keyRunes("s"))
	m = newM.(remoteStatusModel)
	if len(copied) != 4 || copied[3] != info.SSHCommand {
		t.Errorf("s キーのコピー = %q", copied)
	}

	// q では終了しない。Ctrl+C では従来どおり終了する。
	_, cmd := m.Update(keyRunes("q"))
	if cmd != nil {
		if _, isQuit := cmd().(tea.QuitMsg); isQuit {
			t.Errorf("q で終了してしまう")
		}
	}
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if cmd == nil {
		t.Fatalf("Ctrl+C で終了コマンドが返らない")
	}
	if _, isQuit := cmd().(tea.QuitMsg); !isQuit {
		t.Errorf("Ctrl+C が終了コマンドを返さない")
	}
}

func TestRemoteStatusTUIHover(t *testing.T) {
	m := newRemoteTUITestModel(t, 80, 24, testRemoteInfo(), nil, makeRemoteHistory(3))
	before := m.View()
	hoverInfo := remoteStyle(true, remoteANSIBoldUnderline, remoteCopyBtnInfo)
	hoverSSH := remoteStyle(true, remoteANSIBoldUnderline, remoteCopyBtnSSH)
	if strings.Contains(before, hoverInfo) || strings.Contains(before, hoverSSH) {
		t.Fatalf("ホバー前なのに下線が付いている:\n%s", before)
	}

	l := m.layout()
	infoX := (0 + l.button1End) / 2
	sshX := (l.button2From + l.button2End) / 2

	newM, _ := m.Update(tea.MouseMsg{X: infoX, Y: l.buttonY, Action: tea.MouseActionMotion})
	m = newM.(remoteStatusModel)
	after := m.View()
	if !strings.Contains(after, hoverInfo) {
		t.Errorf("接続情報ボタンのホバー表示が無い:\n%s", after)
	}
	if strings.Contains(after, hoverSSH) {
		t.Errorf("SSH ボタンまでホバー表示になっている")
	}
	if after == before {
		t.Errorf("ホバーで表示が変わらない")
	}

	newM, _ = m.Update(tea.MouseMsg{X: sshX, Y: l.buttonY, Action: tea.MouseActionMotion})
	m = newM.(remoteStatusModel)
	after = m.View()
	if !strings.Contains(after, hoverSSH) {
		t.Errorf("SSH ボタンのホバー表示が無い:\n%s", after)
	}
	if strings.Contains(after, hoverInfo) {
		t.Errorf("接続情報ボタンのホバー表示が残っている")
	}
}

func TestRemoteStatusTUIScrollKeepsHeaderFixed(t *testing.T) {
	m := newRemoteTUITestModel(t, 80, 12, testRemoteInfo(), []string{"/srv/repos/foo"}, makeRemoteHistory(100))
	if m.historyVP.Height < 2 {
		t.Fatalf("viewport height = %d, want >= 2", m.historyVP.Height)
	}
	_, header := viewHeader(t, m)
	if !strings.Contains(m.View(), "cmd-099") {
		t.Fatalf("初期表示が最新の履歴ではない:\n%s", m.View())
	}
	bottom := m.historyVP.YOffset
	if bottom <= 0 {
		t.Fatalf("スクロールできる高さの履歴なのに YOffset = %d", bottom)
	}

	checkFixed := func(name string, cur remoteStatusModel) {
		t.Helper()
		_, got := viewHeader(t, cur)
		if strings.Join(got, "\n") != strings.Join(header, "\n") {
			t.Errorf("%s: 上部がスクロールして変わった:\n%v\n%v", name, header, got)
		}
	}

	// 上スクロール系のキー。
	for _, tc := range []struct {
		name string
		msg  tea.KeyMsg
	}{
		{"up", tea.KeyMsg{Type: tea.KeyUp}},
		{"k", keyRunes("k")},
		{"pgup", tea.KeyMsg{Type: tea.KeyPgUp}},
		{"g", keyRunes("g")},
		{"home", tea.KeyMsg{Type: tea.KeyHome}},
	} {
		cur := m
		newM, _ := cur.Update(tc.msg)
		cur = newM.(remoteStatusModel)
		if cur.historyVP.YOffset >= bottom && tc.name != "up" && tc.name != "k" {
			t.Errorf("%s: YOffset が変わらない (%d)", tc.name, cur.historyVP.YOffset)
		}
		if cur.historyVP.YOffset >= bottom {
			t.Errorf("%s: YOffset が下がらない (%d)", tc.name, cur.historyVP.YOffset)
		}
		if cur.historyFollow {
			t.Errorf("%s: 上スクロールなのに追従フラグが立っている", tc.name)
		}
		checkFixed(tc.name, cur)
	}

	// 下スクロール系のキー。
	newM, _ := m.Update(keyRunes("g"))
	m = newM.(remoteStatusModel)
	for _, tc := range []struct {
		name string
		msg  tea.KeyMsg
	}{
		{"down", tea.KeyMsg{Type: tea.KeyDown}},
		{"j", keyRunes("j")},
		{"pgdown", tea.KeyMsg{Type: tea.KeyPgDown}},
		{"G", keyRunes("G")},
		{"end", tea.KeyMsg{Type: tea.KeyEnd}},
	} {
		cur := m
		newM, _ := cur.Update(tc.msg)
		cur = newM.(remoteStatusModel)
		if cur.historyVP.YOffset <= 0 {
			t.Errorf("%s: YOffset が上がらない (%d)", tc.name, cur.historyVP.YOffset)
		}
		checkFixed(tc.name, cur)
	}

	// ホイール。最下部から上へ 3 行送り、そこから下へ戻す。
	cur := m
	newM, _ = cur.Update(keyRunes("G"))
	cur = newM.(remoteStatusModel)
	newM, _ = cur.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp})
	cur = newM.(remoteStatusModel)
	if cur.historyVP.YOffset >= bottom {
		t.Errorf("WheelUp で YOffset が下がらない: %d", cur.historyVP.YOffset)
	}
	checkFixed("wheel up", cur)
	wheelUpOffset := cur.historyVP.YOffset
	newM, _ = cur.Update(tea.MouseMsg{Button: tea.MouseButtonWheelDown})
	cur = newM.(remoteStatusModel)
	if cur.historyVP.YOffset <= wheelUpOffset {
		t.Errorf("WheelDown で YOffset が上がらない: %d -> %d", wheelUpOffset, cur.historyVP.YOffset)
	}
	checkFixed("wheel down", cur)
}

func TestRemoteStatusTUIRefreshKeepsScroll(t *testing.T) {
	info := testRemoteInfo()
	m := newRemoteTUITestModel(t, 80, 12, info, nil, makeRemoteHistory(100))

	// 途中までスクロールしてから再取得する。
	newM, _ := m.Update(keyRunes("g"))
	m = newM.(remoteStatusModel)
	newM, _ = m.Update(keyRunes("j"))
	m = newM.(remoteStatusModel)
	offset := m.historyVP.YOffset
	if offset <= 0 || m.historyFollow {
		t.Fatalf("スクロール位置 = %d, follow = %v", offset, m.historyFollow)
	}

	newM, _ = m.Update(remoteStatusMsg{snap: remoteStatusSnapshot{
		info: info, historyRaw: makeRemoteHistory(105),
	}})
	m = newM.(remoteStatusModel)
	if m.historyVP.YOffset != offset {
		t.Errorf("再取得でスクロール位置が変わった: %d -> %d", offset, m.historyVP.YOffset)
	}
	if m.historyFollow {
		t.Errorf("途中スクロールなのに追従フラグが立った")
	}

	// 最下部に戻してから再取得すると、新しい履歴に追随する。
	newM, _ = m.Update(keyRunes("G"))
	m = newM.(remoteStatusModel)
	if !m.historyFollow || !m.historyVP.AtBottom() {
		t.Fatalf("G で最下部へ移動していない: follow=%v offset=%d", m.historyFollow, m.historyVP.YOffset)
	}
	newM, _ = m.Update(remoteStatusMsg{snap: remoteStatusSnapshot{
		info: info, historyRaw: makeRemoteHistory(110),
	}})
	m = newM.(remoteStatusModel)
	if !m.historyFollow || !m.historyVP.AtBottom() {
		t.Errorf("最下部表示なのに新しい履歴へ追随しない: follow=%v offset=%d", m.historyFollow, m.historyVP.YOffset)
	}
	if !strings.Contains(m.View(), "cmd-109") {
		t.Errorf("最新の履歴が表示されていない:\n%s", m.View())
	}
}

func TestRemoteStatusTUIResize(t *testing.T) {
	m := newRemoteTUITestModel(t, 80, 12, testRemoteInfo(), []string{"/srv/repos/foo"}, makeRemoteHistory(100))

	resize := func(w, h int) {
		t.Helper()
		newM, _ := m.Update(tea.WindowSizeMsg{Width: w, Height: h})
		m = newM.(remoteStatusModel)
		if m.historyVP.Width != max(1, w) {
			t.Errorf("width=%d, height=%d: viewport width = %d", w, h, m.historyVP.Width)
		}
		if m.historyVP.Height < 1 {
			t.Fatalf("width=%d, height=%d: viewport height = %d", w, h, m.historyVP.Height)
		}
		v := m.View()
		lines := strings.Split(v, "\n")
		if len(lines) != h {
			t.Errorf("width=%d, height=%d: 表示行数 = %d", w, h, len(lines))
		}
		for i, line := range lines {
			if got := lipgloss.Width(line); got > max(1, w) {
				t.Errorf("width=%d, height=%d: %d 行目の幅 = %d: %q", w, h, i, got, line)
			}
		}
		if !strings.Contains(v, "quagent remote agent") && h >= 1 {
			// 幅が極端に狭いと見出しも切り詰められるが、少なくとも空にはならない。
			if strings.TrimSpace(v) == "" {
				t.Errorf("width=%d, height=%d: 表示が空", w, h)
			}
		}
	}

	resize(50, 8)
	if m.historyVP.Height == 0 {
		t.Errorf("50x8 で履歴の表示行数が 0")
	}
	resize(20, 6)
	if m.historyVP.Height != 1 {
		t.Errorf("20x6 の履歴表示行数 = %d, want 1", m.historyVP.Height)
	}
	resize(12, 4)
	if m.historyVP.Height < 1 {
		t.Errorf("12x4 の履歴表示行数 = %d", m.historyVP.Height)
	}
	resize(100, 30)
	if m.historyVP.Height <= 1 {
		t.Errorf("100x30 の履歴表示行数 = %d, want > 1", m.historyVP.Height)
	}
}

func TestRemoteStatusTUIRemoteJSONErrorRetries(t *testing.T) {
	errSnap := remoteStatusSnapshot{infoErr: errors.New("no such file")}
	m := newRemoteTUITestModelSnapshot(t, 80, 24, errSnap)
	v := m.View()
	if !strings.Contains(v, "remote.json を読めない") {
		t.Fatalf("エラー表示が無い:\n%s", v)
	}
	var copied []string
	m.copier = func(s string) error {
		copied = append(copied, s)
		return nil
	}
	newM, _ := m.Update(keyRunes("c"))
	m = newM.(remoteStatusModel)
	if len(copied) != 0 {
		t.Errorf("remote.json が読めないのにコピーされた: %q", copied)
	}
	if !strings.Contains(m.View(), "コピーできません") {
		t.Errorf("コピーできない通知が無い:\n%s", m.View())
	}

	// 読めるようになったら通常表示へ移る。
	newM, _ = m.Update(remoteStatusMsg{snap: remoteStatusSnapshot{
		info: testRemoteInfo(), repos: []string{"/srv/repos/foo"}, historyRaw: makeRemoteHistory(3),
	}})
	m = newM.(remoteStatusModel)
	v = m.View()
	if strings.Contains(v, "remote.json を読めない") {
		t.Errorf("読めるようになってもエラー表示が残る:\n%s", v)
	}
	if !strings.Contains(v, "node:") || !strings.Contains(v, "ssh agent@test.tail.ts.net") {
		t.Errorf("通常表示へ移っていない:\n%s", v)
	}
}

func TestRemoteStatusTUINoColor(t *testing.T) {
	setRemoteColorEnv(t, false)
	m := newRemoteStatusModel(t.TempDir())
	newM, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = newM.(remoteStatusModel)
	newM, _ = m.Update(remoteStatusMsg{snap: remoteStatusSnapshot{
		info: testRemoteInfo(), repos: []string{"/srv/repos/foo"}, historyRaw: makeRemoteHistory(3),
	}})
	m = newM.(remoteStatusModel)
	v := m.View()
	if strings.Contains(v, "\x1b") {
		t.Errorf("NO_COLOR なのに装飾が入っている:\n%q", v)
	}
	// TUI のマウス操作自体は動く。
	l := m.layout()
	newM, _ = m.Update(tea.MouseMsg{X: 1, Y: l.buttonY, Action: tea.MouseActionMotion})
	m = newM.(remoteStatusModel)
	if strings.Contains(m.View(), "\x1b[1;4m") {
		t.Errorf("NO_COLOR なのにホバーの下線が入っている")
	}
}

func TestRemoteStatusTUIViewPortSizeNeverZero(t *testing.T) {
	setRemoteColorEnv(t, true)
	m := newRemoteStatusModel(t.TempDir())
	m.historyVP = viewport.New(0, 0)
	newM, _ := m.Update(tea.WindowSizeMsg{Width: 1, Height: 1})
	m = newM.(remoteStatusModel)
	if m.historyVP.Width < 1 || m.historyVP.Height < 1 {
		t.Errorf("極小サイズで viewport = %dx%d", m.historyVP.Width, m.historyVP.Height)
	}
	_ = m.View()
}
