package notifyhub

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/notify"
)

const noticeAnswerDecisionType = "noticeanswer"

// handleNoticeFormButton は通知カードの「回答」ボタンを押されたとき、項目ごとの
// 入力欄を持つモーダルを開く。Discord のモーダルは入力欄が 5 個までなので、
// それを超える通知にはボタンを付けない (host 側で NoticeInteractive=false)。
func (s *Server) handleNoticeFormButton(ctx context.Context, in notify.Interaction, reqID string) {
	s.mu.Lock()
	rec := s.requests[reqID]
	if rec == nil || rec.State != statePending {
		s.mu.Unlock()
		s.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	if s.now().After(rec.Deadline) {
		delivery, sessID, seq := s.expireLocked(rec)
		s.mu.Unlock()
		if delivery {
			s.deliverResult(sessID, seq)
		}
		s.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	if rec.Kind != "notice" || !rec.Msg.NoticeInteractive ||
		len(rec.Msg.NoticeInputs) == 0 || len(rec.Msg.NoticeInputs) > maxNoticeModalInputs {
		s.mu.Unlock()
		s.respondNotice(ctx, in, "この通知には回答できません")
		return
	}
	inputs := append([]console.NoticeInput(nil), rec.Msg.NoticeInputs...)
	s.mu.Unlock()
	s.respond(ctx, in, map[string]any{
		"type": 9,
		"data": map[string]any{
			"custom_id":  customID(reqID, "m"),
			"title":      "opencode に回答",
			"components": buildNoticeModalComponents(inputs),
		},
	})
}

const maxNoticeModalInputs = 5

func buildNoticeModalComponents(inputs []console.NoticeInput) []any {
	rows := make([]any, 0, len(inputs))
	for i, input := range inputs {
		label := strings.TrimSpace(input.Label)
		if label == "" {
			label = strings.TrimSpace(input.Key)
		}
		if label == "" {
			label = fmt.Sprintf("項目 %d", i+1)
		}
		label = sanitizeNoticeModalText(label)
		if label == "" {
			label = fmt.Sprintf("項目 %d", i+1)
		}
		component := map[string]any{
			"type":       4,
			"custom_id":  fmt.Sprintf("f%d", i),
			"label":      truncateRunesStrict(label, 45),
			"style":      1,
			"required":   input.Required,
			"max_length": maxModalAnswerRunes,
		}
		if hint := noticeInputPlaceholder(input); hint != "" {
			hint = sanitizeNoticeModalText(hint)
			if hint != "" {
				component["placeholder"] = truncateRunesStrict(hint, 100)
			}
		}
		rows = append(rows, map[string]any{
			"type":       1,
			"components": []any{component},
		})
	}
	return rows
}

// sanitizeNoticeModalText は VM 由来の文字列を Discord のモーダルへ載せる前に
// 制御文字・Bidi を無害化し、ラベルや placeholder を 1 行に収める。
func sanitizeNoticeModalText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(console.Sanitize(s))
}

func noticeInputPlaceholder(input console.NoticeInput) string {
	switch input.Type {
	case "boolean":
		return "true / false"
	case "number":
		return "数値"
	case "integer":
		return "整数"
	case "multiselect":
		if len(input.Options) > 0 {
			return "カンマ区切り: " + noticeOptionHints(input.Options)
		}
		return "カンマ区切りで入力"
	default:
		if len(input.Options) > 0 {
			return noticeOptionHints(input.Options)
		}
		return ""
	}
}

func noticeOptionHints(opts []console.NoticeOption) string {
	parts := make([]string, 0, len(opts))
	for _, opt := range opts {
		v := strings.TrimSpace(opt.Value)
		if v == "" {
			v = strings.TrimSpace(opt.Label)
		}
		if v != "" {
			parts = append(parts, v)
		}
	}
	return strings.Join(parts, " / ")
}

func (s *Server) handleNoticeModalSubmit(ctx context.Context, in notify.Interaction, reqID string) {
	s.mu.Lock()
	rec := s.requests[reqID]
	if rec == nil || rec.State != statePending {
		s.mu.Unlock()
		s.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	if s.now().After(rec.Deadline) {
		delivery, sessID, seq := s.expireLocked(rec)
		s.mu.Unlock()
		if delivery {
			s.deliverResult(sessID, seq)
		}
		s.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	if rec.Kind != "notice" || !rec.Msg.NoticeInteractive || len(rec.Msg.NoticeInputs) == 0 {
		s.mu.Unlock()
		s.respondNotice(ctx, in, "この通知には回答できません")
		return
	}
	inputs := append([]console.NoticeInput(nil), rec.Msg.NoticeInputs...)
	s.mu.Unlock()

	answer, errText := parseNoticeFormAnswer(inputs, in)
	if errText != "" {
		s.respondNotice(ctx, in, errText)
		return
	}

	s.mu.Lock()
	rec = s.requests[reqID]
	if rec == nil || rec.State != statePending {
		s.mu.Unlock()
		s.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	if s.now().After(rec.Deadline) {
		delivery, sessID, seq := s.expireLocked(rec)
		s.mu.Unlock()
		if delivery {
			s.deliverResult(sessID, seq)
		}
		s.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	apply := console.Msg{
		Type: noticeAnswerDecisionType, ID: rec.Msg.ID,
		Status: access.Approved, NoticeKey: rec.Key,
		NoticeKind: rec.Msg.NoticeKind, NoticeAnswer: answer,
	}
	rec.State = stateResolved
	rec.ResolvedBy = "hub"
	rec.Decision = apply
	rec.SettleMsg = console.Msg{
		Type: "noticesettled", NoticeKind: rec.Msg.NoticeKind,
		NoticeStatus: "回答済み", Status: access.Approved,
	}
	rec.dirty = true
	rec.attempts = 0
	rec.retryAt = time.Time{}
	rec.gen++
	sessID, seq, delivery := s.enqueueLocked(rec.SessionID, rec.ID, rec.Key, apply)
	s.saveLocked()
	s.signal()
	s.mu.Unlock()
	if delivery {
		s.deliverResult(sessID, seq)
	}
	s.respondNotice(ctx, in, "回答を送信しました")
}

// handleNoticeSelect は通知カードのセレクトメニューから選択肢が送られたとき、
// 単一項目フォームの回答としてエージェントへ返す。
func (s *Server) handleNoticeSelect(ctx context.Context, in notify.Interaction, reqID string) {
	s.mu.Lock()
	rec := s.requests[reqID]
	if rec == nil || rec.State != statePending {
		s.mu.Unlock()
		s.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	if s.now().After(rec.Deadline) {
		delivery, sessID, seq := s.expireLocked(rec)
		s.mu.Unlock()
		if delivery {
			s.deliverResult(sessID, seq)
		}
		s.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	if rec.Kind != "notice" || !rec.Msg.NoticeInteractive || len(rec.Msg.NoticeInputs) != 1 {
		s.mu.Unlock()
		s.respondNotice(ctx, in, "この通知には回答できません")
		return
	}
	input := rec.Msg.NoticeInputs[0]
	s.mu.Unlock()

	answer, errText := parseNoticeSelectAnswer(input, in.Data.Values)
	if errText != "" {
		s.respondNotice(ctx, in, errText)
		return
	}

	s.mu.Lock()
	rec = s.requests[reqID]
	if rec == nil || rec.State != statePending {
		s.mu.Unlock()
		s.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	if s.now().After(rec.Deadline) {
		delivery, sessID, seq := s.expireLocked(rec)
		s.mu.Unlock()
		if delivery {
			s.deliverResult(sessID, seq)
		}
		s.respondNotice(ctx, in, "既に処理済みです")
		return
	}
	if rec.Kind != "notice" || !rec.Msg.NoticeInteractive || len(rec.Msg.NoticeInputs) != 1 {
		s.mu.Unlock()
		s.respondNotice(ctx, in, "この通知には回答できません")
		return
	}
	apply := console.Msg{
		Type: noticeAnswerDecisionType, ID: rec.Msg.ID,
		Status: access.Approved, NoticeKey: rec.Key,
		NoticeKind: rec.Msg.NoticeKind, NoticeAnswer: answer,
	}
	rec.State = stateResolved
	rec.ResolvedBy = "hub"
	rec.Decision = apply
	rec.SettleMsg = console.Msg{
		Type: "noticesettled", NoticeKind: rec.Msg.NoticeKind,
		NoticeStatus: "回答済み", Status: access.Approved,
	}
	rec.dirty = true
	rec.attempts = 0
	rec.retryAt = time.Time{}
	rec.gen++
	sessID, seq, delivery := s.enqueueLocked(rec.SessionID, rec.ID, rec.Key, apply)
	s.saveLocked()
	s.signal()
	s.mu.Unlock()
	if delivery {
		s.deliverResult(sessID, seq)
	}
	s.respondNotice(ctx, in, "回答を送信しました")
}

func parseNoticeSelectAnswer(input console.NoticeInput, selected []string) (map[string]any, string) {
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
		val := strings.TrimSpace(input.Options[n].Value)
		if val == "" {
			val = strings.TrimSpace(input.Options[n].Label)
		}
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

func parseNoticeFormAnswer(inputs []console.NoticeInput, in notify.Interaction) (map[string]any, string) {
	values := map[string]string{}
	for _, row := range in.Data.Components {
		for _, c := range row.Components {
			if strings.HasPrefix(c.CustomID, "f") {
				values[c.CustomID] = strings.TrimSpace(c.Value)
			}
		}
	}
	answer := map[string]any{}
	for i, input := range inputs {
		key := strings.TrimSpace(input.Key)
		if key == "" {
			return nil, "回答項目のキーが無い"
		}
		label := strings.TrimSpace(input.Label)
		if label == "" {
			label = key
		}
		raw := values[fmt.Sprintf("f%d", i)]
		if raw == "" {
			if input.Required {
				return nil, fmt.Sprintf("%s は必須です", label)
			}
			continue
		}
		if r := []rune(raw); len(r) > maxModalAnswerRunes {
			raw = string(r[:maxModalAnswerRunes])
		}
		val, errText := parseNoticeInputValue(input, raw)
		if errText != "" {
			return nil, fmt.Sprintf("%s: %s", label, errText)
		}
		answer[key] = val
	}
	return answer, ""
}

func parseNoticeInputValue(input console.NoticeInput, raw string) (any, string) {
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

func matchNoticeOption(raw string, opts []console.NoticeOption) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	for _, opt := range opts {
		val := strings.TrimSpace(opt.Value)
		if val == "" {
			val = strings.TrimSpace(opt.Label)
		}
		if val != "" && trimmed == val {
			return val, true
		}
	}
	for _, opt := range opts {
		label := strings.TrimSpace(opt.Label)
		val := strings.TrimSpace(opt.Value)
		if val == "" {
			val = label
		}
		if val == "" {
			continue
		}
		if (label != "" && strings.EqualFold(trimmed, label)) ||
			strings.EqualFold(trimmed, val) {
			return val, true
		}
	}
	if n, err := strconv.Atoi(trimmed); err == nil && n >= 1 && n <= len(opts) {
		val := strings.TrimSpace(opts[n-1].Value)
		if val == "" {
			val = strings.TrimSpace(opts[n-1].Label)
		}
		if val != "" {
			return val, true
		}
	}
	return "", false
}
