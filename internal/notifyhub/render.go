package notifyhub

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
)

const (
	customIDPrefix      = "qg:v2:"
	maxEmbedTitleRunes  = 250
	maxEmbedDescription = 3900
	maxModalAnswerRunes = 500
)

// Discord の埋め込み色。
const (
	colorPending = 0x3498db
	colorApprove = 0x2ecc71
	colorDeny    = 0xe74c3c
	colorAsk     = 0xf1c40f
	colorTimeout = 0x95a5a6
)

// discordMessagePayload は Bot が投稿・編集するメッセージ。
// components は空でも常に明示する (省略すると編集時にボタンが残る)。
type discordMessagePayload struct {
	Embeds          []approvalEmbed         `json:"embeds"`
	Components      []discordActionRow      `json:"components"`
	AllowedMentions *discordAllowedMentions `json:"allowed_mentions,omitempty"`
}

type approvalEmbed struct {
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	URL         string `json:"url,omitempty"`
	Color       int    `json:"color,omitempty"`
}

type discordActionRow struct {
	Type       int             `json:"type"`
	Components []discordButton `json:"components"`
}

type discordButton struct {
	Type     int    `json:"type"`
	Style    int    `json:"style"`
	Label    string `json:"label"`
	CustomID string `json:"custom_id,omitempty"`
	URL      string `json:"url,omitempty"`
}

type discordAllowedMentions struct {
	Parse []string `json:"parse"`
}

func customID(requestID, action string) string {
	return customIDPrefix + requestID + ":" + action
}

// parseCustomID は qg:v2:<request_id>:<action> を解析する。
func parseCustomID(id string) (requestID, action string, ok bool) {
	if !strings.HasPrefix(id, customIDPrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(id, customIDPrefix)
	parts := strings.Split(rest, ":")
	if len(parts) != 2 || parts[0] == "" || len(parts[1]) != 1 {
		return "", "", false
	}
	req := parts[0]
	if len(req) > 64 {
		return "", "", false
	}
	for _, r := range req {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') || r == '-' || r == '_') {
			return "", "", false
		}
	}
	switch parts[1] {
	case "a", "s", "w", "d", "q", "m":
		return req, parts[1], true
	default:
		return "", "", false
	}
}

func supportsQuestion(kind string) bool {
	return kind == "request" || kind == "relaxrequest"
}

func approvalTitle(kind string) string {
	switch kind {
	case "request":
		return "quagent: 接続先の申請"
	case "relaxrequest":
		return "quagent: ヘッダ緩和の申請"
	case "prrequest":
		return "quagent: PR 作成の承認"
	case "dockerrequest":
		return "quagent: Docker イメージの取得"
	case "batchrequest":
		return "quagent: パッケージ取得の承認"
	case "clip":
		return "quagent: クリップボードへの書き込み"
	default:
		return "quagent: 承認"
	}
}

func renderApprovalBody(m console.Msg) string {
	var b strings.Builder
	switch m.Type {
	case "request":
		fmt.Fprintf(&b, "ドメイン: %s\n理由: %s\n期限: %s", strings.Join(m.Domains, ", "), m.Reason, m.Deadline)
	case "relaxrequest":
		fmt.Fprintf(&b, "ホスト: %s\n", m.RelaxHost)
		if len(m.RelaxHeaders) > 0 {
			fmt.Fprintf(&b, "ヘッダ: %s\n", strings.Join(m.RelaxHeaders, ", "))
		}
		if len(m.RelaxMethods) > 0 {
			fmt.Fprintf(&b, "メソッド: %s\n", strings.Join(m.RelaxMethods, ", "))
		}
		if m.AllowBody {
			b.WriteString("リクエスト本文: 許可\n")
		}
		fmt.Fprintf(&b, "理由: %s\n期限: %s", m.Reason, m.Deadline)
	case "prrequest":
		if m.Repo != "" {
			fmt.Fprintf(&b, "リポジトリ: %s\n", m.Repo)
		}
		fmt.Fprintf(&b, "ブランチ: %s → %s\nタイトル: %s", m.Branch, m.Base, m.Title)
		if m.Draft != nil {
			if *m.Draft {
				b.WriteString("\nドラフトとして作成・維持")
			} else {
				b.WriteString("\nドラフトを解除")
			}
		}
		if strings.TrimSpace(m.Body) != "" {
			fmt.Fprintf(&b, "\n本文:\n%s", m.Body)
		}
		fmt.Fprintf(&b, "\n期限: %s", m.Deadline)
	case "dockerrequest":
		fmt.Fprintf(&b, "イメージ: %s/%s:%s\n期限: %s", m.DockerRegistry, m.DockerRepository, m.DockerReference, m.Deadline)
	case "batchrequest":
		if m.BatchMetadata {
			fmt.Fprintf(&b, "[%s] メタデータ参照\n期限: %s", m.BatchEcosystem, m.Deadline)
		} else {
			fmt.Fprintf(&b, "[%s] %d 件\n", m.BatchEcosystem, len(m.BatchItems))
			for _, it := range m.BatchItems {
				fmt.Fprintf(&b, "- %s %s %s\n", it.Ecosystem, it.Name, it.Version)
			}
			fmt.Fprintf(&b, "期限: %s", m.Deadline)
		}
	case "clip":
		fmt.Fprintf(&b, "サイズ: %d バイト\nプレビュー:\n%s", m.Size, m.Text)
	default:
		b.WriteString(m.Text)
	}
	return b.String()
}

