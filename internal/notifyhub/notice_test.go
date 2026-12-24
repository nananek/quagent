package notifyhub

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/notify"
)

func TestNoticeCardHasNoButtonsAndSanitizes(t *testing.T) {
	msg := console.Msg{
		Type:       "notice",
		NoticeKind: "question",
		NoticeFields: []console.NoticeField{
			{Label: "フレームワーク", Text: "どれを使いますか？\n- React\n- Vue\x1b[2J"},
		},
	}
	p := buildMessagePayload("notice", msg, "req-id", false, console.Msg{})
	if len(p.Embeds) != 1 {
		t.Fatalf("embeds = %d", len(p.Embeds))
	}
	if got := p.Embeds[0].Title; got != "opencode: 質問" {
		t.Errorf("title = %q", got)
	}
	desc := p.Embeds[0].Description
	for _, want := range []string{"**フレームワーク**", "どれを使いますか？", "- React", "- Vue"} {
		if !strings.Contains(desc, want) {
			t.Errorf("description に %q が無い: %q", want, desc)
		}
	}
	if strings.ContainsRune(desc, 0x1b) {
		t.Errorf("制御文字が残っている: %q", desc)
	}
	if len(p.Components) != 0 {
		t.Errorf("通知にボタンが付いている: %+v", p.Components)
	}

	for kind, wantTitle := range map[string]string{
		"websearch": "opencode: Web 検索",
		"form":      "opencode: 入力待ち",
	} {
		pp := buildMessagePayload("notice", console.Msg{Type: "notice", NoticeKind: kind}, "req-id", false, console.Msg{})
		if got := pp.Embeds[0].Title; got != wantTitle {
			t.Errorf("NoticeKind %q の title = %q, want %q", kind, got, wantTitle)
		}
		if len(pp.Components) != 0 {
			t.Errorf("NoticeKind %q にボタンが付いた: %+v", kind, pp.Components)
		}
	}
}

func TestNoticeSettledResultAndColors(t *testing.T) {
	msg := console.Msg{
		Type: "notice", NoticeKind: "question",
		NoticeFields: []console.NoticeField{{Label: "質問", Text: "どれ？"}},
	}
	settled := buildMessagePayload("notice", msg, "req-id", true, console.Msg{
		Type: "noticesettled", Status: access.Approved, NoticeStatus: "回答済み: React",
	})
	desc := settled.Embeds[0].Description
	if !strings.Contains(desc, "**結果:** 回答済み: React") {
		t.Errorf("結果が本文に無い: %q", desc)
	}
	if settled.Embeds[0].Color != colorApprove {
		t.Errorf("承認色 = %#x", settled.Embeds[0].Color)
	}
	if len(settled.Components) != 0 {
		t.Errorf("決着後にボタンが残る: %+v", settled.Components)
	}

	cancelled := buildMessagePayload("notice", msg, "req-id", true, console.Msg{
		Type: "noticesettled", Status: access.Denied, NoticeStatus: "キャンセル",
	})
	if desc := cancelled.Embeds[0].Description; !strings.Contains(desc, "**結果:** キャンセル") || cancelled.Embeds[0].Color != colorDeny {
		t.Errorf("キャンセル表示 = %q color=%#x", desc, cancelled.Embeds[0].Color)
	}
	timedOut := buildMessagePayload("notice", msg, "req-id", true, console.Msg{
		Type: "noticesettled", Status: access.TimedOut,
	})
	if desc := timedOut.Embeds[0].Description; !strings.Contains(desc, "**結果:** 期限切れ") || timedOut.Embeds[0].Color != colorTimeout {
		t.Errorf("期限切れ表示 = %q color=%#x", desc, timedOut.Embeds[0].Color)
	}
	if got := settledKind("notice"); got != "noticesettled" {
		t.Errorf("settledKind(notice) = %q", got)
	}
	if got := pendingKindFromSettled("noticesettled"); got != "notice" {
		t.Errorf("pendingKindFromSettled(noticesettled) = %q", got)
	}
}

