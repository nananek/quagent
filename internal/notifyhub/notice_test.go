package notifyhub

import (
	"strings"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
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
