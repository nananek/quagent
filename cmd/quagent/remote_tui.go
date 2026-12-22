package main

import (
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/remote"
)

// remote agent の上ペイン TUI の設定。
const (
	// remoteHistoryFetch は TUI がゲストから取得する履歴の行数。
	remoteHistoryFetch = 200
	remoteRefreshEvery = 2 * time.Second
	remoteNoticeFor    = 3 * time.Second
	remoteCopyBtnInfo  = "[接続情報をコピー]"
	remoteCopyBtnSSH   = "[SSHコマンドをコピー]"
	remoteCopyDone     = "コピーしました"
	remoteCopyFailed   = "コピーできません"
)

// 上ペイン TUI の装飾。既存の上ペイン表示と同じく、色を無効にするときは
// 何も付けない。
const (
	remoteANSIBoldUnderline = "\x1b[1;4m"
	remoteANSIBoldGreen     = "\x1b[1;32m"
)

// remoteCopyButton はコピーボタンの種類。
type remoteCopyButton int

const (
	remoteCopyNone remoteCopyButton = iota
	remoteCopyInfo
	remoteCopySSH
)

// remoteStatusSnapshot は 1 回分の表示内容。ホスト側の remote.json と、
// ゲストの SSH コマンド履歴をまとめる。
type remoteStatusSnapshot struct {
	info       remote.Info
	infoErr    error
	repos      []string
	historyRaw string
	historyErr error
}

// loadRemoteStatusSnapshot は remote.json・meta.json と、ゲストの履歴を読む。
func loadRemoteStatusSnapshot(infoPath string, historyLimit int) remoteStatusSnapshot {
	info, err := remote.ReadInfo(infoPath)
	if err != nil {
		return remoteStatusSnapshot{infoErr: err}
	}
	snap := remoteStatusSnapshot{info: info, repos: readRemoteRepoPaths(infoPath)}
	if info.CID == 0 {
		return snap
	}
	raw, err := fetchRemoteHistory(info.CID, historyLimit)
	if err != nil {
		snap.historyErr = err
		return snap
	}
	snap.historyRaw = raw
	return snap
}

type remoteStatusMsg struct {
	snap remoteStatusSnapshot
}

type remoteTickMsg struct{}

type remoteNoticeExpiredMsg struct {
	seq int
}

// remoteStatusModel は上ペインの Bubble Tea モデル。
type remoteStatusModel struct {
	work     string
	infoPath string
	color    bool

	width  int
	height int
	ready  bool

	loaded  bool
	loading bool
	info    remote.Info
	infoErr error
	repos   []string

	// 下の履歴だけをスクロールする。上部は固定。
	historyVP     viewport.Model
	historyFollow bool

	mouseX     int
	mouseY     int
	mouseIn    bool
	pressedBtn remoteCopyButton

	notice    string
	noticeSeq int

	loader func() remoteStatusSnapshot
	copier func(string) error
}

func newRemoteStatusModel(work string) remoteStatusModel {
	vp := viewport.New(80, 10)
	infoPath := remote.InfoPath(work)
	m := remoteStatusModel{
		work:          work,
		infoPath:      infoPath,
		color:         remoteStatusColor(),
		width:         80,
		height:        24,
		historyVP:     vp,
		historyFollow: true,
		loading:       true,
		mouseX:        -1,
		mouseY:        -1,
	}
	m.loader = func() remoteStatusSnapshot {
		snap := loadRemoteStatusSnapshot(infoPath, remoteHistoryFetch)
		// hub のセッション画面が読めるよう、取得した履歴を作業ディレクトリへ
		// 書き出しておく (hub はゲストへ直接届かないため)。
		writeRemoteHistorySnapshot(work, snap.historyRaw)
		return snap
	}
	m.copier = func(text string) error { return writeOSC52(os.Stdout, text) }
	return m
}

func remoteStatusTick() tea.Cmd {
	return tea.Tick(remoteRefreshEvery, func(time.Time) tea.Msg { return remoteTickMsg{} })
}

func (m remoteStatusModel) Init() tea.Cmd {
	return tea.Batch(m.loadCmd(), remoteStatusTick())
}

func (m remoteStatusModel) loadCmd() tea.Cmd {
	load := m.loader
	return func() tea.Msg { return remoteStatusMsg{snap: load()} }
}

