package console

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/textutil"
)

var statusText = map[access.Status]string{
	access.Approved: "許可",
	access.Denied:   "拒否",
	access.Question: "質問を返した",
	access.TimedOut: "時間切れ (拒否扱い)",
}

var kindText = map[access.Kind]string{
	access.Once:    "今回のみ",
	access.Session: "このセッション",
	access.Always:  "以後確認しない",
}

type tabIndex int

const (
	tabPending tabIndex = iota
	tabLogs
	tabHistory
)

const (
	maxLogsHistory    = 1000
	maxSettledHistory = 200
)

const defaultQuestionPlaceholder = "エージェントへの質問を入力 (空で取り消し)..."

// パッケージ一括取得の承認ボタン。幅からマウスの当たり判定を出すため、
// 表示と判定で同じ文字列を使う。
const (
	batchBtnAllow         = "[y] 承認して取得"
	batchBtnSession       = "[s] この run 中まとめて許可"
	batchBtnDeny          = "[n] 拒否"
	batchBtnMetadataAllow = "[y] この run 中許可"
	batchBtnMetadataDeny  = "[n] 拒否"
)

// historyEntry はセッション中に決着した申請の記録。
type historyEntry struct {
	ID        int
	Type      string
	Target    string
	Reason    string
	Status    access.Status
	Kind      access.Kind
	Question  string
	Result    string
	SettledAt time.Time
}

// socketMsg はサーバーから受信した JSON Msg。
type socketMsg Msg

// socketConnectedMsg はサーバーと接続できたときの通知。
type socketConnectedMsg struct{}

// socketDisconnectedMsg はサーバーとの接続が切れたときの通知。
type socketDisconnectedMsg struct{}

// socketTerminatedMsg はサーバーの socket が消失して終了したときの通知。
type socketTerminatedMsg struct{}

// Styles
var (
	colPrimary = lipgloss.Color("4")  // Blue
	colSuccess = lipgloss.Color("2")  // Green
	colWarning = lipgloss.Color("3")  // Yellow
	colDanger  = lipgloss.Color("1")  // Red
	colMagenta = lipgloss.Color("5")  // Magenta
	colCyan    = lipgloss.Color("6")  // Cyan
	colDim     = lipgloss.Color("8")  // Dim / Gray
	colText    = lipgloss.Color("15") // White

	styleTitle = lipgloss.NewStyle().Bold(true).Foreground(colCyan)

	styleActiveTab = lipgloss.NewStyle().
			Bold(true).
			Foreground(colCyan).
			Underline(true).
			Padding(0, 1)

	styleInactiveTab = lipgloss.NewStyle().
				Foreground(colDim).
				Padding(0, 1)

	styleBadge = lipgloss.NewStyle().Bold(true)

	styleCard = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(colPrimary).
			Padding(0, 1)

	styleModal = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(colWarning).
			Padding(0, 2)

	styleFooter = lipgloss.NewStyle().
			Foreground(colDim)

	styleKey = lipgloss.NewStyle().
			Bold(true).
			Foreground(colCyan)

	styleLabel = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("7"))

	// ホバースタイル (マウスフォーカス時に背景色をマーキング)
	styleHoverBg = lipgloss.Color("238")

	styleActiveTabHover = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.Color("0")).
				Background(colCyan).
				Underline(true).
				Padding(0, 1)

	styleInactiveTabHover = lipgloss.NewStyle().
				Bold(true).
				Foreground(colText).
				Background(styleHoverBg).
				Padding(0, 1)

	styleBtnHoverSuccess = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.Color("0")).
				Background(colSuccess)

	styleBtnHoverDanger = lipgloss.NewStyle().
				Bold(true).
				Foreground(colText).
				Background(colDanger)

	styleBtnHoverMagenta = lipgloss.NewStyle().
				Bold(true).
				Foreground(colText).
				Background(colMagenta)

	styleBtnHoverDim = lipgloss.NewStyle().
				Bold(true).
				Foreground(colText).
				Background(styleHoverBg)

	styleBtnHoverCyan = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.Color("0")).
				Background(colCyan)
)

// model は Bubbletea TUI の状態。
type model struct {
	sock      string
	activeTab tabIndex

	// 承認待ちキュー
	pending         []Msg
	selectedPending int

	// ログ
	logs          []string
	unreadLogs    int
	logViewport   viewport.Model
	logAutoScroll bool

	// 履歴
	history         []historyEntry
	selectedHistory int

	// 質問入力モード
	asking        bool
	questionInput textinput.Model

	// 通知フォームへの回答入力モード
	noticeAnswering   bool
	noticeAnswerMsg   Msg
	noticeAnswerIndex int
	noticeAnswerRaw   map[string]string

	// 終了確認モーダル
	quiting bool

	// ヘルプ表示
	showHelp bool

	// hub のアクセス URL 再発行の結果表示
	showHubURL bool
	hubURL     string

	// tmux 連携
	focused bool

	// ソケット接続
	connected bool

	// 端末サイズ
	width  int
	height int
	ready  bool

	// マウス状態
	mouseX  int
	mouseY  int
	mouseIn bool

	// 送受信チャネル
	outChan   chan Msg
	eventChan chan tea.Msg
}

func newModel(sock string) model {
	ti := textinput.New()
	ti.Placeholder = defaultQuestionPlaceholder
	ti.CharLimit = 500

	vp := viewport.New(80, 10)

	return model{
		sock:          sock,
		activeTab:     tabPending,
		logViewport:   vp,
		logAutoScroll: true,
		questionInput: ti,
		outChan:       make(chan Msg, 64),
		eventChan:     make(chan tea.Msg, 128),
		connected:     false,
		mouseX:        -1,
		mouseY:        -1,
		mouseIn:       false,
	}
}

func (m model) Init() tea.Cmd {
	return tea.Batch(
		m.waitForEvent(),
		textinput.Blink,
	)
}

func (m model) waitForEvent() tea.Cmd {
	return func() tea.Msg {
		if m.eventChan == nil {
			return nil
		}
		return <-m.eventChan
	}
}

func (m model) decide(d Msg) {
	if m.outChan != nil {
		select {
		case m.outChan <- d:
		default:
		}
	}
}

func focusTmux() {
	fmt.Print("\a")
	if pane := os.Getenv("TMUX_PANE"); pane != "" {
		_ = exec.Command("tmux", "select-pane", "-t", pane).Run()
		_ = exec.Command("tmux", "display-message", "quagent: 確認が必要です").Run()
	}
}

func unfocusTmux() {
	if pane := os.Getenv("TMUX_PANE"); pane != "" {
		_ = exec.Command("tmux", "last-pane").Run()
	}
}

func (m model) appendLog(text string) model {
	sanitized := time.Now().Format("15:04:05 ") + Sanitize(text)
	m.logs = append(m.logs, sanitized)
	if len(m.logs) > maxLogsHistory {
		m.logs = m.logs[len(m.logs)-maxLogsHistory:]
	}
	if m.activeTab != tabLogs {
		m.unreadLogs++
	}
	m = m.updateLogViewportContent()
	if m.logAutoScroll {
		m.logViewport.GotoBottom()
	}
	return m
}

func (m model) updateLogViewportContent() model {
	var sb strings.Builder
	for _, l := range m.logs {
		switch {
		case strings.Contains(l, "拒否") || strings.Contains(l, "遮断") || strings.Contains(l, "[警告]") || strings.Contains(l, "[リソース保護停止]"):
			sb.WriteString(lipgloss.NewStyle().Foreground(colDanger).Render(l))
		case strings.Contains(l, "許可") || strings.Contains(l, "放棄") || strings.Contains(l, "承認"):
			sb.WriteString(lipgloss.NewStyle().Foreground(colSuccess).Render(l))
		case strings.Contains(l, "クリップボード"):
			sb.WriteString(lipgloss.NewStyle().Foreground(colWarning).Render(l))
		default:
			sb.WriteString(lipgloss.NewStyle().Foreground(colDim).Render(l))
		}
		sb.WriteString("\n")
	}
	m.logViewport.SetContent(sb.String())
	return m
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.ready = true
		vpHeight := max(1, m.height-3)
		m.logViewport.Width = max(20, m.width-2)
		m.logViewport.Height = vpHeight
		m = m.updateLogViewportContent()
		if m.logAutoScroll {
			m.logViewport.GotoBottom()
		}
		return m, tea.ClearScreen

	case socketConnectedMsg:
		m.connected = true
		cmds = append(cmds, m.waitForEvent())

	case socketDisconnectedMsg:
		m.connected = false
		cmds = append(cmds, m.waitForEvent())

	case socketTerminatedMsg:
		return m, tea.Quit

	case socketMsg:
		m = m.handleSocketMsg(Msg(msg))
		cmds = append(cmds, m.waitForEvent())

	case tea.KeyMsg:
		nextM, cmd := m.handleKeyMsg(msg)
		return nextM, cmd

	case tea.MouseMsg:
		m.mouseX = msg.X
		m.mouseY = msg.Y
		m.mouseIn = true
		nextM, cmd := m.handleMouseMsg(msg)
		return nextM, cmd
	}

	return m, tea.Batch(cmds...)
}