func buildButtons(kind, requestID string) []discordActionRow {
	return buildButtonsFor(kind, requestID, false)
}

// buildButtonsFor は承認カードのボタンを組み立てる。batchMetadata が true の
// ときだけバッチのメタデータ参照カードとして「このセッション」承認と拒否を出す
// (メタデータ参照は run 単位の許可しかなく、コンソールも今回のみは出さない)。
func buildButtonsFor(kind, requestID string, batchMetadata bool) []discordActionRow {
	// Discord のコンポーネント行は 5 ボタンまで。request の 5 ボタンが
	// ちょうど収まるよう、承認スコープは種別ごとに絞る (コンソールと同じ)。
	var buttons []discordButton
	switch kind {
	case "request":
		buttons = []discordButton{
			{Type: 2, Style: 3, Label: "承認（今回のみ）", CustomID: customID(requestID, "a")},
			{Type: 2, Style: 3, Label: "承認（このセッション）", CustomID: customID(requestID, "s")},
			{Type: 2, Style: 1, Label: "承認（以後確認しない）", CustomID: customID(requestID, "w")},
			{Type: 2, Style: 4, Label: "拒否", CustomID: customID(requestID, "d")},
		}
	case "relaxrequest":
		buttons = []discordButton{
			{Type: 2, Style: 3, Label: "承認（今回のみ）", CustomID: customID(requestID, "a")},
			{Type: 2, Style: 3, Label: "承認（このセッション）", CustomID: customID(requestID, "s")},
			{Type: 2, Style: 4, Label: "拒否", CustomID: customID(requestID, "d")},
		}
	case "batchrequest":
		if batchMetadata {
			buttons = []discordButton{
				{Type: 2, Style: 3, Label: "承認（このセッション）", CustomID: customID(requestID, "s")},
				{Type: 2, Style: 4, Label: "拒否", CustomID: customID(requestID, "d")},
			}
		} else {
			buttons = []discordButton{
				{Type: 2, Style: 3, Label: "承認（今回のみ）", CustomID: customID(requestID, "a")},
				{Type: 2, Style: 3, Label: "承認（このセッション）", CustomID: customID(requestID, "s")},
				{Type: 2, Style: 4, Label: "拒否", CustomID: customID(requestID, "d")},
			}
		}
	default:
		buttons = []discordButton{
			{Type: 2, Style: 3, Label: "承認", CustomID: customID(requestID, "a")},
			{Type: 2, Style: 4, Label: "拒否", CustomID: customID(requestID, "d")},
		}
	}
	if supportsQuestion(kind) {
		buttons = append(buttons, discordButton{Type: 2, Style: 2, Label: "質問", CustomID: customID(requestID, "q")})
	}
	return []discordActionRow{{Type: 1, Components: buttons}}
}

func buildMessagePayload(kind string, msg console.Msg, requestID string, settled bool, settleMsg console.Msg) discordMessagePayload {
	title := approvalTitle(kind)
	color := colorPending
	body := console.Sanitize(renderApprovalBody(msg))
	var components []discordActionRow
	if settled {
		components = []discordActionRow{}
		result, c := settledResult(kind, settleMsg)
		suffix := "\n\n**結果:** " + console.Sanitize(result)
		// 結果が本文の切り詰めで消えないよう、本文側を先に収める。
		maxBase := maxEmbedDescription - utf8.RuneCountInString(suffix)
		if maxBase < 1 {
			maxBase = 1
		}
		body = strings.TrimRight(truncateRunesStrict(body, maxBase), "\n")
		body = truncateRunesStrict(body+suffix, maxEmbedDescription)
		color = c
	} else {
		components = buildButtonsFor(kind, requestID, kind == "batchrequest" && msg.BatchMetadata)
		body = truncateRunesStrict(body, maxEmbedDescription)
	}
	return discordMessagePayload{
		Embeds: []approvalEmbed{{
			Title:       truncateRunesStrict(title, maxEmbedTitleRunes),
			Description: body,
			Color:       color,
		}},
		Components:      components,
		AllowedMentions: &discordAllowedMentions{Parse: []string{}},
	}
}

// truncateRunesStrict は s を最大 n ルーンに収める (省略記号を含めて n 以内)。
func truncateRunesStrict(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	if n == 1 {
		return string(r[:1])
	}
	return string(r[:n-1]) + "…"
}

func settledResult(kind string, m console.Msg) (string, int) {
	switch m.Status {
	case access.Approved:
		switch kind {
		case "request", "relaxrequest", "batchrequest":
			if m.Kind != "" {
				return "承認 (" + kindLabel(m.Kind) + ")", colorApprove
			}
			return "承認", colorApprove
		case "clip":
			if m.Text != "" {
				return m.Text, colorApprove
			}
			return "承認", colorApprove
		default:
			return "承認", colorApprove
		}
	case access.Question:
		if m.Question != "" {
			return "質問を返した: " + m.Question, colorAsk
		}
		return "質問を返した", colorAsk
	case access.TimedOut:
		return "時間切れ (拒否扱い)", colorTimeout
	case access.Denied:
		if kind == "clip" && m.Text != "" {
			return m.Text, colorDeny
		}
		return "拒否", colorDeny
	default:
		if m.Text != "" {
			return m.Text, colorDeny
		}
		return "決着", colorDeny
	}
}

func kindLabel(k access.Kind) string {
	switch k {
	case access.Once:
		return "今回のみ"
	case access.Session:
		return "このセッション"
	case access.Always:
		return "以後確認しない"
	default:
		return string(k)
	}
}