func (m remoteStatusModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.ready = true
		m.syncViewportSize()
		return m, nil

	case remoteStatusMsg:
		m.loading = false
		m.applySnapshot(msg.snap)
		return m, nil

	case remoteTickMsg:
		if m.loading {
			return m, remoteStatusTick()
		}
		m.loading = true
		return m, tea.Batch(m.loadCmd(), remoteStatusTick())

	case remoteNoticeExpiredMsg:
		if msg.seq == m.noticeSeq {
			m.notice = ""
		}
		return m, nil

	case tea.KeyMsg:
		return m.handleKey(msg)

	case tea.MouseMsg:
		return m.handleMouse(msg)
	}
	return m, nil
}

func (m *remoteStatusModel) applySnapshot(snap remoteStatusSnapshot) {
	m.loaded = true
	m.info = snap.info
	m.infoErr = snap.infoErr
	m.repos = snap.repos
	if snap.infoErr != nil {
		// 読めない間はエラー表示のまま再試行し、履歴は前の内容を残す。
		m.syncViewportSize()
		return
	}
	lines := m.historyLines(snap)
	m.setHistoryContent(lines)
}

func (m remoteStatusModel) historyLines(snap remoteStatusSnapshot) []string {
	if snap.historyErr != nil {
		return []string{"履歴を取得できない: " + remoteSingleLine(snap.historyErr.Error())}
	}
	return formatRemoteHistory(snap.historyRaw, 0, m.color)
}

// setHistoryContent は履歴を差し替える。最下部を見ていたときだけ新しい履歴へ
// 追随し、それ以外はスクロール位置 (先頭からの行数) を保つ。
func (m *remoteStatusModel) setHistoryContent(lines []string) {
	follow := m.historyFollow
	offset := m.historyVP.YOffset
	m.syncViewportSize()
	m.historyVP.SetContent(strings.Join(lines, "\n"))
	if follow {
		m.historyVP.GotoBottom()
	} else {
		m.historyVP.SetYOffset(offset)
	}
	m.historyFollow = m.historyVP.AtBottom()
}

func (m *remoteStatusModel) syncViewportSize() {
	l := m.layout()
	m.historyVP.Width = max(1, m.width)
	m.historyVP.Height = max(1, l.viewportH)
	if m.historyFollow {
		m.historyVP.GotoBottom()
	} else {
		m.historyVP.SetYOffset(m.historyVP.YOffset)
	}
}

// remoteLayout は上部の固定表示と履歴ビューポートの位置。
type remoteLayout struct {
	header      []string
	buttonY     int
	button1End  int
	button2From int
	button2End  int
	viewportY   int
	viewportH   int
}

func (m remoteStatusModel) layout() remoteLayout {
	info := m.infoLines()
	// 低いペインでも履歴を最低 1 行は残す。入りきらないときは情報行を上から詰める。
	if m.height > 0 {
		maxInfo := max(0, m.height-5)
		if len(info) > maxInfo {
			info = info[:maxInfo]
		}
	}

	buttonY := 1 + len(info)
	limit := max(0, m.width)
	w1 := lipgloss.Width(remoteCopyBtnInfo)
	w2 := lipgloss.Width(remoteCopyBtnSSH)
	b1End := min(limit, w1)
	b2From := w1 + 2
	b2End := min(limit, b2From+w2)

	// ボタン行が画面に残る高さのときだけホバー表示を出す。
	buttonVisible := m.height <= 0 || buttonY < max(0, m.height-1)
	hoverInfo := buttonVisible && m.mouseIn && m.mouseY == buttonY && m.mouseX >= 0 && m.mouseX < b1End
	hoverSSH := buttonVisible && m.mouseIn && m.mouseY == buttonY && m.mouseX >= b2From && m.mouseX < b2End
	buttons := m.renderButton(remoteCopyBtnInfo, hoverInfo) + "  " + m.renderButton(remoteCopyBtnSSH, hoverSSH)

	header := []string{m.titleLine()}
	header = append(header, info...)
	header = append(header, buttons)
	header = append(header, remoteStyle(m.color, remoteANSIDim, strings.Repeat("-", 40)))
	header = append(header, m.historyHeadingLine())
	// 極端に低いときは下部の見出しなどから順に落とし、合計を端末の高さに収める。
	if m.height > 0 && len(header) > m.height-1 {
		header = header[:max(0, m.height-1)]
	}
	viewportY := len(header)
	vpH := 1
	if m.height > viewportY {
		vpH = m.height - viewportY
	}
	return remoteLayout{
		header:      header,
		buttonY:     buttonY,
		button1End:  b1End,
		button2From: b2From,
		button2End:  b2End,
		viewportY:   viewportY,
		viewportH:   max(1, vpH),
	}
}

