package notifyhub

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
)

const (
	customIDPrefix      = "qg:v2:"
	maxEmbedTitleRunes  = 250
	maxEmbedDescription = 3900
	maxModalAnswerRunes = console.MaxNoticeAnswerRunes
	// maxCardMessages は本文を分割して投稿するときの最大通数 (1 枚のカードは
	// メイン + 続き 3 通まで)。分割を選ばなければ 1 通に収まるよう省略する。
	maxCardMessages = 4
)

// コードブロックのフェンスと、分割した続きのメッセージの見出し。
const (
	codeFenceOpen            = "```\n"
	codeFenceClose           = "\n```"
	splitContinuationHeading = "**続き**\n"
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
	Type       int                `json:"type"`
	Components []discordComponent `json:"components"`
}

// discordComponent はボタン (type 2) と文字列セレクトメニュー (type 3) の両方を表す。
type discordComponent struct {
	Type        int                   `json:"type"`
	Style       int                   `json:"style,omitempty"`
	Label       string                `json:"label,omitempty"`
	CustomID    string                `json:"custom_id,omitempty"`
	URL         string                `json:"url,omitempty"`
	Placeholder string                `json:"placeholder,omitempty"`
	MinValues   int                   `json:"min_values,omitempty"`
	MaxValues   int                   `json:"max_values,omitempty"`
	Options     []discordSelectOption `json:"options,omitempty"`
}

type discordSelectOption struct {
	Label       string `json:"label"`
	Value       string `json:"value"`
	Description string `json:"description,omitempty"`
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
	case "a", "s", "w", "d", "q", "m", "f", "v":
		return req, parts[1], true
	default:
		return "", "", false
	}
}

func supportsQuestion(kind string) bool {
	switch kind {
	case "request", "relaxrequest", "prrequest", "mcplaunch", "mcpterminate":
		return true
	}
	return false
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
	case "mcplaunch":
		return "quagent: run の起動 (MCP)"
	case "mcpterminate":
		return "quagent: セッションの終了 (MCP)"
	default:
		return "quagent: 承認"
	}
}