func TestHubNoticeCreateAndSettle(t *testing.T) {
	env := startHubEnv(t)
	msg := console.Msg{
		Type: "notice", NoticeKind: "websearch",
		NoticeFields: []console.NoticeField{
			{Label: "選択", Text: "Allow search via Exa\n- Allow search via Exa\n- Disable web search"},
		},
	}
	env.bridge.Notify("opencode:frm_1", msg)
	posted := env.f.waitPosted(t, 1)
	if len(posted) != 1 {
		t.Fatalf("posted = %d", len(posted))
	}
	m := posted[0]
	if got := m.Payload.Embeds[0].Title; got != "opencode: Web 検索" {
		t.Errorf("title = %q", got)
	}
	desc := embedDescription(t, m.Payload)
	if !strings.Contains(desc, "**選択**") || !strings.Contains(desc, "Allow search via Exa") {
		t.Errorf("本文 = %q", desc)
	}
	if len(m.Payload.Components) != 0 {
		t.Errorf("通知にコンポーネントが付いた: %+v", m.Payload.Components)
	}

	env.bridge.NotifySettled("opencode:frm_1", console.Msg{
		Type: "noticesettled", NoticeKind: "websearch",
		NoticeStatus: "回答済み: 選択: Allow search via Exa", Status: access.Approved,
	})
	edited := env.f.waitEdit(t, m.ID, func(p discordMessagePayload) bool {
		return strings.Contains(embedDescription(t, p), "**結果:** 回答済み: 選択: Allow search via Exa")
	})
	if len(edited.Components) != 0 {
		t.Errorf("決着後にコンポーネントが残った: %+v", edited.Components)
	}
	if edited.Embeds[0].Color != colorApprove {
		t.Errorf("色 = %#x", edited.Embeds[0].Color)
	}
}

func TestHubNoticeTimesOut(t *testing.T) {
	env, _ := startHubEnvWithConfig(t, 1, nil, Config{RequestTimeout: 250 * time.Millisecond})
	env.bridge.Notify("opencode:frm_timeout", console.Msg{
		Type: "notice", NoticeKind: "question",
		NoticeFields: []console.NoticeField{{Label: "質問", Text: "待っています"}},
	})
	posted := env.f.waitPosted(t, 1)
	edited := env.f.waitEdit(t, posted[0].ID, func(p discordMessagePayload) bool {
		return strings.Contains(embedDescription(t, p), "**結果:** 期限切れ")
	})
	if edited.Embeds[0].Color != colorTimeout {
		t.Errorf("期限切れの色 = %#x", edited.Embeds[0].Color)
	}
}