func (m model) handleSocketMsg(msg Msg) model {
	switch msg.Type {
	case "log":
		return m.appendLog(msg.Text)

	case "request", "relaxrequest", "clip", "prrequest", "dockerrequest", "batchrequest":
		for i, q := range m.pending {
			if q.Type == msg.Type && q.ID == msg.ID {
				// 合流で内容が増えた申請は同じ ID で再送される。表示を差し替える。
				m.pending[i] = msg
				return m
			}
		}
		m.pending = append(m.pending, msg)
		m.activeTab = tabPending
		if !m.focused {
			focusTmux()
			m.focused = true
		}
		if m.selectedPending >= len(m.pending) {
			m.selectedPending = 0
		}
		return m

	case "notice":
		for i, q := range m.pending {
			if q.Type == "notice" && q.NoticeKey == msg.NoticeKey {
				m.pending[i] = msg
				if m.noticeAnswering && m.noticeAnswerMsg.NoticeKey == msg.NoticeKey {
					m.noticeAnswerMsg = msg
					m.updateNoticeAnswerPrompt()
				}
				return m
			}
		}
		m.pending = append(m.pending, msg)
		m.activeTab = tabPending
		if !m.focused {
			focusTmux()
			m.focused = true
		}
		if m.selectedPending >= len(m.pending) {
			m.selectedPending = 0
		}
		return m

	case "hubreissued":
		if msg.Error != "" {
			return m.appendLog("hub のアクセス URL を再発行できない: " + msg.Error)
		}
		m.hubURL = msg.URL
		m.showHubURL = true
		return m.appendLog("hub のアクセス URL を再発行した: " + msg.URL)

	case "settled", "clipsettled", "prsettled", "relaxsettled", "dockersettled", "batchsettled", "noticesettled":
		want := "request"
		switch msg.Type {
		case "clipsettled":
			want = "clip"
		case "prsettled":
			want = "prrequest"
		case "relaxsettled":
			want = "relaxrequest"
		case "dockersettled":
			want = "dockerrequest"
		case "batchsettled":
			want = "batchrequest"
		case "noticesettled":
			want = "notice"
		}

		for i, q := range m.pending {
			if q.Type != want {
				continue
			}
			if want == "notice" {
				if q.NoticeKey != msg.NoticeKey {
					continue
				}
			} else if q.ID != msg.ID {
				continue
			}

			// 履歴に追加
			entry := historyEntry{
				ID:        msg.ID,
				Type:      q.Type,
				Status:    msg.Status,
				Kind:      msg.Kind,
				SettledAt: time.Now(),
			}

			switch want {
			case "clip":
				entry.Target = fmt.Sprintf("クリップボード (%d バイト)", q.Size)
				entry.Result = msg.Text
				if entry.Result == "" {
					entry.Result = statusText[msg.Status]
				}
			case "prrequest":
				entry.Target = fmt.Sprintf("%s → %s: %s", q.Branch, q.Base, q.Title)
				if q.FromBranch != "" {
					entry.Target = fmt.Sprintf("%s (起動元: %s) → %s: %s", q.Branch, q.FromBranch, q.Base, q.Title)
				}
				if q.Repo != "" {
					entry.Target = q.Repo + ": " + entry.Target
				}
				switch msg.Status {
				case access.Approved:
					entry.Result = "承認して push した"
				case access.Question:
					entry.Result = "質問を返した"
				case access.TimedOut:
					entry.Result = "時間切れ (push しなかった)"
				default:
					entry.Result = "拒否 (push しなかった)"
				}
			case "dockerrequest":
				entry.Target = fmt.Sprintf("%s/%s:%s", q.DockerRegistry, q.DockerRepository, q.DockerReference)
				switch msg.Status {
				case access.Approved:
					entry.Result = "承認して取得した"
				case access.TimedOut:
					entry.Result = "時間切れ (取得しなかった)"
				default:
					entry.Result = "拒否 (取得しなかった)"
				}
			case "batchrequest":
				if q.BatchMetadata {
					entry.Target = fmt.Sprintf("[%s] メタデータ参照", q.BatchEcosystem)
				} else {
					entry.Target = fmt.Sprintf("[%s] %d 個のパッケージ", q.BatchEcosystem, len(q.BatchItems))
				}
				switch msg.Status {
				case access.Approved:
					if q.BatchMetadata {
						entry.Result = "メタデータ参照を許可"
					} else if msg.Kind == access.Session {
						entry.Result = "この run 中まとめて承認"
					} else {
						entry.Result = "承認して取得した"
					}
				case access.TimedOut:
					entry.Result = "時間切れ (取得しなかった)"
				default:
					entry.Result = "拒否 (取得しなかった)"
				}
			case "notice":
				entry.Target = noticeHistoryTarget(q)
				entry.Result = msg.NoticeStatus
				if entry.Result == "" {
					entry.Result = statusText[msg.Status]
				}
			case "relaxrequest":
				entry.Target = fmt.Sprintf("%s (%s)", q.RelaxHost, strings.Join(q.RelaxMethods, ","))
				entry.Reason = q.Reason
				res := statusText[msg.Status]
				if k, ok := kindText[msg.Kind]; ok && msg.Status == access.Approved {
					res += " (" + k + ")"
				}
				entry.Result = res
			default:
				entry.Target = strings.Join(q.Domains, ", ")

				entry.Reason = q.Reason
				res := statusText[msg.Status]
				if k, ok := kindText[msg.Kind]; ok && msg.Status == access.Approved {
					res += " (" + k + ")"
				}
				entry.Result = res
			}

			m.history = append([]historyEntry{entry}, m.history...)
			if len(m.history) > maxSettledHistory {
				m.history = m.history[:maxSettledHistory]
			}

			// 回答中の通知が決着したら入力モードを閉じる。
			if want == "notice" && m.noticeAnswering && m.noticeAnswerMsg.NoticeKey == q.NoticeKey {
				m.noticeAnswering = false
				m.noticeAnswerMsg = Msg{}
				m.noticeAnswerRaw = nil
				m.noticeAnswerIndex = 0
				m.questionInput.Placeholder = defaultQuestionPlaceholder
				m.questionInput.Blur()
			}

			// キューから削除
			m.pending = append(m.pending[:i], m.pending[i+1:]...)
			if m.selectedPending >= len(m.pending) && len(m.pending) > 0 {
				m.selectedPending = len(m.pending) - 1
			}

			if len(m.pending) == 0 {
				m.asking = false
				m.noticeAnswering = false
				m.questionInput.Placeholder = defaultQuestionPlaceholder
				m.questionInput.Blur()
				if m.focused {
					unfocusTmux()
					m.focused = false
				}
			}
			return m
		}
	}
	return m
}

