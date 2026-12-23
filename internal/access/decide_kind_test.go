package access

import (
	"fmt"
	"testing"
)

// TestDecideRejectsInvalidKind は承認で kind が once/session/always 以外のとき
// エラーになり、申請が決着せずに残ることを確かめる。
func TestDecideRejectsInvalidKind(t *testing.T) {
	for _, kind := range []Kind{"", Kind("bogus")} {
		t.Run(fmt.Sprintf("kind=%q", kind), func(t *testing.T) {
			m, _ := newTestManager(t)
			req, err := m.Submit([]string{"example.com"}, "理由")
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Decide(req.ID, Decision{Status: Approved, Kind: kind}); err == nil {
				t.Fatal("不正な種別が通った")
			}
			if len(m.Pending()) != 1 {
				t.Fatal("不正な種別で申請が決着した")
			}
			if err := m.Decide(req.ID, Decision{Status: Approved, Kind: Once}); err != nil {
				t.Fatalf("正しい種別が通らない: %v", err)
			}
		})
	}
}

// TestDecideRelaxationRejectsEmptyKind は緩和申請の承認で kind が空のとき
// エラーになり、申請が pending のまま残ることを確かめる。
func TestDecideRelaxationRejectsEmptyKind(t *testing.T) {
	m, _ := newTestManager(t)
	req, err := m.SubmitRelaxation(Relaxation{Host: "api.example.com"}, "理由")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.DecideRelaxation(req.ID, Decision{Status: Approved, Kind: ""}); err == nil {
		t.Fatal("空の種別が通った")
	}
	if len(m.PendingRelaxations()) != 1 {
		t.Fatal("不正な種別で申請が決着した")
	}
	if err := m.DecideRelaxation(req.ID, Decision{Status: Approved, Kind: Once}); err != nil {
		t.Fatalf("正しい種別が通らない: %v", err)
	}
}