func TestHubNoticeInteractiveFormAnswer(t *testing.T) {
	env := startHubEnv(t)
	msg := console.Msg{
		Type: "notice", NoticeKind: "question", NoticeInteractive: true,
		NoticeFields: []console.NoticeField{{Label: "選択", Text: "A か B"}},
		NoticeInputs: []console.NoticeInput{
			{
				Key: "choice", Label: "選択", Type: "string", Required: true,
				Options: []console.NoticeOption{
					{Label: "A", Value: "a"}, {Label: "B", Value: "b"},
				},
			},
			{
				Key: "items", Label: "複数", Type: "multiselect", Custom: true,
				Options: []console.NoticeOption{
					{Label: "One", Value: "one"}, {Label: "Three", Value: "three"},
				},
			},
		},
	}
	env.bridge.Notify("opencode:frm_form", msg)
	posted := env.f.waitPosted(t, 1)
	m := posted[0]
	ids := buttonCustomIDs(t, m.Payload)
	buttonID := ids["f"]
	if buttonID == "" {
		t.Fatalf("回答ボタンが無い: %+v", m.Payload.Components)
	}
	if !strings.HasSuffix(buttonID, ":f") {
		t.Errorf("回答ボタンの custom_id = %q", buttonID)
	}
	reqID, _, _ := parseCustomID(buttonID)

	env.f.button(t, "int-form-open", "itok-form-open", m.ID, buttonID)
	modalCB := env.f.waitCallback(t, "int-form-open")
	if got := callbackType(t, modalCB); got != 9 {
		t.Fatalf("回答ボタンの応答 type = %d, want 9", got)
	}
	modalData := callbackData(t, modalCB)
	modalID, _ := modalData["custom_id"].(string)
	if want := customID(reqID, "m"); modalID != want {
		t.Fatalf("モーダル custom_id = %q, want %q", modalID, want)
	}
	rows, _ := modalData["components"].([]any)
	if len(rows) != 2 {
		t.Fatalf("モーダルの入力行 = %d, want 2", len(rows))
	}
	firstRow, _ := rows[0].(map[string]any)
	firstInputs, _ := firstRow["components"].([]any)
	firstInput, _ := firstInputs[0].(map[string]any)
	if firstInput["custom_id"] != "f0" || firstInput["label"] != "選択" || firstInput["required"] != true {
		t.Errorf("1 番目の入力欄 = %+v", firstInput)
	}
	secondRow, _ := rows[1].(map[string]any)
	secondInputs, _ := secondRow["components"].([]any)
	secondInput, _ := secondInputs[0].(map[string]any)
	if secondInput["custom_id"] != "f1" || secondInput["required"] != false {
		t.Errorf("2 番目の入力欄 = %+v", secondInput)
	}
	if ph, _ := firstInput["placeholder"].(string); !strings.Contains(ph, "a") || !strings.Contains(ph, "b") {
		t.Errorf("選択肢の placeholder = %q", ph)
	}

	submit := func(id, formIDValue, itemsValue string) {
		t.Helper()
		env.f.pushInteraction(t, id, "tok-"+id, notify.InteractionTypeModalSubmit, map[string]any{
			"custom_id": modalID,
			"components": []any{
				map[string]any{"type": 1, "components": []any{
					map[string]any{"type": 4, "custom_id": "f0", "value": formIDValue},
				}},
				map[string]any{"type": 1, "components": []any{
					map[string]any{"type": 4, "custom_id": "f1", "value": itemsValue},
				}},
			},
		}, m.ID)
	}

	// 選択肢に無い値は送信できず、フォームは未決のまま。
	submit("int-form-bad", "zzz", "1")
	badCB := env.f.waitCallback(t, "int-form-bad")
	if got := callbackType(t, badCB); got != 4 {
		t.Fatalf("不正回答の応答 type = %d", got)
	}
	if content, _ := callbackData(t, badCB)["content"].(string); !strings.Contains(content, "選択肢に無い値") {
		t.Errorf("不正回答の通知 = %q", content)
	}
	env.hub.mu.Lock()
	rec := env.hub.requests[reqID]
	stateAfterBad := statePending
	if rec != nil {
		stateAfterBad = rec.State
	}
	env.hub.mu.Unlock()
	if stateAfterBad != statePending {
		t.Fatalf("不正回答でフォームが決着した: %s", stateAfterBad)
	}

	// ラベル・番号・自由入力を混ぜて回答できる。
	submit("int-form-good", "B", "1, three, free")
	goodCB := env.f.waitCallback(t, "int-form-good")
	if got := callbackType(t, goodCB); got != 4 {
		t.Fatalf("回答送信の応答 type = %d", got)
	}
	if content, _ := callbackData(t, goodCB)["content"].(string); !strings.Contains(content, "回答を送信しました") {
		t.Errorf("回答送信の通知 = %q", content)
	}
	var decision console.Msg
	waitUntil(t, "フォームの決着", func() bool {
		env.hub.mu.Lock()
		defer env.hub.mu.Unlock()
		rec := env.hub.requests[reqID]
		if rec == nil || rec.State != stateResolved {
			return false
		}
		decision = rec.Decision
		return true
	})
	if decision.Type != noticeAnswerDecisionType || decision.Status != access.Approved ||
		decision.NoticeKey != "opencode:frm_form" {
		t.Errorf("判断メッセージ = %+v", decision)
	}
	if got, _ := decision.NoticeAnswer["choice"].(string); got != "b" {
		t.Errorf("choice の回答 = %#v, want b", decision.NoticeAnswer["choice"])
	}
	if got, ok := decision.NoticeAnswer["items"].([]string); !ok || len(got) != 3 ||
		got[0] != "one" || got[1] != "three" || got[2] != "free" {
		t.Errorf("items の回答 = %#v", decision.NoticeAnswer["items"])
	}
	env.f.waitEdit(t, m.ID, func(p discordMessagePayload) bool {
		return strings.Contains(embedDescription(t, p), "**結果:** 回答済み")
	})
}

