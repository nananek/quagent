package console

import "github.com/nananek/quagent/internal/access"

// DecisionOption は承認待ち画面が提示する判断の選択肢。サーバーが選べる判断を
// 決め、表示側はこれをそのまま並べる。
type DecisionOption struct {
	Status access.Status `json:"status"`
	Kind   access.Kind   `json:"kind,omitempty"`
	Label  string        `json:"label"`
	Style  string        `json:"style,omitempty"`
}

// DecisionOptionsFor は申請メッセージで選べる判断を返す。申請種別でなければ nil。
func DecisionOptionsFor(m Msg) []DecisionOption {
	switch m.Type {
	case "request":
		return []DecisionOption{
			{Status: access.Approved, Kind: access.Once, Label: "今回だけ", Style: "primary"},
			{Status: access.Approved, Kind: access.Session, Label: "このセッション中"},
			{Status: access.Approved, Kind: access.Always, Label: "今後ずっと"},
			{Status: access.Denied, Label: "拒否", Style: "danger"},
			{Status: access.Question, Label: "質問"},
		}
	case "relaxrequest":
		return []DecisionOption{
			{Status: access.Approved, Kind: access.Once, Label: "許可", Style: "primary"},
			{Status: access.Approved, Kind: access.Session, Label: "このセッション中"},
			{Status: access.Denied, Label: "拒否", Style: "danger"},
			{Status: access.Question, Label: "質問"},
		}
	case "prrequest":
		return []DecisionOption{
			{Status: access.Approved, Label: "作成", Style: "primary"},
			{Status: access.Denied, Label: "中止", Style: "danger"},
			{Status: access.Question, Label: "質問"},
		}
	case "dockerrequest":
		return []DecisionOption{
			{Status: access.Approved, Label: "取得", Style: "primary"},
			{Status: access.Denied, Label: "拒否", Style: "danger"},
		}
	case "batchrequest":
		if m.BatchMetadata {
			return []DecisionOption{
				{Status: access.Approved, Kind: access.Session, Label: "この run 中許可", Style: "primary"},
				{Status: access.Denied, Label: "拒否", Style: "danger"},
			}
		}
		return []DecisionOption{
			{Status: access.Approved, Kind: access.Once, Label: "取得", Style: "primary"},
			{Status: access.Approved, Kind: access.Session, Label: "この run 中まとめて許可"},
			{Status: access.Denied, Label: "拒否", Style: "danger"},
		}
	case "clip":
		return []DecisionOption{
			{Status: access.Approved, Label: "コピー", Style: "primary"},
			{Status: access.Denied, Label: "拒否", Style: "danger"},
		}
	}
	return nil
}

// decisionOptionVariants は申請種別ごとの提示バリアントの選択肢を返す。
func decisionOptionVariants(requestType string) [][]DecisionOption {
	if requestType == "batchrequest" {
		return [][]DecisionOption{
			DecisionOptionsFor(Msg{Type: requestType}),
			DecisionOptionsFor(Msg{Type: requestType, BatchMetadata: true}),
		}
	}
	return [][]DecisionOption{DecisionOptionsFor(Msg{Type: requestType})}
}

// DecisionKindAllowed は申請種別の提示バリアントのいずれかに (承認, 種類) の
// 選択肢があれば true を返す。
func DecisionKindAllowed(requestType string, kind access.Kind) bool {
	for _, opts := range decisionOptionVariants(requestType) {
		for _, opt := range opts {
			if opt.Status == access.Approved && opt.Kind == kind {
				return true
			}
		}
	}
	return false
}

// QuestionAllowedFor は申請種別の選択肢に質問が含まれるかを返す。
func QuestionAllowedFor(requestType string) bool {
	for _, opts := range decisionOptionVariants(requestType) {
		for _, opt := range opts {
			if opt.Status == access.Question {
				return true
			}
		}
	}
	return false
}

// MCPDecisionOptions は MCP の承認待ちで選べる判断を返す。
func MCPDecisionOptions() []DecisionOption {
	return []DecisionOption{
		{Status: access.Approved, Label: "承認する", Style: "primary"},
		{Status: access.Denied, Label: "拒否する", Style: "danger"},
		{Status: access.Question, Label: "質問"},
	}
}

// DecisionTypeFor は run の申請種別 -> 判断メッセージの種別を返す。
func DecisionTypeFor(requestType string) (string, bool) {
	switch requestType {
	case "request":
		return "decide", true
	case "relaxrequest":
		return "relaxdecide", true
	case "prrequest":
		return "prdecide", true
	case "dockerrequest":
		return "dockerdecide", true
	case "batchrequest":
		return "batchdecide", true
	case "clip":
		return "clipdecide", true
	case "notice":
		return "noticeanswer", true
	}
	return "", false
}