func (m remoteStatusModel) titleLine() string {
	return remoteStyle(m.color, remoteANSIBoldCyan, "quagent remote agent (Tailscale / SSH)")
}

func (m remoteStatusModel) labelCol(label string) string {
	l := label + ":"
	pad := strings.Repeat(" ", max(0, remoteStatusLabelLen-len(l)))
	return remoteStyle(m.color, remoteANSIBold, l) + pad
}

func (m remoteStatusModel) infoLines() []string {
	if !m.loaded {
		return nil
	}
	dim := func(s string) string { return remoteStyle(m.color, remoteANSIDim, s) }
	if m.infoErr != nil {
		return []string{remoteSingleLine("remote.json を読めない: " + m.infoErr.Error())}
	}
	var lines []string
	for i, p := range m.repos {
		val := clipRunes(console.Sanitize(p), remoteRepoMaxRunes)
		if i == 0 {
			lines = append(lines, m.labelCol("repo")+val)
		} else {
			lines = append(lines, strings.Repeat(" ", remoteStatusLabelLen)+val)
		}
	}
	lines = append(lines, m.labelCol("node")+m.info.Hostname)
	if m.info.DNSName != "" {
		lines = append(lines, m.labelCol("dns")+m.info.DNSName)
	}
	if len(m.info.IPs) > 0 {
		lines = append(lines, m.labelCol("ip")+strings.Join(m.info.IPs, ", "))
	}
	lines = append(lines, m.labelCol("ssh")+m.info.SSHCommand)
	lines = append(lines, m.labelCol("cli")+dim("VM 内で quagent help を実行"))
	return lines
}

func (m remoteStatusModel) historyHeadingLine() string {
	line := remoteStyle(m.color, remoteANSIBold, "SSH コマンド履歴:")
	if m.notice != "" {
		line += "  " + remoteStyle(m.color, remoteANSIBoldGreen, m.notice)
	}
	return line
}

func (m remoteStatusModel) renderButton(label string, hover bool) string {
	if !m.color {
		return label
	}
	if hover {
		return remoteStyle(true, remoteANSIBoldUnderline, label)
	}
	return remoteStyle(true, remoteANSIBold, label)
}

func (m remoteStatusModel) buttonAt(x, y int) remoteCopyButton {
	if y < 0 || x < 0 || x >= max(0, m.width) {
		return remoteCopyNone
	}
	l := m.layout()
	if y != l.buttonY || l.buttonY >= len(l.header) {
		return remoteCopyNone
	}
	switch {
	case x < l.button1End:
		return remoteCopyInfo
	case x >= l.button2From && x < l.button2End:
		return remoteCopySSH
	}
	return remoteCopyNone
}

func (m remoteStatusModel) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "c":
		return m.copyFromButton(remoteCopyInfo)
	case "s":
		return m.copyFromButton(remoteCopySSH)
	case "up", "k":
		m.historyVP.LineUp(1)
		m.historyFollow = m.historyVP.AtBottom()
	case "down", "j":
		m.historyVP.LineDown(1)
		m.historyFollow = m.historyVP.AtBottom()
	case "pgup":
		m.historyVP.PageUp()
		m.historyFollow = m.historyVP.AtBottom()
	case "pgdown":
		m.historyVP.PageDown()
		m.historyFollow = m.historyVP.AtBottom()
	case "g", "home":
		m.historyVP.GotoTop()
		m.historyFollow = m.historyVP.AtBottom()
	case "G", "end":
		m.historyVP.GotoBottom()
		m.historyFollow = true
	}
	return m, nil
}