func (m model) handleKeyMsg(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	// 終了確認モーダル表示中の操作
	if m.quiting {
		switch key {
		case "y", "Y":
			m.decide(Msg{Type: "quit"})
			return m, tea.Quit
		case "n", "N", "esc":
			m.quiting = false
			return m, nil
		}
		return m, nil
	}

	// ヘルプ表示中の操作
	if m.showHelp {
		if key == "esc" || key == "?" || key == "enter" {
			m.showHelp = false
		}
		return m, nil
	}

	// URL 再発行の結果表示中の操作 (任意のキーで閉じる)
	if m.showHubURL {
		m.showHubURL = false
		return m, nil
	}

	// 質問入力中の操作
	if m.asking {
		switch key {
		case "esc":
			m.asking = false
			m.questionInput.Blur()
			return m, nil
		case "enter":
			text := strings.TrimSpace(m.questionInput.Value())
			m.asking = false
			m.questionInput.Blur()
			if text != "" && len(m.pending) > 0 && m.selectedPending < len(m.pending) {
				r := m.pending[m.selectedPending]
				switch r.Type {
				case "relaxrequest":
					m.decide(Msg{Type: "relaxdecide", ID: r.ID, Status: access.Question, Question: text})
				case "prrequest":
					m.decide(Msg{Type: "prdecide", ID: r.ID, Status: access.Question, Question: text})
				default:
					m.decide(Msg{Type: "decide", ID: r.ID, Status: access.Question, Question: text})
				}
			}
			return m, nil
		default:
			var cmd tea.Cmd
			m.questionInput, cmd = m.questionInput.Update(msg)
			return m, cmd
		}
	}

	// 通知フォームへの回答入力中の操作
	if m.noticeAnswering {
		switch key {
		case "esc":
			m.cancelNoticeAnswer()
			return m, nil
		case "enter":
			inputs := m.noticeAnswerMsg.NoticeInputs
			if m.noticeAnswerIndex < 0 || m.noticeAnswerIndex >= len(inputs) {
				m.cancelNoticeAnswer()
				return m, nil
			}
			input := inputs[m.noticeAnswerIndex]
			if m.noticeAnswerRaw == nil {
				m.noticeAnswerRaw = map[string]string{}
			}
			m.noticeAnswerRaw[strings.TrimSpace(input.Key)] = strings.TrimSpace(m.questionInput.Value())
			if m.noticeAnswerIndex+1 < len(inputs) {
				m.noticeAnswerIndex++
				m.questionInput.Reset()
				m.updateNoticeAnswerPrompt()
				m.questionInput.Focus()
				return m, textinput.Blink
			}
			answer, errText := ParseNoticeAnswer(inputs, m.noticeAnswerRaw)
			if errText != "" {
				m = m.appendLog("通知の回答が不正: " + errText)
				m.noticeAnswerRaw = map[string]string{}
				m.noticeAnswerIndex = 0
				m.questionInput.Reset()
				m.updateNoticeAnswerPrompt()
				m.questionInput.Focus()
				return m, textinput.Blink
			}
			msg := m.noticeAnswerMsg
			m.noticeAnswering = false
			m.noticeAnswerMsg = Msg{}
			m.noticeAnswerRaw = nil
			m.noticeAnswerIndex = 0
			m.questionInput.Placeholder = defaultQuestionPlaceholder
			m.questionInput.Blur()
			m.decide(Msg{
				Type: "noticeanswer", NoticeKey: msg.NoticeKey, Status: access.Approved,
				NoticeKind: msg.NoticeKind, NoticeAnswer: answer,
			})
			return m, nil
		default:
			var cmd tea.Cmd
			m.questionInput, cmd = m.questionInput.Update(msg)
			return m, cmd
		}
	}

	// グローバルキー
	switch key {
	case "ctrl+c":
		m.quiting = true
		return m, nil
	case "?":
		m.showHelp = true
		return m, nil
	case "r":
		// hub のアクセス URL を再発行する (hub 未登録なら hubreissued でエラーが返る)。
		m.decide(Msg{Type: "hubreissue"})
		return m, nil
	case "tab":
		m.activeTab = (m.activeTab + 1) % 3
		if m.activeTab == tabLogs {
			m.unreadLogs = 0
		}
		return m, nil
	case "shift+tab":
		m.activeTab = (m.activeTab + 2) % 3
		if m.activeTab == tabLogs {
			m.unreadLogs = 0
		}
		return m, nil
	}

	// タブごとのキー
	switch m.activeTab {
	case tabPending:
		if len(m.pending) == 0 {
			switch key {
			case "1":
				m.activeTab = tabPending
			case "2":
				m.activeTab = tabLogs
				m.unreadLogs = 0
			case "3":
				m.activeTab = tabHistory
			case "q", "Q":
				m.quiting = true
			}
			return m, nil
		}

		// 複数申請がある場合のキュー移動
		if len(m.pending) > 1 {
			switch key {
			case "up", "k", "left", "h":
				if m.selectedPending > 0 {
					m.selectedPending--
				}
				return m, nil
			case "down", "j", "right", "l":
				if m.selectedPending < len(m.pending)-1 {
					m.selectedPending++
				}
				return m, nil
			}
		}

		r := m.pending[m.selectedPending]
		switch r.Type {
		case "notice":
			if r.NoticeInteractive && len(r.NoticeInputs) > 0 {
				switch key {
				case "a", "A", "q", "Q", "enter":
					next, cmd := m.startNoticeAnswer(r)
					return next, cmd
				}
			}
		case "clip":
			switch key {
			case "y", "Y":
				m.decide(Msg{Type: "clipdecide", ID: r.ID, Status: access.Approved})
			case "n", "N":
				m.decide(Msg{Type: "clipdecide", ID: r.ID, Status: access.Denied})
			}
		case "prrequest":
			switch key {
			case "y", "Y":
				m.decide(Msg{Type: "prdecide", ID: r.ID, Status: access.Approved})
			case "n", "N":
				m.decide(Msg{Type: "prdecide", ID: r.ID, Status: access.Denied})
			case "q", "Q":
				m.asking = true
				m.questionInput.Reset()
				m.questionInput.Focus()
				return m, textinput.Blink
			}
		case "dockerrequest":
			switch key {
			case "y", "Y":
				m.decide(Msg{Type: "dockerdecide", ID: r.ID, Status: access.Approved})
			case "n", "N":
				m.decide(Msg{Type: "dockerdecide", ID: r.ID, Status: access.Denied})
			}
		case "batchrequest":
			if r.BatchMetadata {
				switch key {
				case "y", "Y", "1", "s", "S", "2":
					// メタデータ参照は run 単位の許可しかない。
					m.decide(Msg{Type: "batchdecide", ID: r.ID, Status: access.Approved, Kind: access.Session, BatchRevision: r.BatchRevision})
				case "n", "N", "d", "D":
					m.decide(Msg{Type: "batchdecide", ID: r.ID, Status: access.Denied, BatchRevision: r.BatchRevision})
				}
				return m, nil
			}
			switch key {
			case "y", "Y", "1":
				m.decide(Msg{Type: "batchdecide", ID: r.ID, Status: access.Approved, Kind: access.Once, BatchRevision: r.BatchRevision})
			case "s", "S", "2":
				// ダイアログに含まれるエコシステムの取得をこの run 中まとめて許可する。
				m.decide(Msg{Type: "batchdecide", ID: r.ID, Status: access.Approved, Kind: access.Session, BatchRevision: r.BatchRevision})
			case "n", "N", "d", "D":
				m.decide(Msg{Type: "batchdecide", ID: r.ID, Status: access.Denied, BatchRevision: r.BatchRevision})
			}

		case "relaxrequest":
			switch key {
			case "1":
				m.decide(Msg{Type: "relaxdecide", ID: r.ID, Status: access.Approved, Kind: access.Once})
			case "2":
				m.decide(Msg{Type: "relaxdecide", ID: r.ID, Status: access.Approved, Kind: access.Session})
			case "d", "D":
				m.decide(Msg{Type: "relaxdecide", ID: r.ID, Status: access.Denied})
			case "q", "Q":
				m.asking = true
				m.questionInput.Reset()
				m.questionInput.Focus()
				return m, textinput.Blink
			}
		default: // request
			switch key {
			case "1":
				m.decide(Msg{Type: "decide", ID: r.ID, Status: access.Approved, Kind: access.Once})
			case "2":
				m.decide(Msg{Type: "decide", ID: r.ID, Status: access.Approved, Kind: access.Session})
			case "3":
				m.decide(Msg{Type: "decide", ID: r.ID, Status: access.Approved, Kind: access.Always})
			case "d", "D":
				m.decide(Msg{Type: "decide", ID: r.ID, Status: access.Denied})
			case "q", "Q":
				m.asking = true
				m.questionInput.Reset()
				m.questionInput.Focus()
				return m, textinput.Blink
			}
		}

	case tabLogs:
		switch key {
		case "1":
			m.activeTab = tabPending
		case "2":
			m.activeTab = tabLogs
		case "3":
			m.activeTab = tabHistory
		case "q", "Q":
			m.quiting = true
		case "up", "k":
			m.logViewport.LineUp(1)
			m.logAutoScroll = false
		case "down", "j":
			m.logViewport.LineDown(1)
			if m.logViewport.AtBottom() {
				m.logAutoScroll = true
			}
		case "pgup", "ctrl+u", "b":
			m.logViewport.HalfViewUp()
			m.logAutoScroll = false
		case "pgdown", "ctrl+d", "f":
			m.logViewport.HalfViewDown()
			if m.logViewport.AtBottom() {
				m.logAutoScroll = true
			}
		case "g", "home":
			m.logViewport.GotoTop()
			m.logAutoScroll = false
		case "G", "end":
			m.logViewport.GotoBottom()
			m.logAutoScroll = true
		}

	case tabHistory:
		switch key {
		case "1":
			m.activeTab = tabPending
		case "2":
			m.activeTab = tabLogs
			m.unreadLogs = 0
		case "3":
			m.activeTab = tabHistory
		case "q", "Q":
			m.quiting = true
		case "up", "k":
			if m.selectedHistory > 0 {
				m.selectedHistory--
			}
		case "down", "j":
			if m.selectedHistory < len(m.history)-1 {
				m.selectedHistory++
			}
		}
	}

	return m, nil
}

func (m model) handleMouseMsg(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	// 1. ホイール操作 (ログ閲覧、履歴閲覧、申請キュー閲覧)
	switch msg.Button {
	case tea.MouseButtonWheelUp:
		if m.activeTab == tabLogs {
			m.logViewport.LineUp(3)
			m.logAutoScroll = false
			return m, nil
		} else if m.activeTab == tabHistory {
			if m.selectedHistory > 0 {
				m.selectedHistory--
			}
			return m, nil
		} else if m.activeTab == tabPending && len(m.pending) > 1 {
			if m.selectedPending > 0 {
				m.selectedPending--
			}
			return m, nil
		}
		return m, nil

	case tea.MouseButtonWheelDown:
		if m.activeTab == tabLogs {
			m.logViewport.LineDown(3)
			if m.logViewport.AtBottom() {
				m.logAutoScroll = true
			}
			return m, nil
		} else if m.activeTab == tabHistory {
			if m.selectedHistory < len(m.history)-1 {
				m.selectedHistory++
			}
			return m, nil
		} else if m.activeTab == tabPending && len(m.pending) > 1 {
			if m.selectedPending < len(m.pending)-1 {
				m.selectedPending++
			}
			return m, nil
		}
		return m, nil
	}

	// 左クリック (Press) を処理
	if msg.Button != tea.MouseButtonLeft || msg.Action != tea.MouseActionPress {
		return m, nil
	}

	// 終了確認モーダル表示中
	if m.quiting {
		// [y] 終了する (左半分) / [n / Esc] キャンセル (右半分または枠外)
		if msg.X < m.width/2 {
			m.decide(Msg{Type: "quit"})
			return m, tea.Quit
		}
		m.quiting = false
		return m, nil
	}

	// ヘルプ表示中: 任意の場所をクリックで閉じる
	if m.showHelp {
		m.showHelp = false
		return m, nil
	}

	// URL 再発行の結果表示中: 任意の場所をクリックで閉じる
	if m.showHubURL {
		m.showHubURL = false
		return m, nil
	}

	// 質問入力中: 枠外クリックでキャンセル
	if m.asking {
		if msg.Y <= 1 || msg.Y >= m.height-2 {
			m.asking = false
			m.questionInput.Blur()
		}
		return m, nil
	}

	// ヘッダー行 (Y == 0) のクリック: タブ切り替え
	if msg.Y == 0 {
		return m.handleHeaderClick(msg.X)
	}

	// フッター行 (Y >= m.height - 1) のクリック
	if msg.Y >= m.height-1 {
		return m.handleFooterClick(msg.X)
	}

	// タブごとのクリック
	switch m.activeTab {
	case tabPending:
		return m.handlePendingClick(msg.X, msg.Y)
	case tabLogs:
		if msg.Y < m.height/2 {
			m.logViewport.LineUp(3)
			m.logAutoScroll = false
		} else {
			m.logViewport.LineDown(3)
			if m.logViewport.AtBottom() {
				m.logAutoScroll = true
			}
		}
		return m, nil
	case tabHistory:
		return m.handleHistoryClick(msg.Y)
	}

	return m, nil
}

