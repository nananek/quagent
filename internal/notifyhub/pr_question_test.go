package notifyhub

import (
	"strings"
	"testing"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
)

// PR 作成承認でも質問（リテイク）をボタン・モーダル・決着表示で扱えることを
// 確かめる。
func TestPRRequestQuestion(t *testing.T) {
	rows := buildButtons("prrequest", "req-1")
	if len(rows) != 1 || len(rows[0].Components) != 3 {
		t.Fatalf("prrequest のボタン行 = %+v", rows)
	}
	q := rows[0].Components[2]
	if q.CustomID != customID("req-1", "q") || q.Label != "質問" || q.Style != 2 {
		t.Errorf("質問ボタン = %+v", q)
	}

	msg, ok := decisionForQuestion("prrequest", 7, "根拠は?")
	if !ok || msg.Type != "prdecide" || msg.ID != 7 || msg.Status != access.Question || msg.Question != "根拠は?" {
		t.Errorf("prrequest の質問 = ok %v msg %+v", ok, msg)
	}

	got, color := settledResult("prrequest", console.Msg{Status: access.Question, Question: "根拠は?"})
	if !strings.Contains(got, "質問を返した: 根拠は?") || color != colorAsk {
		t.Errorf("決着表示 = %q color %#x", got, color)
	}
}