func TestParseNoticeFormAnswerTypes(t *testing.T) {
	inputs := []console.NoticeInput{
		{Key: "s", Label: "文字", Type: "string", Required: true, Options: []console.NoticeOption{{Label: "Alpha", Value: "alpha"}}},
		{Key: "f", Label: "自由", Type: "string", Custom: true, Options: []console.NoticeOption{{Label: "Alpha", Value: "alpha"}}},
		{Key: "m", Label: "複数", Type: "multiselect", Options: []console.NoticeOption{{Label: "One", Value: "one"}, {Label: "Two", Value: "two"}}},
		{Key: "b", Label: "真偽", Type: "boolean"},
		{Key: "n", Label: "数値", Type: "number"},
		{Key: "i", Label: "整数", Type: "integer"},
	}
	in := notify.Interaction{Data: notify.InteractionData{Components: []notify.InteractionRow{
		{Components: []notify.InteractionComponent{{CustomID: "f0", Value: "alpha"}}},
		{Components: []notify.InteractionComponent{{CustomID: "f1", Value: "other"}}},
		{Components: []notify.InteractionComponent{{CustomID: "f2", Value: "1、two"}}},
		{Components: []notify.InteractionComponent{{CustomID: "f3", Value: "はい"}}},
		{Components: []notify.InteractionComponent{{CustomID: "f4", Value: "1.5"}}},
		{Components: []notify.InteractionComponent{{CustomID: "f5", Value: "-3"}}},
	}}}
	answer, errText := parseNoticeFormAnswer(inputs, in)
	if errText != "" {
		t.Fatalf("parse error: %s", errText)
	}
	if answer["s"] != "alpha" || answer["f"] != "other" || answer["b"] != true ||
		answer["n"] != 1.5 || answer["i"] != int64(-3) {
		t.Errorf("answer = %#v", answer)
	}
	if got, ok := answer["m"].([]string); !ok || len(got) != 2 || got[0] != "one" || got[1] != "two" {
		t.Errorf("multiselect = %#v", answer["m"])
	}

	// 必須が空・数値でない・選択肢外はエラー。
	makeIn := func(vals ...string) notify.Interaction {
		rows := make([]notify.InteractionRow, 0, len(vals))
		for i, v := range vals {
			rows = append(rows, notify.InteractionRow{Components: []notify.InteractionComponent{
				{CustomID: "f" + strconv.Itoa(i), Value: v},
			}})
		}
		return notify.Interaction{Data: notify.InteractionData{Components: rows}}
	}
	for _, tc := range []struct {
		name string
		in   notify.Interaction
		want string
	}{
		{"選択肢外", makeIn("zzz", "other", "1", "true", "1", "1"), "選択肢"},
		{"数値でない", makeIn("alpha", "other", "1", "true", "abc", "1"), "数値"},
		{"必須が空", makeIn("", "other", "1", "true", "1", "1"), "必須"},
		{"整数でない", makeIn("alpha", "other", "1", "true", "1", "1.5"), "整数"},
	} {
		if _, msg := parseNoticeFormAnswer(inputs, tc.in); !strings.Contains(msg, tc.want) {
			t.Errorf("%s: エラー = %q, want %q", tc.name, msg, tc.want)
		}
	}

	// 任意項目の空欄は省略される。
	optInputs := []console.NoticeInput{{Key: "opt", Label: "任意", Type: "string"}}
	emptyAnswer, msg := parseNoticeFormAnswer(optInputs, notify.Interaction{})
	if msg != "" || len(emptyAnswer) != 0 {
		t.Errorf("任意項目の空欄 = %#v err=%q", emptyAnswer, msg)
	}
	reqInputs := []console.NoticeInput{{Key: "req", Label: "必須", Type: "string", Required: true}}
	if _, msg := parseNoticeFormAnswer(reqInputs, notify.Interaction{}); !strings.Contains(msg, "必須") {
		t.Errorf("必須項目のエラー = %q", msg)
	}
}
