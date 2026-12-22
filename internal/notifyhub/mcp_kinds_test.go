package notifyhub

import (
	"strings"
	"testing"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
)

// MCP の種別は承認・拒否・質問を受け付け、セッション承認・以後確認しない
// は作れないことを確かめる。
func TestMCPKindsDecisionForButton(t *testing.T) {
	for _, kind := range []string{"mcplaunch", "mcpterminate"} {
		msg, ok := decisionForButton(kind, 7, "a", 0)
		if !ok || msg.Type != "mcpdecide" || msg.ID != 7 || msg.Status != access.Approved {
			t.Errorf("%s の承認ボタン: ok=%v msg=%+v", kind, ok, msg)
		}
		msg, ok = decisionForButton(kind, 7, "d", 0)
		if !ok || msg.Type != "mcpdecide" || msg.Status != access.Denied {
			t.Errorf("%s の拒否ボタン: ok=%v msg=%+v", kind, ok, msg)
		}
		for _, action := range []string{"s", "w", "q", "m"} {
			if _, ok := decisionForButton(kind, 7, action, 0); ok {
				t.Errorf("%s のボタン %q は判断を作れないはず", kind, action)
			}
		}
		msg, ok = decisionForQuestion(kind, 7, "何に使いますか?")
		if !ok || msg.Type != "mcpdecide" || msg.ID != 7 || msg.Status != access.Question ||
			msg.Question != "何に使いますか?" {
			t.Errorf("%s の質問: ok=%v msg=%+v", kind, ok, msg)
		}
		if got := settledKind(kind); got != kind+"settled" {
			t.Errorf("%s の決着種別: %q", kind, got)
		}
	}
}

func TestMCPKindsButtons(t *testing.T) {
	for _, kind := range []string{"mcplaunch", "mcpterminate"} {
		rows := buildButtons(kind, "req-1")
		if len(rows) != 1 || len(rows[0].Components) != 3 {
			t.Fatalf("%s のボタン行: %+v", kind, rows)
		}
		a, d, q := rows[0].Components[0], rows[0].Components[1], rows[0].Components[2]
		if !strings.HasSuffix(a.CustomID, ":a") || !strings.HasSuffix(d.CustomID, ":d") ||
			!strings.HasSuffix(q.CustomID, ":q") || q.Label != "質問" {
			t.Errorf("%s のボタン: a=%q d=%q q=%q", kind, a.CustomID, d.CustomID, q.CustomID)
		}
	}
}

func TestMCPKindsCard(t *testing.T) {
	if got := approvalTitle("mcplaunch"); !strings.Contains(got, "起動") {
		t.Errorf("mcplaunch の見出し: %q", got)
	}
	if got := approvalTitle("mcpterminate"); !strings.Contains(got, "終了") {
		t.Errorf("mcpterminate の見出し: %q", got)
	}
	body := renderApprovalBody(console.Msg{
		Type: "mcplaunch", ID: 3,
		Reason:       "run の起動: repo",
		Text:         "agent: remote",
		DeadlineUnix: 1893456000,
	})
	for _, want := range []string{"run の起動: repo", "agent: remote", "<t:1893456000:"} {
		if !strings.Contains(body, want) {
			t.Errorf("カード本文に %q がない: %q", want, body)
		}
	}
}
