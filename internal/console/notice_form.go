package console

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// MaxNoticeAnswerRunes は通知フォーム 1 項目の入力上限 (ルーン数)。
const MaxNoticeAnswerRunes = 500

// ParseNoticeAnswer は通知の入力仕様に沿って raw の回答を検証し、型を変換する。
// raw は項目の Key をキーにした入力文字列。返す errText が空なら answer が有効。
func ParseNoticeAnswer(inputs []NoticeInput, raw map[string]string) (map[string]any, string) {
	answer := map[string]any{}
	for _, input := range inputs {
		key := strings.TrimSpace(input.Key)
		if key == "" {
			return nil, "回答項目のキーが無い"
		}
		label := strings.TrimSpace(input.Label)
		if label == "" {
			label = key
		}
		value := strings.TrimSpace(raw[key])
		if value == "" {
			if input.Required {
				return nil, fmt.Sprintf("%s は必須です", label)
			}
			continue
		}
		if r := []rune(value); len(r) > MaxNoticeAnswerRunes {
			value = string(r[:MaxNoticeAnswerRunes])
		}
		converted, errText := ParseNoticeInputValue(input, value)
		if errText != "" {
			return nil, fmt.Sprintf("%s: %s", label, errText)
		}
		answer[key] = converted
	}
	return answer, ""
}

// NormalizeNoticeAnswer は JSON 由来の回答 (文字列・数値・真偽値・配列) を
// 入力仕様に沿って検証し直し、型を変換した回答へ揃える。Web / TUI の双方が
// 送る notice_answer をこの関数で同じルールに通す。
func NormalizeNoticeAnswer(inputs []NoticeInput, answer map[string]any) (map[string]any, string) {
	raw := make(map[string]string, len(answer))
	for key, value := range answer {
		raw[key] = noticeAnswerRawString(value)
	}
	return ParseNoticeAnswer(inputs, raw)
}

func noticeAnswerRawString(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case bool:
		if v {
			return "true"
		}
		return "false"
	case float64:
		if v == float64(int64(v)) {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case int32:
		return strconv.FormatInt(int64(v), 10)
	case json.Number:
		return v.String()
	case []string:
		return strings.Join(v, ",")
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			if s := noticeAnswerRawString(item); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ",")
	default:
		return fmt.Sprint(v)
	}
}

// ParseNoticeInputValue は 1 項目の入力文字列を型変換する。
func ParseNoticeInputValue(input NoticeInput, raw string) (any, string) {
	switch strings.TrimSpace(input.Type) {
	case "", "string":
		if len(input.Options) > 0 {
			if val, ok := matchNoticeOption(raw, input.Options); ok {
				return val, ""
			}
			if !input.Custom {
				return nil, "選択肢に無い値です。値・ラベル・番号で入力してください"
			}
		}
		return raw, ""
	case "multiselect":
		parts := splitNoticeList(raw)
		if len(parts) == 0 {
			if input.Required {
				return nil, "1 つ以上入れてください"
			}
			return []string{}, ""
		}
		out := make([]string, 0, len(parts))
		for _, part := range parts {
			if len(input.Options) > 0 {
				if val, ok := matchNoticeOption(part, input.Options); ok {
					out = append(out, val)
					continue
				}
				if !input.Custom {
					return nil, "選択肢に無い値が含まれています: " + part
				}
			}
			out = append(out, part)
		}
		return out, ""
	case "boolean":
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "true", "1", "yes", "y", "on", "はい", "有効":
			return true, ""
		case "false", "0", "no", "n", "off", "いいえ", "無効":
			return false, ""
		default:
			return nil, "true か false で入力してください"
		}
	case "number":
		f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, "数値で入力してください"
		}
		return f, ""
	case "integer":
		n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			return nil, "整数で入力してください"
		}
		return n, ""
	default:
		return nil, "この項目には回答できません"
	}
}

// ParseNoticeSelectAnswer はセレクトメニューで選ばれた選択肢の位置 (0 始まり) を
// 元の値へ戻して回答を作る。Discord のセレクトメニュー用。
func ParseNoticeSelectAnswer(input NoticeInput, selected []string) (map[string]any, string) {
	key := strings.TrimSpace(input.Key)
	if key == "" {
		return nil, "回答項目のキーが無い"
	}
	typ := strings.TrimSpace(input.Type)
	if typ == "" {
		typ = "string"
	}
	if typ != "string" && typ != "multiselect" {
		return nil, "この項目には回答できません"
	}
	if len(input.Options) == 0 || len(input.Options) > 25 {
		return nil, "この項目には回答できません"
	}
	if len(selected) == 0 {
		return nil, "選択肢を選んでください"
	}
	if typ == "string" && len(selected) != 1 {
		return nil, "選択肢は 1 つだけ選んでください"
	}
	values := make([]string, 0, len(selected))
	seen := map[string]bool{}
	for _, raw := range selected {
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || n < 0 || n >= len(input.Options) {
			return nil, "選択肢に無い値です"
		}
		val := noticeOptionValue(input.Options[n])
		if val == "" {
			return nil, "選択肢に無い値です"
		}
		if seen[val] {
			continue
		}
		seen[val] = true
		values = append(values, val)
	}
	if typ == "multiselect" {
		return map[string]any{key: values}, ""
	}
	return map[string]any{key: values[0]}, ""
}

func noticeOptionValue(opt NoticeOption) string {
	val := strings.TrimSpace(opt.Value)
	if val == "" {
		val = strings.TrimSpace(opt.Label)
	}
	return val
}

func splitNoticeList(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '、' || r == '\n' || r == '\r'
	})
	out := make([]string, 0, len(fields))
	for _, part := range fields {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func matchNoticeOption(raw string, opts []NoticeOption) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	for _, opt := range opts {
		val := noticeOptionValue(opt)
		if val != "" && trimmed == val {
			return val, true
		}
	}
	for _, opt := range opts {
		label := strings.TrimSpace(opt.Label)
		val := noticeOptionValue(opt)
		if val == "" {
			continue
		}
		if (label != "" && strings.EqualFold(trimmed, label)) ||
			strings.EqualFold(trimmed, val) {
			return val, true
		}
	}
	if n, err := strconv.Atoi(trimmed); err == nil && n >= 1 && n <= len(opts) {
		if val := noticeOptionValue(opts[n-1]); val != "" {
			return val, true
		}
	}
	return "", false
}
