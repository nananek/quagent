package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/console"
)

// TestApprovalsAPIIncludesDecisions は GET /api/approvals の各エントリに
// decisions が含まれ、run は保存した申請メッセージから、MCP は MCP 用の定義から
// 作られた内容と一致することを確かめる。
func TestApprovalsAPIIncludesDecisions(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	s := newOperatorTestServer(t, testOperatorAuth(t))
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	requestMsg := console.Msg{Type: "request", ID: 1, Domains: []string{"example.com"}}
	batchMsg := console.Msg{Type: "batchrequest", ID: 2, BatchMetadata: true, BatchEcosystem: "go"}
	s.approvals.upsertRun(sess, requestMsg)
	s.approvals.upsertRun(sess, batchMsg)
	mcp := s.approvals.beginMCPApproval("launch", "token-a", "起動の依頼", nil)

	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	rc := newJarClient(t)
	if resp, body := loginWithPassword(t, rc, ts.URL, testOperatorUsername, testOperatorPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, body)
	}
	status, body := getBodyStatus(t, rc, ts.URL+"/api/approvals")
	if status != http.StatusOK {
		t.Fatalf("GET /api/approvals = %d: %s", status, body)
	}
	var listed struct {
		Approvals []struct {
			ID        string                   `json:"id"`
			Decisions []console.DecisionOption `json:"decisions"`
		} `json:"approvals"`
	}
	if err := json.Unmarshal([]byte(body), &listed); err != nil {
		t.Fatalf("一覧の JSON を読めない: %v: %s", err, body)
	}
	want := map[string][]console.DecisionOption{
		runApprovalID("r1", "request", 1):      console.DecisionOptionsFor(requestMsg),
		runApprovalID("r1", "batchrequest", 2): console.DecisionOptionsFor(batchMsg),
		mcp.ID():                               console.MCPDecisionOptions(),
	}
	if len(listed.Approvals) != len(want) {
		t.Fatalf("一覧の件数 = %d, want %d: %s", len(listed.Approvals), len(want), body)
	}
	for _, entry := range listed.Approvals {
		exp, ok := want[entry.ID]
		if !ok {
			t.Errorf("未知の承認待ちが含まれる: %q", entry.ID)
			continue
		}
		if !reflect.DeepEqual(entry.Decisions, exp) {
			t.Errorf("%s の decisions = %#v, want %#v", entry.ID, entry.Decisions, exp)
		}
		delete(want, entry.ID)
	}
	if len(want) != 0 {
		t.Errorf("一覧に無い承認待ちがある: %v", want)
	}
}