func (m model) getHeaderTabBounds() (t1Start, t1End, t2Start, t2End, t3Start, t3End int) {
	titleWidth := lipgloss.Width(styleTitle.Render("quagent 承認コンソール"))

	pendingBadge := ""
	if len(m.pending) > 0 {
		pendingBadge = fmt.Sprintf(" (%d)", len(m.pending))
	}
	tab1W := lipgloss.Width(styleInactiveTab.Render("1: 承認待ち" + pendingBadge))

	logsBadge := ""
	if m.unreadLogs > 0 {
		logsBadge = fmt.Sprintf(" ●%d", m.unreadLogs)
	}
	tab2W := lipgloss.Width(styleInactiveTab.Render("2: ログ" + logsBadge))

	histBadge := ""
	if len(m.history) > 0 {
		histBadge = fmt.Sprintf(" (%d)", len(m.history))
	}
	tab3W := lipgloss.Width(styleInactiveTab.Render("3: 履歴" + histBadge))

	t1Start = titleWidth + 3
	t1End = t1Start + tab1W
	t2Start = t1End + 1
	t2End = t2Start + tab2W
	t3Start = t2End + 1
	t3End = t3Start + tab3W
	return
}

func (m model) handleHeaderClick(x int) (tea.Model, tea.Cmd) {
	t1Start, t1End, t2Start, t2End, t3Start, t3End := m.getHeaderTabBounds()

	if x >= t1Start && x <= t1End {
		m.activeTab = tabPending
	} else if x >= t2Start && x <= t2End {
		m.activeTab = tabLogs
		m.unreadLogs = 0
	} else if x >= t3Start && x <= t3End {
		m.activeTab = tabHistory
	}
	return m, nil
}

func (m model) handleFooterClick(x int) (tea.Model, tea.Cmd) {
	if x <= 16 {
		m.activeTab = (m.activeTab + 1) % 3
		if m.activeTab == tabLogs {
			m.unreadLogs = 0
		}
		return m, nil
	}

	if x >= m.width-10 {
		m.quiting = true
		return m, nil
	} else if x >= m.width-24 {
		m.showHelp = true
		return m, nil
	}

	return m, nil
}

func (m model) handlePendingClick(x, y int) (tea.Model, tea.Cmd) {
	if len(m.pending) == 0 {
		return m, nil
	}

	// 複数申請があるときのキュー切り替え (カード上部)
	if len(m.pending) > 1 && y <= 2 {
		if x < 20 {
			if m.selectedPending > 0 {
				m.selectedPending--
			} else {
				m.selectedPending = len(m.pending) - 1
			}
		} else {
			if m.selectedPending < len(m.pending)-1 {
				m.selectedPending++
			} else {
				m.selectedPending = 0
			}
		}
		return m, nil
	}

	r := m.pending[m.selectedPending]
	switch r.Type {
	case "notice":
		if r.NoticeInteractive && len(r.NoticeInputs) > 0 {
			next, cmd := m.startNoticeAnswer(r)
			return next, cmd
		}
	case "clip":
		// [y] コピー許可    [n] 拒否
		if x < 22 {
			m.decide(Msg{Type: "clipdecide", ID: r.ID, Status: access.Approved})
		} else {
			m.decide(Msg{Type: "clipdecide", ID: r.ID, Status: access.Denied})
		}
	case "prrequest":
		// [y] 承認して push    [n] 拒否    [q] 質問を返す
		wY := lipgloss.Width("[y] 承認して push") + 4
		wN := wY + lipgloss.Width("[n] 拒否") + 4
		switch {
		case x < wY:
			m.decide(Msg{Type: "prdecide", ID: r.ID, Status: access.Approved})
		case x < wN:
			m.decide(Msg{Type: "prdecide", ID: r.ID, Status: access.Denied})
		default:
			m.asking = true
			m.questionInput.Reset()
			m.questionInput.Focus()
			return m, textinput.Blink
		}
	case "dockerrequest":
		// [y] 承認して取得    [n] 拒否
		if x < 24 {
			m.decide(Msg{Type: "dockerdecide", ID: r.ID, Status: access.Approved})
		} else {
			m.decide(Msg{Type: "dockerdecide", ID: r.ID, Status: access.Denied})
		}
	case "batchrequest":
		if r.BatchMetadata {
			// [y] この run 中許可    [n] 拒否
			wAllow := lipgloss.Width(batchBtnMetadataAllow) + 4
			if x < wAllow {
				m.decide(Msg{Type: "batchdecide", ID: r.ID, Status: access.Approved, Kind: access.Session, BatchRevision: r.BatchRevision})
			} else {
				m.decide(Msg{Type: "batchdecide", ID: r.ID, Status: access.Denied, BatchRevision: r.BatchRevision})
			}
			return m, nil
		}
		// [y] 承認して取得    [s] この run 中まとめて許可    [n] 拒否
		wAllow := lipgloss.Width(batchBtnAllow) + 4
		wSession := wAllow + lipgloss.Width(batchBtnSession) + 4
		switch {
		case x < wAllow:
			m.decide(Msg{Type: "batchdecide", ID: r.ID, Status: access.Approved, Kind: access.Once, BatchRevision: r.BatchRevision})
		case x < wSession:
			m.decide(Msg{Type: "batchdecide", ID: r.ID, Status: access.Approved, Kind: access.Session, BatchRevision: r.BatchRevision})
		default:
			m.decide(Msg{Type: "batchdecide", ID: r.ID, Status: access.Denied, BatchRevision: r.BatchRevision})
		}

	case "relaxrequest":
		// [1] 今回のみ (5分)    [2] セッション許可    [d] 拒否    [q] 質問を返す
		switch {
		case x < 22:
			m.decide(Msg{Type: "relaxdecide", ID: r.ID, Status: access.Approved, Kind: access.Once})
		case x < 44:
			m.decide(Msg{Type: "relaxdecide", ID: r.ID, Status: access.Approved, Kind: access.Session})
		case x < 56:
			m.decide(Msg{Type: "relaxdecide", ID: r.ID, Status: access.Denied})
		default:
			m.asking = true
			m.questionInput.Reset()
			m.questionInput.Focus()
			return m, textinput.Blink
		}
	default: // request
		// [1] 今回のみ (5分)    [2] セッション許可    [3] 恒久許可    [d] 拒否    [q] 質問を返す
		switch {
		case x < 22:
			m.decide(Msg{Type: "decide", ID: r.ID, Status: access.Approved, Kind: access.Once})
		case x < 44:
			m.decide(Msg{Type: "decide", ID: r.ID, Status: access.Approved, Kind: access.Session})
		case x < 58:
			m.decide(Msg{Type: "decide", ID: r.ID, Status: access.Approved, Kind: access.Always})
		case x < 70:
			m.decide(Msg{Type: "decide", ID: r.ID, Status: access.Denied})
		default:
			m.asking = true
			m.questionInput.Reset()
			m.questionInput.Focus()
			return m, textinput.Blink
		}
	}

	return m, nil
}

func (m model) handleHistoryClick(y int) (tea.Model, tea.Cmd) {
	if len(m.history) == 0 {
		return m, nil
	}
	idx := max(0, y-2)
	if idx < len(m.history) {
		m.selectedHistory = idx
	}
	return m, nil
}

func (m model) View() string {
	if !m.ready || m.width <= 0 || m.height <= 0 {
		return "初期化中..."
	}

	header := m.renderHeader()
	footer := m.renderFooter()

	availHeight := max(1, m.height-2)

	var content string
	switch {
	case m.quiting:
		content = m.renderQuitModal(availHeight)
	case m.showHelp:
		content = m.renderHelpModal(availHeight)
	case m.showHubURL:
		content = m.renderHubURLModal(availHeight)
	case m.noticeAnswering:
		content = m.renderNoticeAnswerCard(availHeight)
	case m.asking:
		content = m.renderAskingCard(availHeight)
	case m.activeTab == tabPending:
		content = m.renderPendingTab(availHeight)
	case m.activeTab == tabLogs:
		content = m.renderLogsTab()
	case m.activeTab == tabHistory:
		content = m.renderHistoryTab(availHeight)
	}

	content = strings.TrimRight(content, "\n")
	var contentLines []string
	if content != "" {
		contentLines = strings.Split(content, "\n")
	}

	padTop := 0
	rem := availHeight - len(contentLines)
	if rem > 0 && m.activeTab != tabLogs {
		if rem >= 2 {
			padTop = 1
		}
	}

	// 画面全体の行数を厳密に m.height 行に整える
	lines := make([]string, 0, m.height)

	// 1. ヘッダー (Y = 0)
	lines = append(lines, fitLine(header, m.width))

	// 2. コンテンツ領域 (合計 availHeight 行)
	for i := 0; i < padTop; i++ {
		lines = append(lines, "\x1b[K")
	}
	for _, cl := range contentLines {
		if len(lines) < m.height-1 {
			lines = append(lines, fitLine(cl, m.width))
		}
	}
	for len(lines) < m.height-1 {
		lines = append(lines, "\x1b[K")
	}

	// 3. フッター (最下行 Y = m.height - 1)
	if m.height >= 2 {
		lines = append(lines, fitLine(footer, m.width))
	}

	if len(lines) > m.height {
		lines = lines[:m.height]
	}

	return strings.Join(lines, "\n")
}

