package console

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/nananek/quagent/internal/access"
)

func typeTUI(t *testing.T, m model, s string) model {
	t.Helper()
	for _, r := range s {
		next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = next.(model)
	}
	return m
}

func pressEnter(t *testing.T, m model) model {
	t.Helper()
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	return next.(model)
}

func TestTUINoticeDisplayAndAnswer(t *testing.T) {
	m := newModel("test.sock")
	notice := Msg{
		Type: "notice", NoticeKey: "opencode:frm_tui", NoticeKind: "question",
		NoticeFields:      []NoticeField{{Label: "質問", Text: "どれ？"}},
		NoticeInteractive: true,
		NoticeInputs: []NoticeInput{
			{Key: "choice", Label: "選択", Type: "string", Required: true,
				Options: []NoticeOption{{Label: "A", Value: "a"}, {Label: "B", Value: "b"}}},
			{Key: "items", Label: "複数", Type: "multiselect", Custom: true,
				Options: []NoticeOption{{Label: "One", Value: "one"}, {Label: "Two", Value: "two"}}},
			{Key: "ok", Label: "確認", Type: "boolean", Required: true},
			{Key: "n", Label: "数値", Type: "integer"},
		},
	}
	next, _ := m.Update(socketMsg(notice))
	m = next.(model)
	if len(m.pending) != 1 || m.pending[0].Type != "notice" || m.pending[0].NoticeKey != "opencode:frm_tui" {
		t.Fatalf("通知が一覧に入らない: %+v", m.pending)
	}
	next, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = next.(model)
	if view := m.View(); !strings.Contains(view, "opencode: 質問") || !strings.Contains(view, "どれ？") || !strings.Contains(view, "[a] 回答") {
		t.Errorf("通知カードの表示 = %q", view)
	}

	// a で回答入力モードに入り、項目ごとに順に入力する。
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	m = next.(model)
	if !m.noticeAnswering || m.noticeAnswerIndex != 0 {
		t.Fatalf("回答入力モードに入らない: answering=%v index=%d", m.noticeAnswering, m.noticeAnswerIndex)
	}
	// 選択肢は番号でも値でも可 (ここでは番号 2 -> b)。
	m = typeTUI(t, m, "2")
	m = pressEnter(t, m)
	if m.noticeAnswerIndex != 1 {
		t.Fatalf("2 項目目へ進まない: index=%d", m.noticeAnswerIndex)
	}
	m = typeTUI(t, m, "1, two, free")
	m = pressEnter(t, m)
	if m.noticeAnswerIndex != 2 {
		t.Fatalf("3 項目目へ進まない: index=%d", m.noticeAnswerIndex)
	}
	m = typeTUI(t, m, "yes")
	m = pressEnter(t, m)
	if m.noticeAnswerIndex != 3 {
		t.Fatalf("4 項目目へ進まない: index=%d", m.noticeAnswerIndex)
	}
	m = typeTUI(t, m, "-3")
	m = pressEnter(t, m)
	if m.noticeAnswering {
		t.Fatal("送信後も回答入力モードが続いている")
	}
	if m.questionInput.Placeholder != defaultQuestionPlaceholder {
		t.Errorf("送信後にプレースホルダーが戻っていない: %q", m.questionInput.Placeholder)
	}
	select {
	case out := <-m.outChan:
		if out.Type != "noticeanswer" || out.NoticeKey != "opencode:frm_tui" || out.Status != access.Approved {
			t.Fatalf("送信した回答 = %+v", out)
		}
		if got, _ := out.NoticeAnswer["choice"].(string); got != "b" {
			t.Errorf("choice = %#v, want b", out.NoticeAnswer["choice"])
		}
		if got, ok := out.NoticeAnswer["items"].([]string); !ok || len(got) != 3 ||
			got[0] != "one" || got[1] != "two" || got[2] != "free" {
			t.Errorf("items = %#v", out.NoticeAnswer["items"])
		}
		if got, _ := out.NoticeAnswer["ok"].(bool); !got {
			t.Errorf("ok = %#v, want true", out.NoticeAnswer["ok"])
		}
		if got, _ := out.NoticeAnswer["n"].(int64); got != -3 {
			t.Errorf("n = %#v, want -3", out.NoticeAnswer["n"])
		}
	default:
		t.Fatal("noticeanswer が送信されない")
	}

	// 決着で一覧から消え、履歴に残る。
	next, _ = m.Update(socketMsg(Msg{
		Type: "noticesettled", NoticeKey: "opencode:frm_tui",
		NoticeStatus: "回答済み: choice: b", Status: access.Approved,
	}))
	m = next.(model)
	if len(m.pending) != 0 {
		t.Fatalf("決着後も通知が残る: %+v", m.pending)
	}
	if len(m.history) != 1 || m.history[0].Type != "notice" ||
		!strings.Contains(m.history[0].Target, "質問") || m.history[0].Result != "回答済み: choice: b" {
		t.Errorf("通知の履歴 = %+v", m.history)
	}
}