// noticeFieldHeading は VM 由来の項目見出しを 1 行の Markdown テキストへ整える。
// 見出しは writeHeading が ** で囲むため、改行や Markdown 記号で別の見出しを
// 偽装できないよう無害化する。
func noticeFieldHeading(label string) string {
	label = strings.ReplaceAll(label, "\r\n", " ")
	label = strings.ReplaceAll(label, "\n", " ")
	label = strings.ReplaceAll(label, "\r", " ")
	label = strings.TrimSpace(label)
	if label == "" {
		return "項目"
	}
	var b strings.Builder
	for _, r := range label {
		switch r {
		case '\\', '*', '_', '`', '~':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// approvalTitleFor はメッセージの表示に使う見出しを返す。承認不要の通知は
// 種別ではなく NoticeKind で見出しを変える。
func approvalTitleFor(kind string, m console.Msg) string {
	if kind == "notice" {
		switch m.NoticeKind {
		case "question":
			return "opencode: 質問"
		case "websearch":
			return "opencode: Web 検索"
		default:
			return "opencode: 入力待ち"
		}
	}
	return approvalTitle(kind)
}

// approvalCardMeta は承認カードの本文に重ねる実行環境の情報。
type approvalCardMeta struct {
	// Repo は run が開いているリポジトリ (origin の URL や owner/repo)。
	// 空なら SessionID をフォールバックに使う。
	Repo string
	// SessionID は Repo が登録されていないときの表示に使う。
	SessionID string
	// DeadlineUnix は期限の UNIX 秒。0 なら Msg.DeadlineUnix を使う。
	DeadlineUnix int64
	// Settled は決着後のカードかどうか。相対時刻が過去になるので、
	// 決着後は絶対表示だけにする。
	Settled bool
}

func renderApprovalBody(m console.Msg) string {
	return renderApprovalBodyWithMeta(m, approvalCardMeta{DeadlineUnix: m.DeadlineUnix})
}

func renderApprovalBodyWithMeta(m console.Msg, meta approvalCardMeta) string {
	var b strings.Builder
	if repo := approvalCardRepo(m, meta); repo != "" {
		writeCodeSection(&b, "リポジトリ", repo)
	}
	switch m.Type {
	case "request":
		if len(m.Domains) > 0 {
			// 接続先ドメインは 1 行に 1 つ並べる。
			writeCodeSection(&b, "ドメイン", strings.Join(m.Domains, "\n"))
		}
		writeTextSection(&b, "理由", m.Reason)
	case "relaxrequest":
		writeCodeSection(&b, "ホスト", m.RelaxHost)
		if len(m.RelaxHeaders) > 0 {
			writeCodeSection(&b, "ヘッダ", strings.Join(m.RelaxHeaders, "\n"))
		}
		if len(m.RelaxMethods) > 0 {
			writeCodeSection(&b, "メソッド", strings.Join(m.RelaxMethods, "\n"))
		}
		if m.AllowBody {
			writeTextSection(&b, "リクエスト本文", "許可")
		}
		writeTextSection(&b, "理由", m.Reason)
	case "prrequest":
		if m.Repo != "" && strings.TrimSpace(meta.Repo) != "" &&
			strings.TrimSpace(meta.Repo) != strings.TrimSpace(m.Repo) {
			writeCodeSection(&b, "対象リポジトリ", m.Repo)
		}
		branch := strings.TrimSpace(m.Branch)
		if base := strings.TrimSpace(m.Base); base != "" {
			if branch != "" {
				branch += " → " + base
			} else {
				branch = base
			}
		}
		writeCodeSection(&b, "ブランチ", branch)
		writeCodeSection(&b, "起動元ブランチ", strings.TrimSpace(m.FromBranch))
		writeTextSection(&b, "タイトル", m.Title)
		if m.Draft != nil {
			if *m.Draft {
				writeTextSection(&b, "ドラフト", "作成して維持")
			} else {
				writeTextSection(&b, "ドラフト", "解除")
			}
		}
		writeTextSection(&b, "本文", m.Body)
		writeTextSection(&b, "備考", m.Note)
	case "dockerrequest":
		image := fmt.Sprintf("%s/%s:%s", m.DockerRegistry, m.DockerRepository, m.DockerReference)
		writeCodeSection(&b, "イメージ", image)
	case "batchrequest":
		writeCodeSection(&b, "エコシステム", m.BatchEcosystem)
		if m.BatchMetadata {
			writeTextSection(&b, "対象", "パッケージのメタデータ参照")
		} else if len(m.BatchItems) == 0 {
			writeTextSection(&b, "パッケージ", "0 件")
		} else {
			lines := make([]string, 0, len(m.BatchItems))
			for _, it := range m.BatchItems {
				lines = append(lines, strings.TrimSpace(it.Ecosystem+" "+it.Name+" "+it.Version))
			}
			writeCodeSection(&b, fmt.Sprintf("パッケージ (%d 件)", len(m.BatchItems)), strings.Join(lines, "\n"))
		}
	case "mcplaunch", "mcpterminate":
		writeTextSection(&b, "概要", m.Reason)
		if strings.TrimSpace(m.Text) != "" {
			writeTextSection(&b, "詳細", m.Text)
		}
	case "clip":
		writeTextSection(&b, "サイズ", fmt.Sprintf("%d バイト", m.Size))
		// プレビューは任意のクリップボード内容なので、``` を含んでいても
		// コードブロックを壊さないよう見出し＋平文で出す。
		writeTextSection(&b, "プレビュー", m.Text)
	case "notice":
		for _, f := range m.NoticeFields {
			writeTextSection(&b, noticeFieldHeading(f.Label), f.Text)
		}
		if len(m.NoticeFields) == 0 && strings.TrimSpace(m.Text) != "" {
			writeTextSection(&b, "内容", m.Text)
		}
	default:
		if m.Text != "" {
			b.WriteString(strings.TrimRight(m.Text, "\n"))
			b.WriteString("\n")
		}
	}
	if isDeadlineKind(m.Type) {
		deadline := meta.DeadlineUnix
		if deadline == 0 {
			deadline = m.DeadlineUnix
		}
		writeDeadlineSection(&b, deadline, meta.Settled)
	}
	return b.String()
}

func approvalCardRepo(m console.Msg, meta approvalCardMeta) string {
	repo := strings.TrimSpace(meta.Repo)
	if repo == "" && m.Type == "prrequest" {
		repo = strings.TrimSpace(m.Repo)
	}
	if repo != "" {
		return repo
	}
	if id := strings.TrimSpace(meta.SessionID); id != "" {
		return "未登録 (セッション: " + id + ")"
	}
	return ""
}

func isDeadlineKind(kind string) bool {
	switch kind {
	case "request", "relaxrequest", "prrequest", "dockerrequest", "batchrequest", "clip", "mcplaunch", "mcpterminate":
		return true
	}
	return false
}

func writeHeading(b *strings.Builder, heading string) {
	if b.Len() > 0 {
		b.WriteString("\n")
	}
	b.WriteString("**")
	b.WriteString(heading)
	b.WriteString("**\n")
}

func writeCodeSection(b *strings.Builder, heading, content string) {
	content = strings.TrimRight(content, "\n")
	if content == "" {
		return
	}
	writeHeading(b, heading)
	b.WriteString("```\n")
	b.WriteString(content)
	b.WriteString("\n```\n")
}

func writeTextSection(b *strings.Builder, heading, text string) {
	text = strings.TrimRight(text, "\n")
	if strings.TrimSpace(text) == "" {
		return
	}
	writeHeading(b, heading)
	b.WriteString(text)
	b.WriteString("\n")
}

// writeDeadlineSection は Discord の時刻マークアップで期限を出す。
// 未決のあいだは相対表示 (<t:UNIX:R>) を主に使い、絶対表示 (<t:UNIX:f>) を
// 併記する。決着後は相対表示が過去になって紛らわしいので絶対表示だけにする。
func writeDeadlineSection(b *strings.Builder, unix int64, settled bool) {
	if unix <= 0 {
		return
	}
	writeHeading(b, "期限")
	if settled {
		fmt.Fprintf(b, "<t:%d:f>\n", unix)
		return
	}
	fmt.Fprintf(b, "<t:%d:R> (<t:%d:f>)\n", unix, unix)
}

func buildButtons(kind, requestID string) []discordActionRow {
	return buildButtonsFor(kind, requestID, false)
}

// buildButtonsFor は承認カードのボタンを組み立てる。batchMetadata が true の
// ときだけバッチのメタデータ参照カードとして「このセッション」承認と拒否を出す
// (メタデータ参照は run 単位の許可しかなく、コンソールも今回のみは出さない)。
func buildButtonsFor(kind, requestID string, batchMetadata bool) []discordActionRow {
	// 承認不要の通知にはボタンを付けない。
	if kind == "notice" {
		return []discordActionRow{}
	}
	// Discord のコンポーネント行は 5 ボタンまで。request の 5 ボタンが
	// ちょうど収まるよう、承認スコープは種別ごとに絞る (コンソールと同じ)。
	var buttons []discordComponent
	switch kind {
	case "request":
		buttons = []discordComponent{
			{Type: 2, Style: 3, Label: "承認（今回のみ）", CustomID: customID(requestID, "a")},
			{Type: 2, Style: 3, Label: "承認（このセッション）", CustomID: customID(requestID, "s")},
			{Type: 2, Style: 1, Label: "承認（以後確認しない）", CustomID: customID(requestID, "w")},
			{Type: 2, Style: 4, Label: "拒否", CustomID: customID(requestID, "d")},
		}
	case "relaxrequest":
		buttons = []discordComponent{
			{Type: 2, Style: 3, Label: "承認（今回のみ）", CustomID: customID(requestID, "a")},
			{Type: 2, Style: 3, Label: "承認（このセッション）", CustomID: customID(requestID, "s")},
			{Type: 2, Style: 4, Label: "拒否", CustomID: customID(requestID, "d")},
		}
	case "batchrequest":
		if batchMetadata {
			buttons = []discordComponent{
				{Type: 2, Style: 3, Label: "承認（このセッション）", CustomID: customID(requestID, "s")},
				{Type: 2, Style: 4, Label: "拒否", CustomID: customID(requestID, "d")},
			}
		} else {
			buttons = []discordComponent{
				{Type: 2, Style: 3, Label: "承認（今回のみ）", CustomID: customID(requestID, "a")},
				{Type: 2, Style: 3, Label: "承認（このセッション）", CustomID: customID(requestID, "s")},
				{Type: 2, Style: 4, Label: "拒否", CustomID: customID(requestID, "d")},
			}
		}
	default:
		buttons = []discordComponent{
			{Type: 2, Style: 3, Label: "承認", CustomID: customID(requestID, "a")},
			{Type: 2, Style: 4, Label: "拒否", CustomID: customID(requestID, "d")},
		}
	}
	if supportsQuestion(kind) {
		buttons = append(buttons, discordComponent{Type: 2, Style: 2, Label: "質問", CustomID: customID(requestID, "q")})
	}
	return []discordActionRow{{Type: 1, Components: buttons}}
}

// buildNoticeButtons は承認不要の通知に付ける操作部品を返す。回答を受け付ける
// 通知だけ「回答」ボタンを付け、選択肢付きの単一項目にはセレクトメニューも添える。
func buildNoticeButtons(msg console.Msg, requestID string) []discordActionRow {
	if !msg.NoticeInteractive || len(msg.NoticeInputs) == 0 || len(msg.NoticeInputs) > maxNoticeModalInputs {
		return []discordActionRow{}
	}
	var rows []discordActionRow
	if sel, ok := buildNoticeSelect(msg, requestID); ok {
		rows = append(rows, discordActionRow{Type: 1, Components: []discordComponent{sel}})
	}
	rows = append(rows, discordActionRow{Type: 1, Components: []discordComponent{
		{Type: 2, Style: 1, Label: "回答", CustomID: customID(requestID, "f")},
	}})
	return rows
}

// buildNoticeSelect は選択肢付きの単一項目フォームに文字列セレクトメニューを
// 作る。選んだ値は選択肢の位置 (0 始まり) で送り、回答時に元の値へ戻す。
func buildNoticeSelect(msg console.Msg, requestID string) (discordComponent, bool) {
	if !msg.NoticeInteractive || len(msg.NoticeInputs) != 1 {
		return discordComponent{}, false
	}
	input := msg.NoticeInputs[0]
	typ := strings.TrimSpace(input.Type)
	if typ != "" && typ != "string" && typ != "multiselect" {
		return discordComponent{}, false
	}
	if len(input.Options) == 0 || len(input.Options) > 25 {
		return discordComponent{}, false
	}
	opts := make([]discordSelectOption, 0, len(input.Options))
	for i, opt := range input.Options {
		rawLabel := strings.TrimSpace(opt.Label)
		rawValue := strings.TrimSpace(opt.Value)
		if rawLabel == "" && rawValue == "" {
			continue
		}
		label := rawLabel
		if label == "" {
			label = rawValue
		}
		label = truncateRunesStrict(sanitizeNoticeModalText(label), 100)
		if label == "" {
			label = strconv.Itoa(i + 1)
		}
		so := discordSelectOption{Label: label, Value: strconv.Itoa(i)}
		if d := truncateRunesStrict(sanitizeNoticeModalText(opt.Description), 100); d != "" {
			so.Description = d
		}
		opts = append(opts, so)
	}
	if len(opts) == 0 {
		return discordComponent{}, false
	}
	placeholder := sanitizeNoticeModalText(input.Label)
	if placeholder == "" {
		placeholder = "選択してください"
	}
	maxValues := 1
	if typ == "multiselect" {
		maxValues = len(opts)
	}
	return discordComponent{
		Type:        3,
		CustomID:    customID(requestID, "v"),
		Placeholder: truncateRunesStrict(placeholder, 150),
		MinValues:   1,
		MaxValues:   maxValues,
		Options:     opts,
	}, true
}

func buildMessagePayload(kind string, msg console.Msg, requestID string, settled bool, settleMsg console.Msg) discordMessagePayload {
	return buildMessagePayloadWithMeta(kind, msg, requestID, settled, settleMsg, approvalCardMeta{
		DeadlineUnix: msg.DeadlineUnix,
		Settled:      settled,
	})
}

func buildMessagePayloadWithMeta(kind string, msg console.Msg, requestID string, settled bool, settleMsg console.Msg, meta approvalCardMeta) discordMessagePayload {
	meta.Settled = settled
	if meta.DeadlineUnix == 0 {
		meta.DeadlineUnix = msg.DeadlineUnix
	}
	title := approvalTitleFor(kind, msg)
	color := colorPending
	body := console.Sanitize(renderApprovalBodyWithMeta(msg, meta))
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
	} else if kind == "notice" {
		components = buildNoticeButtons(msg, requestID)
		body = truncateRunesStrict(body, maxEmbedDescription)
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

// buildMessagePayloadsWithMeta は承認カードのメッセージを組み立てる。既定
// (split=false) は 1 通に収まるよう省略し、省略記号と閉じフェンスで省略した
// ことを明示する。split=true のときは省略せず、収まらない本文を続きの
// メッセージへ分割する (本家 Discord のように 1 通の上限が硬い相手向けの
// オプション)。分割した続きにはボタンを付けず、決着時は本文と同じように
// 編集・削除して揃える。maxCardMessages を超える分は最後の通で省略する。
func buildMessagePayloadsWithMeta(kind string, msg console.Msg, requestID string, settled bool, settleMsg console.Msg, meta approvalCardMeta, split bool) []discordMessagePayload {
	if !split {
		return []discordMessagePayload{buildMessagePayloadWithMeta(kind, msg, requestID, settled, settleMsg, meta)}
	}
	meta.Settled = settled
	if meta.DeadlineUnix == 0 {
		meta.DeadlineUnix = msg.DeadlineUnix
	}
	title := approvalTitleFor(kind, msg)
	color := colorPending
	body := console.Sanitize(renderApprovalBodyWithMeta(msg, meta))
	suffix := ""
	if settled {
		result, c := settledResult(kind, settleMsg)
		suffix = "\n\n**結果:** " + console.Sanitize(result)
		color = c
	}
	firstLimit := maxEmbedDescription - utf8.RuneCountInString(suffix)
	restLimit := maxEmbedDescription - utf8.RuneCountInString(splitContinuationHeading)
	chunks := splitCardBody(body, firstLimit, restLimit, maxCardMessages)
	first := discordMessagePayload{
		Embeds: []approvalEmbed{{
			Title:       truncateRunesStrict(title, maxEmbedTitleRunes),
			Description: truncateRunesStrict(strings.TrimRight(chunks[0], "\n")+suffix, maxEmbedDescription),
			Color:       color,
		}},
		AllowedMentions: &discordAllowedMentions{Parse: []string{}},
	}
	if settled {
		first.Components = []discordActionRow{}
	} else if kind == "notice" {
		first.Components = buildNoticeButtons(msg, requestID)
	} else {
		first.Components = buildButtonsFor(kind, requestID, kind == "batchrequest" && msg.BatchMetadata)
	}
	payloads := []discordMessagePayload{first}
	for _, chunk := range chunks[1:] {
		payloads = append(payloads, discordMessagePayload{
			Embeds: []approvalEmbed{{
				Description: truncateRunesStrict(splitContinuationHeading+strings.TrimRight(chunk, "\n"), maxEmbedDescription),
				Color:       color,
			}},
			Components:      []discordActionRow{},
			AllowedMentions: &discordAllowedMentions{Parse: []string{}},
		})
	}
	return payloads
}

// splitCardBody は本文を上限ルーン数以下のチャンクへ分ける。コードブロックの
// 途中で切れるときは閉じフェンスを足し、続きのチャンクを開きフェンスで
// 始める。行境界を優先し、1 行だけで収まらないときはルーン単位で切る。
// maxChunks を超える分は最後のチャンクで省略する (省略記号で明示)。
func splitCardBody(body string, firstLimit, restLimit, maxChunks int) []string {
	if firstLimit <= 0 {
		firstLimit = 1
	}
	if restLimit <= 0 {
		restLimit = 1
	}
	if maxChunks < 1 {
		maxChunks = 1
	}
	if utf8.RuneCountInString(body) <= firstLimit {
		return []string{body}
	}
	var chunks []string
	rest := body
	inFence := false
	for len(rest) > 0 {
		limit := restLimit
		if len(chunks) == 0 {
			limit = firstLimit
		}
		prefix := ""
		if inFence {
			prefix = codeFenceOpen
		}
		prefixRunes := utf8.RuneCountInString(prefix)
		if len(chunks) == maxChunks-1 || utf8.RuneCountInString(prefix+rest) <= limit {
			// 最後のチャンクは残りをそのまま収めるか、省略して収める。
			chunks = append(chunks, truncateRunesStrict(prefix+rest, limit))
			break
		}
		text, remain, nextFence := cutCardChunk(rest, limit-prefixRunes, inFence)
		chunks = append(chunks, prefix+text)
		if remain == "" {
			break
		}
		rest = remain
		inFence = nextFence
	}
	if len(chunks) == 0 {
		return []string{""}
	}
	return chunks
}

// cutCardChunk は rest の先頭から lim ルーン以内に収まる断片を切り出す。
// コードブロックの途中で切れるときは閉じフェンスを足し、次へ続くフェンスの
// 状態を返す。行境界を優先し、1 行だけで収まらないときはルーン単位で切る。
func cutCardChunk(rest string, lim int, inFence bool) (text, remain string, nextFence bool) {
	if lim < 1 {
		lim = 1
	}
	var b strings.Builder
	used := 0
	cur := inFence
	pos := 0
	for pos < len(rest) {
		line := rest[pos:]
		if i := strings.IndexByte(line, '\n'); i >= 0 {
			line = line[:i+1]
		}
		lineRunes := utf8.RuneCountInString(line)
		next := cur
		if isFenceLine(line) {
			next = !cur
		}
		need := used + lineRunes
		if next {
			need += utf8.RuneCountInString(codeFenceClose)
		}
		if need <= lim {
			b.WriteString(line)
			used += lineRunes
			cur = next
			pos += len(line)
			continue
		}
		if b.Len() == 0 && !isFenceLine(line) {
			// 1 行だけで上限を超えるので、収まる分だけルーン単位で切る。
			avail := lim - used
			if cur {
				avail -= utf8.RuneCountInString(codeFenceClose)
			}
			if avail > 0 {
				r := []rune(line)
				if avail > len(r) {
					avail = len(r)
				}
				piece := string(r[:avail])
				b.WriteString(piece)
				pos += len(piece)
			}
		}
		break
	}
	text = strings.TrimRight(b.String(), "\n")
	if cur {
		text += codeFenceClose
	}
	return text, rest[pos:], cur
}

// isFenceLine は行が Markdown のコードフェンス (``` で始まる行) かどうかを返す。
func isFenceLine(line string) bool {
	return strings.HasPrefix(strings.TrimLeft(line, " \t"), "```")
}

// truncateRunesStrict は s を最大 n ルーンに収める (省略記号を含めて n 以内)。
// コードブロックの途中で切れたときは ``` を閉じてから返す (Discord の
// Markdown がその後ろの本文を飲み込まないようにする)。
func truncateRunesStrict(s string, n int) string {
	if n <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	if n == 1 {
		return string(runes[:1])
	}
	cut := n - 1
	for cut > 0 {
		prefix := string(runes[:cut])
		suffix := "…"
		if strings.Count(prefix, "```")%2 == 1 {
			suffix = "…\n```"
		}
		if over := cut + utf8.RuneCountInString(suffix) - n; over > 0 {
			cut -= over
			continue
		}
		return prefix + suffix
	}
	return "…"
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
		case "notice":
			if m.NoticeStatus != "" {
				return m.NoticeStatus, colorApprove
			}
			return "完了", colorApprove
		default:
			return "承認", colorApprove
		}
	case access.Question:
		if m.Question != "" {
			return "質問を返した: " + m.Question, colorAsk
		}
		return "質問を返した", colorAsk
	case access.TimedOut:
		if kind == "notice" {
			if m.NoticeStatus != "" {
				return m.NoticeStatus, colorTimeout
			}
			return "期限切れ", colorTimeout
		}
		return "時間切れ (拒否扱い)", colorTimeout
	case access.Denied:
		if kind == "clip" && m.Text != "" {
			return m.Text, colorDeny
		}
		if kind == "notice" {
			if m.NoticeStatus != "" {
				return m.NoticeStatus, colorDeny
			}
			return "キャンセル", colorDeny
		}
		return "拒否", colorDeny
	default:
		if kind == "notice" && m.NoticeStatus != "" {
			return m.NoticeStatus, colorAsk
		}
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