func fitLine(s string, maxWidth int) string {
	w := lipgloss.Width(s)
	if maxWidth > 0 && w > maxWidth {
		s = truncateRunes(s, maxWidth)
	}
	return s + "\x1b[K"
}

func (m model) renderHeader() string {
	title := styleTitle.Render("quagent 承認コンソール")

	t1Start, t1End, t2Start, t2End, t3Start, t3End := m.getHeaderTabBounds()
	isHeaderHover := m.mouseIn && m.mouseY == 0

	// タブ表示
	pendingBadge := ""
	if len(m.pending) > 0 {
		pendingBadge = fmt.Sprintf(" (%d)", len(m.pending))
	}
	tab1Text := "1: 承認待ち" + pendingBadge
	var tab1 string
	t1Hover := isHeaderHover && m.mouseX >= t1Start && m.mouseX <= t1End
	if m.activeTab == tabPending {
		if t1Hover {
			tab1 = styleActiveTabHover.Render(tab1Text)
		} else {
			tab1 = styleActiveTab.Render(tab1Text)
		}
	} else {
		if t1Hover {
			tab1 = styleInactiveTabHover.Render(tab1Text)
		} else {
			tab1 = styleInactiveTab.Render(tab1Text)
		}
	}

	logsBadge := ""
	if m.unreadLogs > 0 {
		logsBadge = fmt.Sprintf(" ●%d", m.unreadLogs)
	}
	tab2Text := "2: ログ" + logsBadge
	var tab2 string
	t2Hover := isHeaderHover && m.mouseX >= t2Start && m.mouseX <= t2End
	if m.activeTab == tabLogs {
		if t2Hover {
			tab2 = styleActiveTabHover.Render(tab2Text)
		} else {
			tab2 = styleActiveTab.Render(tab2Text)
		}
	} else {
		if t2Hover {
			tab2 = styleInactiveTabHover.Render(tab2Text)
		} else {
			tab2 = styleInactiveTab.Render(tab2Text)
		}
	}

	histBadge := ""
	if len(m.history) > 0 {
		histBadge = fmt.Sprintf(" (%d)", len(m.history))
	}
	tab3Text := "3: 履歴" + histBadge
	var tab3 string
	t3Hover := isHeaderHover && m.mouseX >= t3Start && m.mouseX <= t3End
	if m.activeTab == tabHistory {
		if t3Hover {
			tab3 = styleActiveTabHover.Render(tab3Text)
		} else {
			tab3 = styleActiveTab.Render(tab3Text)
		}
	} else {
		if t3Hover {
			tab3 = styleInactiveTabHover.Render(tab3Text)
		} else {
			tab3 = styleInactiveTab.Render(tab3Text)
		}
	}

	tabs := lipgloss.JoinHorizontal(lipgloss.Top, tab1, " ", tab2, " ", tab3)

	connStatus := lipgloss.NewStyle().Foreground(colSuccess).Render("● 接続中")
	if !m.connected {
		connStatus = lipgloss.NewStyle().Foreground(colWarning).Render("○ 再接続待機")
	}

	space := max(1, m.width-lipgloss.Width(title)-lipgloss.Width(tabs)-lipgloss.Width(connStatus)-3)
	return lipgloss.JoinHorizontal(lipgloss.Top, title, "   ", tabs, strings.Repeat(" ", space), connStatus)
}

func (m model) renderActionButtons(r Msg, isHoverRow bool) string {
	switch r.Type {
	case "notice":
		if r.NoticeInteractive && len(r.NoticeInputs) > 0 {
			btn := "[a] 回答"
			if isHoverRow {
				return styleBtnHoverCyan.Render(btn)
			}
			return styleKey.Render(btn)
		}
		return styleDim("通知のみ (回答不要)")
	case "clip":
		// [y] コピー許可    [n] 拒否
		btnY := "[y] コピー許可"
		btnN := "[n] 拒否"
		var strY, strN string
		if isHoverRow && m.mouseX < 22 {
			strY = styleBtnHoverSuccess.Render(btnY)
		} else {
			strY = styleKey.Render(btnY)
		}
		if isHoverRow && m.mouseX >= 22 {
			strN = styleBtnHoverDanger.Render(btnN)
		} else {
			strN = styleKey.Render(btnN)
		}
		return strY + "    " + strN

	case "prrequest":
		// [y] 承認して push    [n] 拒否    [q] 質問を返す
		btnY := "[y] 承認して push"
		btnN := "[n] 拒否"
		btnQ := "[q] 質問を返す"
		wY := lipgloss.Width(btnY) + 4
		wN := wY + lipgloss.Width(btnN) + 4
		var strY, strN, strQ string
		if isHoverRow && m.mouseX < wY {
			strY = styleBtnHoverSuccess.Render(btnY)
		} else {
			strY = styleKey.Render(btnY)
		}
		if isHoverRow && m.mouseX >= wY && m.mouseX < wN {
			strN = styleBtnHoverDanger.Render(btnN)
		} else {
			strN = styleKey.Render(btnN)
		}
		if isHoverRow && m.mouseX >= wN {
			strQ = styleBtnHoverMagenta.Render(btnQ)
		} else {
			strQ = styleKey.Render(btnQ)
		}
		return strY + "    " + strN + "    " + strQ

	case "dockerrequest":
		// [y] 承認して取得    [n] 拒否
		btnY := "[y] 承認して取得"
		btnN := "[n] 拒否"
		var strY, strN string
		if isHoverRow && m.mouseX < 24 {
			strY = styleBtnHoverSuccess.Render(btnY)
		} else {
			strY = styleKey.Render(btnY)
		}
		if isHoverRow && m.mouseX >= 24 {
			strN = styleBtnHoverDanger.Render(btnN)
		} else {
			strN = styleKey.Render(btnN)
		}
		return strY + "    " + strN

	case "batchrequest":
		if r.BatchMetadata {
			// [y] この run 中許可    [n] 拒否
			wAllow := lipgloss.Width(batchBtnMetadataAllow) + 4
			var strY, strN string
			if isHoverRow && m.mouseX < wAllow {
				strY = styleBtnHoverSuccess.Render(batchBtnMetadataAllow)
			} else {
				strY = styleKey.Render(batchBtnMetadataAllow)
			}
			if isHoverRow && m.mouseX >= wAllow {
				strN = styleBtnHoverDanger.Render(batchBtnMetadataDeny)
			} else {
				strN = styleKey.Render(batchBtnMetadataDeny)
			}
			return strY + "    " + strN
		}
		// [y] 承認して取得    [s] この run 中まとめて許可    [n] 拒否
		wAllow := lipgloss.Width(batchBtnAllow) + 4
		wSession := wAllow + lipgloss.Width(batchBtnSession) + 4
		var strY, strS, strN string
		if isHoverRow && m.mouseX < wAllow {
			strY = styleBtnHoverSuccess.Render(batchBtnAllow)
		} else {
			strY = styleKey.Render(batchBtnAllow)
		}
		if isHoverRow && m.mouseX >= wAllow && m.mouseX < wSession {
			strS = styleBtnHoverSuccess.Render(batchBtnSession)
		} else {
			strS = styleKey.Render(batchBtnSession)
		}
		if isHoverRow && m.mouseX >= wSession {
			strN = styleBtnHoverDanger.Render(batchBtnDeny)
		} else {
			strN = styleKey.Render(batchBtnDeny)
		}
		return strY + "    " + strS + "    " + strN

	case "relaxrequest":
		// [1] 今回のみ (5分)    [2] セッション許可    [d] 拒否    [q] 質問を返す
		btn1 := "[1] 今回のみ (5分)"
		btn2 := "[2] セッション許可"
		btnD := "[d] 拒否"
		btnQ := "[q] 質問を返す"
		var s1, s2, sd, sq string
		if isHoverRow && m.mouseX < 22 {
			s1 = styleBtnHoverSuccess.Render(btn1)
		} else {
			s1 = styleKey.Render(btn1)
		}
		if isHoverRow && m.mouseX >= 22 && m.mouseX < 44 {
			s2 = styleBtnHoverSuccess.Render(btn2)
		} else {
			s2 = styleKey.Render(btn2)
		}
		if isHoverRow && m.mouseX >= 44 && m.mouseX < 56 {
			sd = styleBtnHoverDanger.Render(btnD)
		} else {
			sd = styleKey.Render(btnD)
		}
		if isHoverRow && m.mouseX >= 56 {
			sq = styleBtnHoverMagenta.Render(btnQ)
		} else {
			sq = styleKey.Render(btnQ)
		}
		return s1 + "    " + s2 + "    " + sd + "    " + sq

	default: // request
		// [1] 今回のみ (5分)    [2] セッション許可    [3] 恒久許可    [d] 拒否    [q] 質問を返す
		btn1 := "[1] 今回のみ (5分)"
		btn2 := "[2] セッション許可"
		btn3 := "[3] 恒久許可"
		btnD := "[d] 拒否"
		btnQ := "[q] 質問を返す"
		var s1, s2, s3, sd, sq string
		if isHoverRow && m.mouseX < 22 {
			s1 = styleBtnHoverSuccess.Render(btn1)
		} else {
			s1 = styleKey.Render(btn1)
		}
		if isHoverRow && m.mouseX >= 22 && m.mouseX < 44 {
			s2 = styleBtnHoverSuccess.Render(btn2)
		} else {
			s2 = styleKey.Render(btn2)
		}
		if isHoverRow && m.mouseX >= 44 && m.mouseX < 58 {
			s3 = styleBtnHoverSuccess.Render(btn3)
		} else {
			s3 = styleKey.Render(btn3)
		}
		if isHoverRow && m.mouseX >= 58 && m.mouseX < 70 {
			sd = styleBtnHoverDanger.Render(btnD)
		} else {
			sd = styleKey.Render(btnD)
		}
		if isHoverRow && m.mouseX >= 70 {
			sq = styleBtnHoverMagenta.Render(btnQ)
		} else {
			sq = styleKey.Render(btnQ)
		}
		return s1 + "    " + s2 + "    " + s3 + "    " + sd + "    " + sq
	}
}