func TestTUINoticeNonInteractiveAndInvalidAnswer(t *testing.T) {
	m := newModel("test.sock")
	next, _ := m.Update(socketMsg(Msg{
		Type: "notice", NoticeKey: "opencode:frm_readonly", NoticeKind: "websearch",
		NoticeFields: []NoticeField{{Label: "内容", Text: "確認のみ"}},
	}))
	m = next.(model)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	m = next.(model)
	if m.noticeAnswering {
		t.Fatal("回答不要の通知が入力モードに入った")
	}
	next, _ = m.Update(socketMsg(Msg{
		Type: "noticesettled", NoticeKey: "opencode:frm_readonly", Status: access.Approved,
	}))
	m = next.(model)

	next, _ = m.Update(socketMsg(Msg{
		Type: "notice", NoticeKey: "opencode:frm_req", NoticeKind: "question",
		NoticeInteractive: true,
		NoticeInputs:      []NoticeInput{{Key: "q0", Label: "必須", Type: "string", Required: true}},
	}))
	m = next.(model)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	m = next.(model)
	// 空のまま送信すると検証エラーで入力モードが続き、送信しない。
	m = pressEnter(t, m)
	if !m.noticeAnswering {
		t.Fatal("不正回答で入力モードが閉じた")
	}
	select {
	case out := <-m.outChan:
		t.Fatalf("不正回答が送信された: %+v", out)
	default:
	}
	if len(m.logs) == 0 || !strings.Contains(m.logs[len(m.logs)-1], "必須") {
		t.Errorf("検証エラーがログに残らない: %+v", m.logs)
	}
	m = typeTUI(t, m, "hello")
	m = pressEnter(t, m)
	select {
	case out := <-m.outChan:
		if got, _ := out.NoticeAnswer["q0"].(string); got != "hello" {
			t.Errorf("回答 = %#v", out.NoticeAnswer)
		}
	default:
		t.Fatal("再入力した回答が送信されない")
	}
}

func TestTUINoticePlaceholderSanitizedAndRestored(t *testing.T) {
	m := newModel("test.sock")
	next, _ := m.Update(socketMsg(Msg{
		Type: "notice", NoticeKey: "opencode:frm_escape", NoticeKind: "question",
		NoticeInteractive: true,
		NoticeInputs: []NoticeInput{{
			Key: "q0", Label: "選\x1b[2J択", Type: "string",
			Options: []NoticeOption{{Label: "A\x1b[31m", Value: "a"}},
		}},
	}))
	m = next.(model)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	m = next.(model)
	if strings.ContainsRune(m.questionInput.Placeholder, '\x1b') {
		t.Errorf("プレースホルダーに制御文字が残る: %q", m.questionInput.Placeholder)
	}
	// Esc でキャンセルすると既定のプレースホルダーへ戻る。
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = next.(model)
	if m.noticeAnswering || m.questionInput.Placeholder != defaultQuestionPlaceholder {
		t.Errorf("キャンセル後の状態: answering=%v placeholder=%q", m.noticeAnswering, m.questionInput.Placeholder)
	}
}