func (m remoteStatusModel) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	m.mouseX, m.mouseY = msg.X, msg.Y
	m.mouseIn = true

	switch msg.Button {
	case tea.MouseButtonWheelUp:
		m.historyVP.LineUp(3)
		m.historyFollow = m.historyVP.AtBottom()
		return m, nil
	case tea.MouseButtonWheelDown:
		m.historyVP.LineDown(3)
		m.historyFollow = m.historyVP.AtBottom()
		return m, nil
	}

	switch msg.Action {
	case tea.MouseActionPress:
		if msg.Button == tea.MouseButtonLeft {
			m.pressedBtn = m.buttonAt(msg.X, msg.Y)
		}
	case tea.MouseActionRelease:
		pressed := m.pressedBtn
		m.pressedBtn = remoteCopyNone
		if pressed != remoteCopyNone && m.buttonAt(msg.X, msg.Y) == pressed {
			return m.copyFromButton(pressed)
		}
	}
	return m, nil
}

func (m remoteStatusModel) copyFromButton(btn remoteCopyButton) (tea.Model, tea.Cmd) {
	text, ok := m.copyPayload(btn)
	if !ok {
		return m.showNotice(remoteCopyFailed)
	}
	if m.copier != nil {
		if err := m.copier(text); err != nil {
			return m.showNotice(remoteCopyFailed)
		}
	}
	return m.showNotice(remoteCopyDone)
}

func (m remoteStatusModel) showNotice(text string) (tea.Model, tea.Cmd) {
	m.notice = text
	m.noticeSeq++
	seq := m.noticeSeq
	return m, tea.Tick(remoteNoticeFor, func(time.Time) tea.Msg {
		return remoteNoticeExpiredMsg{seq: seq}
	})
}

func (m remoteStatusModel) copyPayload(btn remoteCopyButton) (string, bool) {
	if !m.loaded || m.infoErr != nil {
		return "", false
	}
	switch btn {
	case remoteCopyInfo:
		text := remoteConnectionText(m.info, m.repos)
		return text, text != ""
	case remoteCopySSH:
		return m.info.SSHCommand, m.info.SSHCommand != ""
	}
	return "", false
}

// remoteConnectionText は「接続情報をコピー」でクリップボードへ入れる文字列を
// 組み立てる。無い項目は省き、repo は 1 リポジトリ 1 行にする。
func remoteConnectionText(info remote.Info, repos []string) string {
	var lines []string
	add := func(label, value string) {
		if value != "" {
			lines = append(lines, label+": "+value)
		}
	}
	add("node", info.Hostname)
	add("dns", info.DNSName)
	if len(info.IPs) > 0 {
		add("ip", strings.Join(info.IPs, ", "))
	}
	add("ssh", info.SSHCommand)
	for _, p := range repos {
		add("repo", p)
	}
	return strings.Join(lines, "\n")
}

// writeOSC52 は text を OSC 52 で端末のクリップボードへ入れる。
func writeOSC52(w io.Writer, text string) error {
	_, err := fmt.Fprintf(w, "\x1b]52;c;%s\x07", base64.StdEncoding.EncodeToString([]byte(text)))
	return err
}

func remoteSingleLine(s string) string {
	s = console.Sanitize(s)
	return strings.NewReplacer("\n", " ", "\r", " ").Replace(s)
}

func fitRemoteWidth(s string, width int) string {
	if width <= 0 {
		return ""
	}
	return lipgloss.NewStyle().MaxWidth(width).Render(s)
}

func (m remoteStatusModel) View() string {
	if !m.ready || m.width <= 0 || m.height <= 0 {
		return "初期化中..."
	}
	l := m.layout()
	header := make([]string, len(l.header))
	for i, line := range l.header {
		header[i] = fitRemoteWidth(line, m.width)
	}

	vp := m.historyVP
	vp.Width = max(1, m.width)
	vp.Height = max(1, l.viewportH)
	return strings.Join(header, "\n") + "\n" + vp.View()
}

// runRemoteStatusTUI は上ペインの TUI を動かす。
func runRemoteStatusTUI(work string) error {
	// ボタンのホバー表示に備えて、押していないときのマウス移動も受け取る。
	p := tea.NewProgram(newRemoteStatusModel(work), tea.WithAltScreen(), tea.WithMouseAllMotion())
	_, err := p.Run()
	return err
}