func (m model) renderPendingTab(availHeight int) string {
	cardWidth := max(24, m.width-4)
	if len(m.pending) == 0 {
		padV := 0
		if availHeight >= 5 {
			padV = 1
		}
		box := lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(colDim).
			Padding(padV, 2).
			Width(max(10, cardWidth-6)).
			Render("✓ 承認待ちの申請はありません (エージェントが作業中)")
		return box
	}

	r := m.pending[m.selectedPending]

	var sb strings.Builder
	if len(m.pending) > 1 {
		sb.WriteString(fmt.Sprintf(styleDim("申請キュー [%d/%d]  (↑/↓ で選択)\n"), m.selectedPending+1, len(m.pending)))
	}

	cardHeader := ""
	switch r.Type {
	case "notice":
		state := "通知"
		if r.NoticeInteractive && len(r.NoticeInputs) > 0 {
			state = "回答待ち"
		}
		cardHeader = fmt.Sprintf(styleBadge.Foreground(colWarning).Render("━━ opencode: %s (%s) ━━"),
			Sanitize(noticeKindLabel(r.NoticeKind)), state)
	case "clip":
		cardHeader = fmt.Sprintf(styleBadge.Foreground(colWarning).Render("━━ クリップボード書込 #%d (%d バイト) ━━ 期限: %s"), r.ID, r.Size, Sanitize(r.Deadline))
	case "prrequest":
		cardHeader = fmt.Sprintf(styleBadge.Foreground(colSuccess).Render("━━ PR 作成承認 #%d ━━ 期限: %s"), r.ID, Sanitize(r.Deadline))
	case "dockerrequest":
		cardHeader = fmt.Sprintf(styleBadge.Foreground(colCyan).Render("━━ Docker イメージ取得承認 #%d ━━ 期限: %s"), r.ID, Sanitize(r.Deadline))
	case "batchrequest":
		if r.BatchMetadata {
			cardHeader = fmt.Sprintf(styleBadge.Foreground(colCyan).Render("━━ メタデータ参照の承認 (%s) #%d ━━ 期限: %s"), r.BatchEcosystem, r.ID, Sanitize(r.Deadline))
		} else {
			cardHeader = fmt.Sprintf(styleBadge.Foreground(colCyan).Render("━━ パッケージ一括取得承認 (%s) #%d ━━ 期限: %s"), r.BatchEcosystem, r.ID, Sanitize(r.Deadline))
		}
	case "relaxrequest":
		cardHeader = fmt.Sprintf(styleBadge.Foreground(colMagenta).Render("━━ HTTP緩和申請 #%d ━━ 期限: %s"), r.ID, Sanitize(r.Deadline))
	default:
		cardHeader = fmt.Sprintf(styleBadge.Foreground(colCyan).Render("━━ ドメイン接続申請 #%d ━━ 期限: %s"), r.ID, Sanitize(r.Deadline))
	}
	sb.WriteString(cardHeader + "\n")

	switch r.Type {
	case "notice":
		for _, f := range r.NoticeFields {
			text := Sanitize(f.Text)
			if f.Label != "" {
				sb.WriteString(fmt.Sprintf("%s %s\n", styleLabel.Render(Sanitize(f.Label)+":"), text))
			} else {
				sb.WriteString(text + "\n")
			}
		}
		if r.NoticeInteractive && len(r.NoticeInputs) > 0 {
			sb.WriteString(styleDim("回答項目:\n"))
			for _, in := range r.NoticeInputs {
				line := noticeInputSummary(in)
				sb.WriteString("  - " + Sanitize(line) + "\n")
			}
		} else {
			sb.WriteString(styleDim("この通知には回答しません。\n"))
		}
	case "clip":
		sb.WriteString(Sanitize(r.Text) + "\n")
	case "prrequest":
		if r.Repo != "" {
			sb.WriteString(fmt.Sprintf("%s %s\n", styleLabel.Render("リポジトリ:"), Sanitize(r.Repo)))
		}
		sb.WriteString(fmt.Sprintf("%s %s → %s\n", styleLabel.Render("ブランチ:"), Sanitize(r.Branch), Sanitize(r.Base)))
		if r.FromBranch != "" {
			sb.WriteString(fmt.Sprintf("%s %s\n", styleLabel.Render("起動元ブランチ:"), Sanitize(r.FromBranch)))
		}
		if r.Draft != nil {
			state := "解除して通常の PR にする"
			if *r.Draft {
				state = "ドラフトとして作成・維持する"
			}
			sb.WriteString(fmt.Sprintf("%s %s\n", styleLabel.Render("ドラフト:"), state))
		}
		sb.WriteString(fmt.Sprintf("%s %s\n", styleLabel.Render("タイトル:"), Sanitize(r.Title)))
		// 本文が空のまま作ると、何を変えた PR か読めない。空を黙って隠さず明示する。
		if b := strings.TrimSpace(r.Body); b == "" {
			sb.WriteString(fmt.Sprintf("%s %s\n", styleLabel.Render("本文:"), styleLabel.Render("(なし)")))
		} else if availHeight >= 8 {
			sb.WriteString(fmt.Sprintf("%s\n%s\n", styleLabel.Render("本文:"), Sanitize(truncateRunes(b, 500))))
		}
		if note := strings.TrimSpace(r.Note); note != "" {
			sb.WriteString(fmt.Sprintf("%s %s\n", styleLabel.Render("備考:"), Sanitize(note)))
		}
	case "dockerrequest":
		sb.WriteString(fmt.Sprintf("%s %s\n", styleLabel.Render("レジストリ:"), Sanitize(r.DockerRegistry)))
		sb.WriteString(fmt.Sprintf("%s %s\n", styleLabel.Render("イメージ名:"), Sanitize(r.DockerRepository)))
		sb.WriteString(fmt.Sprintf("%s %s\n", styleLabel.Render("タグ/参照:"), Sanitize(r.DockerReference)))

	case "batchrequest":
		if r.BatchMetadata {
			sb.WriteString(fmt.Sprintf("%s %s\n", styleLabel.Render("エコシステム:"), Sanitize(r.BatchEcosystem)))
			sb.WriteString("依存関係を解決するため、上流レジストリへパッケージ情報を問い合わせます。\n")
			sb.WriteString("取得したパッケージ名は承認コンソールのログに残ります。\n")
			sb.WriteString("許可すると、この run のあいだ同じエコシステムのメタデータ参照を確認なしで行います。\n")
			break
		}
		sb.WriteString(fmt.Sprintf("%s %s (%d 個)\n", styleLabel.Render("エコシステム:"), Sanitize(r.BatchEcosystem), len(r.BatchItems)))
		sb.WriteString(fmt.Sprintf("%s\n", styleLabel.Render("対象パッケージ:")))
		mixed := strings.Contains(r.BatchEcosystem, ", ")
		for _, item := range r.BatchItems {
			prefix := ""
			if mixed && item.Ecosystem != "" {
				prefix = "[" + Sanitize(item.Ecosystem) + "] "
			}
			if item.Version != "" {
				sb.WriteString(fmt.Sprintf("    - %s%s (%s)\n", prefix, Sanitize(item.Name), Sanitize(item.Version)))
			} else {
				sb.WriteString(fmt.Sprintf("    - %s%s\n", prefix, Sanitize(item.Name)))
			}
		}

	case "relaxrequest":
		sb.WriteString(fmt.Sprintf("%s %s\n", styleLabel.Render("対象ホスト:"), Sanitize(r.RelaxHost)))
		if len(r.RelaxHeaders) > 0 {
			sb.WriteString(fmt.Sprintf("%s %s\n", styleLabel.Render("許可ヘッダ:"), Sanitize(strings.Join(r.RelaxHeaders, ", "))))
		}
		if len(r.RelaxMethods) > 0 {
			sb.WriteString(fmt.Sprintf("%s %s\n", styleLabel.Render("許可メソッド:"), Sanitize(strings.Join(r.RelaxMethods, ", "))))
		}
		if r.AllowBody {
			sb.WriteString(fmt.Sprintf("%s 許可\n", styleLabel.Render("ボディ送信:")))
		}
		sb.WriteString(fmt.Sprintf("%s %s\n", styleLabel.Render("申請理由:"), Sanitize(r.Reason)))
	default:
		sb.WriteString(fmt.Sprintf("%s %s\n", styleLabel.Render("対象ドメイン:"), Sanitize(strings.Join(r.Domains, ", "))))
		sb.WriteString(fmt.Sprintf("%s %s\n", styleLabel.Render("申請理由:"), Sanitize(r.Reason)))
	}

	// アクション行のホバー判定 (カード内下部にあるとき)
	isHoverRow := m.mouseIn && (m.mouseY >= 4 && m.mouseY < m.height-1)
	actions := m.renderActionButtons(r, isHoverRow)

	if availHeight >= 8 {
		sb.WriteString("\n" + actions)
	} else {
		sb.WriteString(actions)
	}

	return styleCard.Width(max(10, cardWidth-4)).Render(sb.String())
}

