package console

import (
	"fmt"
	"testing"

	"github.com/nananek/quagent/internal/access"
)

// TestApplyDecisionBatchRejectsInvalidKind は batchdecide の承認で once/session
// 以外の種別 (空・未知) がエラーになることを確かめる。
func TestApplyDecisionBatchRejectsInvalidKind(t *testing.T) {
	s, _ := newTestConsole(t)
	for _, kind := range []access.Kind{"", "bogus"} {
		t.Run(fmt.Sprintf("kind=%q", kind), func(t *testing.T) {
			applied, err := s.ApplyDecision(Msg{
				Type: "batchdecide", ID: 1, Status: access.Approved, Kind: kind,
			})
			if applied || err == nil {
				t.Fatalf("不正な種別の batchdecide: applied=%v err=%v", applied, err)
			}
		})
	}
}