func (m model) renderLogsTab() string {
	scrollHint := "[最新]"
	if !m.logAutoScroll {
		scrollHint = "[過去ログ閲覧中: G で最新へ]"
	}
	header := fmt.Sprintf(styleDim("ログ一覧 (%d 件)  %s  [↑/↓/PgUp/PgDn スクロール]"), len(m.logs), scrollHint)
	return header + "\n" + m.logViewport.View()
}

func (m model) renderHistoryTab(availHeight int) string {
	cardWidth := max(24, m.width-4)
	if len(m.history) == 0 {
		padV := 0
		if availHeight >= 5 {
			padV = 1
		}
		return lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(colDim).
			Padding(padV, 2).
			Width(max(10, cardWidth-6)).
			Render("まだ決着した申請はありません")
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf(styleDim("決着履歴 (%d 件)  [↑/↓ で選択]\n"), len(m.history)))

	maxItems := max(1, availHeight-1)
	for i, h := range m.history {
		if i >= maxItems {
			sb.WriteString(styleDim(fmt.Sprintf("... 他 %d 件省略\n", len(m.history)-maxItems)))
			break
		}

		cursor := "  "
		if i == m.selectedHistory {
			cursor = "▶ "
		}

		statusColor := colSuccess
		if strings.Contains(h.Result, "拒否") || strings.Contains(h.Result, "時間切れ") {
			statusColor = colDanger
		} else if strings.Contains(h.Result, "質問") {
			statusColor = colCyan
		}

		line := fmt.Sprintf("%s%s #%-2d [%s] %-30s → %s",
			cursor,
			h.SettledAt.Format("15:04:05"),
			h.ID,
			h.Type,
			truncateRunes(Sanitize(h.Target), 30),
			lipgloss.NewStyle().Bold(true).Foreground(statusColor).Render(Sanitize(h.Result)),
		)

		isRowHover := m.mouseIn && (m.mouseY == i+2 || m.mouseY == i+3)
		if isRowHover {
			line = lipgloss.NewStyle().Background(styleHoverBg).Render(line)
		}

		sb.WriteString(line + "\n")
	}

	return sb.String()
}

func noticeKindLabel(kind string) string {
	switch strings.TrimSpace(kind) {
	case "question":
		return "質問"
	case "websearch":
		return "Web 検索の許可"
	default:
		return "入力待ち"
	}
}

func noticeInputSummary(in NoticeInput) string {
	label := strings.TrimSpace(in.Label)
	if label == "" {
		label = strings.TrimSpace(in.Key)
	}
	typ := strings.TrimSpace(in.Type)
	if typ == "" {
		typ = "string"
	}
	var parts []string
	parts = append(parts, label+" ("+typ+")")
	if in.Required {
		parts = append(parts, "必須")
	}
	if in.Multiple {
		parts = append(parts, "複数")
	}
	if len(in.Options) > 0 {
		hints := make([]string, 0, len(in.Options))
		for i, opt := range in.Options {
			label := strings.TrimSpace(opt.Label)
			val := strings.TrimSpace(opt.Value)
			if label == "" {
				label = val
			}
			if val == "" {
				val = label
			}
			if label != "" && label != val {
				hints = append(hints, fmt.Sprintf("%d:%s(%s)", i+1, label, val))
			} else if val != "" {
				hints = append(hints, fmt.Sprintf("%d:%s", i+1, val))
			}
		}
		if len(hints) > 0 {
			parts = append(parts, "選択肢: "+strings.Join(hints, " / "))
		}
	}
	if in.Custom {
		parts = append(parts, "自由入力可")
	}
	return strings.Join(parts, " ")
}

func noticeHistoryTarget(r Msg) string {
	label := "opencode: " + noticeKindLabel(r.NoticeKind)
	var parts []string
	for _, f := range r.NoticeFields {
		text := strings.TrimSpace(f.Text)
		if text == "" {
			continue
		}
		if f.Label != "" {
			text = f.Label + ": " + text
		}
		parts = append(parts, text)
		if len(parts) >= 2 {
			break
		}
	}
	if len(parts) == 0 {
		return label
	}
	return label + " — " + strings.Join(parts, " / ")
}

func (m *model) updateNoticeAnswerPrompt() {
	inputs := m.noticeAnswerMsg.NoticeInputs
	if m.noticeAnswerIndex < 0 || m.noticeAnswerIndex >= len(inputs) {
		m.questionInput.Placeholder = defaultQuestionPlaceholder
		return
	}
	in := inputs[m.noticeAnswerIndex]
	label := strings.TrimSpace(in.Label)
	if label == "" {
		label = strings.TrimSpace(in.Key)
	}
	hint := label
	typ := strings.TrimSpace(in.Type)
	switch {
	case len(in.Options) > 0:
		parts := make([]string, 0, len(in.Options))
		for i, opt := range in.Options {
			l := strings.TrimSpace(opt.Label)
			v := strings.TrimSpace(opt.Value)
			if l == "" {
				l = v
			}
			if v == "" {
				v = l
			}
			if l != "" && l != v {
				parts = append(parts, fmt.Sprintf("%d:%s(%s)", i+1, l, v))
			} else if v != "" {
				parts = append(parts, fmt.Sprintf("%d:%s", i+1, v))
			}
		}
		hint += " [" + strings.Join(parts, " / ") + "]"
	case typ == "boolean":
		hint += " (true / false)"
	case typ == "number":
		hint += " (数値)"
	case typ == "integer":
		hint += " (整数)"
	case typ == "multiselect":
		hint += " (カンマ区切り)"
	}
	if in.Required {
		hint += " *"
	}
	hint = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(hint)
	m.questionInput.Placeholder = truncateRunes(Sanitize(hint), 200)
}

func (m model) startNoticeAnswer(r Msg) (model, tea.Cmd) {
	if r.Type != "notice" || !r.NoticeInteractive || len(r.NoticeInputs) == 0 {
		return m, nil
	}
	m.noticeAnswering = true
	m.noticeAnswerMsg = r
	m.noticeAnswerIndex = 0
	m.noticeAnswerRaw = map[string]string{}
	m.questionInput.Reset()
	m.updateNoticeAnswerPrompt()
	m.questionInput.Focus()
	return m, textinput.Blink
}

func (m *model) cancelNoticeAnswer() {
	m.noticeAnswering = false
	m.noticeAnswerMsg = Msg{}
	m.noticeAnswerIndex = 0
	m.noticeAnswerRaw = nil
	m.questionInput.Reset()
	m.questionInput.Placeholder = defaultQuestionPlaceholder
	m.questionInput.Blur()
}

func (m model) renderNoticeAnswerCard(availHeight int) string {
	var sb strings.Builder
	inputs := m.noticeAnswerMsg.NoticeInputs
	idx := m.noticeAnswerIndex
	if idx < 0 {
		idx = 0
	}
	sb.WriteString(styleTitle.Render(fmt.Sprintf("opencode に回答 (%d/%d)", min(idx+1, len(inputs)), len(inputs))) + "\n\n")
	if idx < len(inputs) {
		in := inputs[idx]
		label := strings.TrimSpace(in.Label)
		if label == "" {
			label = strings.TrimSpace(in.Key)
		}
		sb.WriteString(styleLabel.Render(Sanitize(label)) + "\n")
		if len(in.Options) > 0 {
			for i, opt := range in.Options {
				l := strings.TrimSpace(opt.Label)
				v := strings.TrimSpace(opt.Value)
				if l == "" {
					l = v
				}
				if v == "" {
					v = l
				}
				line := fmt.Sprintf("%d) %s", i+1, l)
				if l != v {
					line += " (" + v + ")"
				}
				if opt.Description != "" {
					line += " — " + strings.TrimSpace(opt.Description)
				}
				sb.WriteString(styleDim(Sanitize(truncateRunes(line, 120))) + "\n")
			}
		}
		sb.WriteString("\n")
	}
	sb.WriteString(m.questionInput.View() + "\n\n")
	action := "次へ"
	if idx+1 >= len(inputs) {
		action = "送信"
	}
	sb.WriteString(styleDim(fmt.Sprintf("[Enter] %s    [Esc] キャンセル", action)))
	padV := 0
	if availHeight >= 7 {
		padV = 1
	}
	modalWidth := max(24, m.width-6)
	return styleModal.Padding(padV, 2).Width(max(10, modalWidth-6)).Render(sb.String())
}

func (m model) renderAskingCard(availHeight int) string {
	var sb strings.Builder
	sb.WriteString(styleTitle.Render("エージェントへの質問を入力") + "\n\n")
	sb.WriteString(m.questionInput.View() + "\n\n")
	sb.WriteString(styleDim("[Enter] 送信    [Esc] キャンセル"))
	padV := 0
	if availHeight >= 7 {
		padV = 1
	}
	modalWidth := max(24, m.width-6)
	return styleModal.Padding(padV, 2).Width(max(10, modalWidth-6)).Render(sb.String())
}

func (m model) renderQuitModal(availHeight int) string {
	var sb strings.Builder
	sb.WriteString(styleTitle.Render("VM を破棄して終了しますか?") + "\n\n")

	isQuitHover := m.mouseIn && m.mouseY >= 2 && m.mouseY <= m.height-3
	var btnY, btnN string
	if isQuitHover && m.mouseX < m.width/2 {
		btnY = styleBtnHoverDanger.Render("[y] 終了する")
	} else {
		btnY = styleKey.Render("[y] 終了する")
	}

	if isQuitHover && m.mouseX >= m.width/2 {
		btnN = styleBtnHoverDim.Render("[n / Esc] キャンセル")
	} else {
		btnN = styleDim("[n / Esc] キャンセル")
	}

	sb.WriteString(btnY + "    " + btnN)
	padV := 0
	if availHeight >= 6 {
		padV = 1
	}
	modalWidth := max(24, m.width-6)
	return styleModal.Padding(padV, 2).Width(max(10, modalWidth-6)).Render(sb.String())
}

func (m model) renderHelpModal(availHeight int) string {
	var sb strings.Builder
	sb.WriteString(styleTitle.Render("quagent 承認コンソール ヘルプ") + "\n\n")
	sb.WriteString("Tab / Shift+Tab   タブ切り替え (承認待ち / ログ / 履歴)\n")
	sb.WriteString("1 / 2 / 3         各タブへ直接ジャンプ\n")
	sb.WriteString("↑ / ↓ / j / k     キュー/履歴選択、ログスクロール\n")
	sb.WriteString("g / G             ログの先頭/末尾(最新)へジャンプ\n")
	sb.WriteString("1, 2, 3, d, q     承認待ちの判断アクション\n")
	sb.WriteString("y / n             クリップボード/PR/Docker の許可・拒否\n")
	sb.WriteString("a                 通知フォームに回答\n")
	sb.WriteString("s                 パッケージをこの run 中まとめて許可\n")
	sb.WriteString("r                 hub のアクセス URL を再発行\n")
	sb.WriteString("Q / Ctrl+C        VM を破棄して終了確認\n\n")
	sb.WriteString(styleDim("任意のキーまたは Esc で閉じる"))
	padV := 0
	if availHeight >= 12 {
		padV = 1
	}
	modalWidth := max(24, m.width-6)
	return styleModal.Padding(padV, 2).Width(max(10, modalWidth-6)).Render(sb.String())
}

// renderHubURLModal は再発行したアクセス URL を表示する。
func (m model) renderHubURLModal(availHeight int) string {
	var sb strings.Builder
	sb.WriteString(styleTitle.Render("hub のアクセス URL を再発行しました") + "\n\n")
	sb.WriteString("新しい端末のブラウザで次を開いてください:\n")
	sb.WriteString(lipgloss.NewStyle().Foreground(colCyan).Render(Sanitize(m.hubURL)) + "\n\n")
	sb.WriteString(styleDim("ワンタイム URL です。既存の端末はそのまま使えます。\n任意のキーまたは Esc で閉じる"))
	padV := 0
	if availHeight >= 8 {
		padV = 1
	}
	modalWidth := max(24, m.width-6)
	return styleModal.Padding(padV, 2).Width(max(10, modalWidth-6)).Render(sb.String())
}

func (m model) renderFooter() string {
	isFooterHover := m.mouseIn && m.mouseY == m.height-1

	// 左側: [Tab] タブ切替 + コンテキストヒント
	var leftParts []string
	tabText := "[Tab] タブ切替"
	if isFooterHover && m.mouseX <= 16 {
		leftParts = append(leftParts, styleBtnHoverDim.Render(tabText))
	} else {
		leftParts = append(leftParts, styleFooter.Render(tabText))
	}
	leftParts = append(leftParts, styleFooter.Render("[r] URL再発行"))

	if m.activeTab == tabPending && len(m.pending) > 0 {
		leftParts = append(leftParts, styleFooter.Render("[1/2/3/d/q/y/n/a] 判定・回答"))
	} else if m.activeTab == tabLogs {
		leftParts = append(leftParts, styleFooter.Render("[↑/↓/G] ログ閲覧"))
	} else if m.activeTab == tabHistory {
		leftParts = append(leftParts, styleFooter.Render("[↑/↓] 履歴閲覧"))
	}

	leftStr := strings.Join(leftParts, "  ")

	// 右側: [?] ヘルプ    [Q] 終了
	helpText := "[?] ヘルプ"
	quitText := "[Q] 終了"

	var helpStr, quitStr string
	if isFooterHover && m.mouseX >= m.width-24 && m.mouseX < m.width-10 {
		helpStr = styleBtnHoverCyan.Render(helpText)
	} else {
		helpStr = styleFooter.Render(helpText)
	}

	if isFooterHover && m.mouseX >= m.width-10 {
		quitStr = styleBtnHoverDanger.Render(quitText)
	} else {
		quitStr = styleFooter.Render(quitText)
	}

	rightStr := helpStr + "  " + quitStr

	space := max(1, m.width-lipgloss.Width(leftStr)-lipgloss.Width(rightStr))
	return leftStr + strings.Repeat(" ", space) + rightStr
}

func styleDim(s string) string {
	return lipgloss.NewStyle().Foreground(colDim).Render(s)
}

// RunClient は tmux のペインで動く承認 UI。本体との接続が切れたらつなぎ直す。
func RunClient(sock string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("承認コンソールが異常終了: %v\n%s", r, debug.Stack())
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			_ = os.WriteFile(filepath.Join(filepath.Dir(sock), "console.err"), []byte(err.Error()), 0o600)
			fmt.Fprint(os.Stderr, "Enter で閉じる")
			_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		}
	}()

	m := newModel(sock)
	// ホバー表示 (タブ・ボタン・履歴行の下線や背景のマーキング) には、ボタンを
	// 押していないときのマウス移動も要る。CellMotion では押下中の移動しか
	// 届かないので、AllMotion (1003) で常時受け取る。
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseAllMotion())

	quitCh := make(chan struct{})
	defer close(quitCh)

	go runSocketWorker(sock, m.outChan, m.eventChan, quitCh)

	_, err = p.Run()
	return err
}

func runSocketWorker(sock string, outChan <-chan Msg, eventChan chan<- tea.Msg, quitCh <-chan struct{}) {
	for {
		select {
		case <-quitCh:
			return
		default:
		}

		if _, err := os.Stat(sock); err != nil {
			select {
			case eventChan <- socketTerminatedMsg{}:
			case <-quitCh:
			}
			return
		}

		conn, err := net.Dial("unix", sock)
		if err != nil {
			select {
			case eventChan <- socketDisconnectedMsg{}:
			case <-quitCh:
			}
			time.Sleep(time.Second)
			continue
		}

		enc := json.NewEncoder(conn)
		if err := enc.Encode(Msg{Type: "ui"}); err != nil {
			conn.Close()
			time.Sleep(time.Second)
			continue
		}

		select {
		case eventChan <- socketConnectedMsg{}:
		case <-quitCh:
			conn.Close()
			return
		}

		done := make(chan struct{})
		// 送信ルーチン
		go func() {
			for {
				select {
				case <-done:
					return
				case <-quitCh:
					return
				case msg, ok := <-outChan:
					if !ok {
						return
					}
					_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
					if err := enc.Encode(msg); err != nil {
						conn.Close()
						return
					}
				}
			}
		}()

		// 受信ルーチン
		dec := json.NewDecoder(conn)
		for {
			var m Msg
			if err := dec.Decode(&m); err != nil {
				break
			}
			select {
			case eventChan <- socketMsg(m):
			case <-quitCh:
				return
			}
		}

		close(done)
		conn.Close()

		select {
		case eventChan <- socketDisconnectedMsg{}:
		case <-quitCh:
			return
		}

		time.Sleep(time.Second)
	}
}

// Sanitize は VM 側が決められる文字列 (理由、DNS の名前など) を端末に出せる形にする。
// 制御文字 (エスケープシーケンスで表示を偽装したり、クリップボードを書き換えたり
// できる) と、文字の向きを入れ替える Unicode 文字を \u 表記にする。改行は残す。
func Sanitize(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteRune(r)
		case r == '\t':
			b.WriteString("    ")
		case unicode.IsControl(r), r == utf8.RuneError,
			r == 0x061C, // ARABIC LETTER MARK (書字方向を入れ替える)
			r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069, r == 0x200E, r == 0x200F:
			fmt.Fprintf(&b, "\\u%04x", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// truncateRunes は s を最大 n ルーンに切り、切ったら末尾に … を付ける。
func truncateRunes(s string, n int) string { return textutil.TruncateRunes(s, n, "…") }
