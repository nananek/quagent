package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
)

// TestApprovalsDecideRunMatrix は run の申請に対する判断 API の受理範囲を表で
// 固定する。受理された判断は申請種別に応じた判断メッセージになり、状態・種別・
// 質問文がそのまま console.sock へ届く。
func TestApprovalsDecideRunMatrix(t *testing.T) {
	s := newOperatorTestServer(t, testOperatorAuth(t))
	consoleSock := testConsolePath(t, "r1")
	fc := newApprovalsConsole(t, consoleSock)

	sock := filepath.Join(t.TempDir(), "hub.sock")
	ln, err := s.listenRegister(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	reg, err := Register(sock, Request{
		ID: "r1", Name: "alpha", Repo: "/repo/a", Agent: "opencode",
		Session: "quagent-r1", Console: consoleSock, Version: ProtocolVersion,
	}, 2*time.Second)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	defer reg.Close()
	fc.waitUI(t)

	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	rc := newJarClient(t)
	if resp, body := loginWithPassword(t, rc, ts.URL, testOperatorUsername, testOperatorPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, body)
	}

	type testCase struct {
		name          string
		reqKind       string
		batchMetadata bool
		status        string
		kind          string
		question      string
		wantHTTP      int
		wantMsgType   string
	}

	const (
		approved = string(access.Approved)
		denied   = string(access.Denied)
		question = string(access.Question)
	)
	cases := []testCase{
		// status=approved: 申請種別ごとに許す承認種別。
		{name: "request/approved/once", reqKind: "request", status: approved, kind: "once", wantHTTP: http.StatusOK, wantMsgType: "decide"},
		{name: "request/approved/session", reqKind: "request", status: approved, kind: "session", wantHTTP: http.StatusOK, wantMsgType: "decide"},
		{name: "request/approved/always", reqKind: "request", status: approved, kind: "always", wantHTTP: http.StatusOK, wantMsgType: "decide"},
		{name: "relaxrequest/approved/once", reqKind: "relaxrequest", status: approved, kind: "once", wantHTTP: http.StatusOK, wantMsgType: "relaxdecide"},
		{name: "relaxrequest/approved/session", reqKind: "relaxrequest", status: approved, kind: "session", wantHTTP: http.StatusOK, wantMsgType: "relaxdecide"},
		{name: "batchrequest/approved/once", reqKind: "batchrequest", status: approved, kind: "once", wantHTTP: http.StatusOK, wantMsgType: "batchdecide"},
		{name: "batchrequest/approved/session", reqKind: "batchrequest", status: approved, kind: "session", wantHTTP: http.StatusOK, wantMsgType: "batchdecide"},
		{name: "batchrequest/metadata/approved/once", reqKind: "batchrequest", batchMetadata: true, status: approved, kind: "once", wantHTTP: http.StatusOK, wantMsgType: "batchdecide"},
		{name: "prrequest/approved/empty", reqKind: "prrequest", status: approved, wantHTTP: http.StatusOK, wantMsgType: "prdecide"},
		{name: "dockerrequest/approved/empty", reqKind: "dockerrequest", status: approved, wantHTTP: http.StatusOK, wantMsgType: "dockerdecide"},
		{name: "clip/approved/empty", reqKind: "clip", status: approved, wantHTTP: http.StatusOK, wantMsgType: "clipdecide"},

		// status=approved: 許されない承認種別。
		{name: "request/approved/empty", reqKind: "request", status: approved, wantHTTP: http.StatusBadRequest},
		{name: "request/approved/unknown", reqKind: "request", status: approved, kind: "bogus", wantHTTP: http.StatusBadRequest},
		{name: "relaxrequest/approved/empty", reqKind: "relaxrequest", status: approved, wantHTTP: http.StatusBadRequest},
		{name: "relaxrequest/approved/always", reqKind: "relaxrequest", status: approved, kind: "always", wantHTTP: http.StatusBadRequest},
		{name: "batchrequest/approved/empty", reqKind: "batchrequest", status: approved, wantHTTP: http.StatusBadRequest},
		{name: "batchrequest/approved/always", reqKind: "batchrequest", status: approved, kind: "always", wantHTTP: http.StatusBadRequest},
		{name: "prrequest/approved/once", reqKind: "prrequest", status: approved, kind: "once", wantHTTP: http.StatusBadRequest},
		{name: "prrequest/approved/always", reqKind: "prrequest", status: approved, kind: "always", wantHTTP: http.StatusBadRequest},
		{name: "dockerrequest/approved/once", reqKind: "dockerrequest", status: approved, kind: "once", wantHTTP: http.StatusBadRequest},
		{name: "dockerrequest/approved/always", reqKind: "dockerrequest", status: approved, kind: "always", wantHTTP: http.StatusBadRequest},
		{name: "clip/approved/once", reqKind: "clip", status: approved, kind: "once", wantHTTP: http.StatusBadRequest},
		{name: "clip/approved/always", reqKind: "clip", status: approved, kind: "always", wantHTTP: http.StatusBadRequest},

		// status=denied: 種別が空のときだけ受理する。
		{name: "request/denied/empty", reqKind: "request", status: denied, wantHTTP: http.StatusOK, wantMsgType: "decide"},
		{name: "relaxrequest/denied/empty", reqKind: "relaxrequest", status: denied, wantHTTP: http.StatusOK, wantMsgType: "relaxdecide"},
		{name: "batchrequest/denied/empty", reqKind: "batchrequest", status: denied, wantHTTP: http.StatusOK, wantMsgType: "batchdecide"},
		{name: "prrequest/denied/empty", reqKind: "prrequest", status: denied, wantHTTP: http.StatusOK, wantMsgType: "prdecide"},
		{name: "dockerrequest/denied/empty", reqKind: "dockerrequest", status: denied, wantHTTP: http.StatusOK, wantMsgType: "dockerdecide"},
		{name: "clip/denied/empty", reqKind: "clip", status: denied, wantHTTP: http.StatusOK, wantMsgType: "clipdecide"},
		{name: "request/denied/once", reqKind: "request", status: denied, kind: "once", wantHTTP: http.StatusBadRequest},
		{name: "relaxrequest/denied/once", reqKind: "relaxrequest", status: denied, kind: "once", wantHTTP: http.StatusBadRequest},
		{name: "batchrequest/denied/once", reqKind: "batchrequest", status: denied, kind: "once", wantHTTP: http.StatusBadRequest},
		{name: "prrequest/denied/once", reqKind: "prrequest", status: denied, kind: "once", wantHTTP: http.StatusBadRequest},
		{name: "dockerrequest/denied/once", reqKind: "dockerrequest", status: denied, kind: "once", wantHTTP: http.StatusBadRequest},
		{name: "clip/denied/once", reqKind: "clip", status: denied, kind: "once", wantHTTP: http.StatusBadRequest},

		// status=question: request / relaxrequest / prrequest だけ受理し、質問文が必須。
		{name: "request/question", reqKind: "request", status: question, question: "何に使いますか", wantHTTP: http.StatusOK, wantMsgType: "decide"},
		{name: "relaxrequest/question", reqKind: "relaxrequest", status: question, question: "どの API ですか", wantHTTP: http.StatusOK, wantMsgType: "relaxdecide"},
		{name: "prrequest/question", reqKind: "prrequest", status: question, question: "何に使いますか", wantHTTP: http.StatusOK, wantMsgType: "prdecide"},
		{name: "request/question/empty", reqKind: "request", status: question, wantHTTP: http.StatusBadRequest},
		{name: "request/question/blank", reqKind: "request", status: question, question: "  ", wantHTTP: http.StatusBadRequest},
		{name: "request/question/with-kind", reqKind: "request", status: question, kind: "once", question: "何に使いますか", wantHTTP: http.StatusBadRequest},
		{name: "relaxrequest/question/empty", reqKind: "relaxrequest", status: question, wantHTTP: http.StatusBadRequest},
		{name: "relaxrequest/question/with-kind", reqKind: "relaxrequest", status: question, kind: "session", question: "どの API ですか", wantHTTP: http.StatusBadRequest},
		{name: "batchrequest/question", reqKind: "batchrequest", status: question, question: "何に使いますか", wantHTTP: http.StatusBadRequest},
		{name: "prrequest/question/empty", reqKind: "prrequest", status: question, wantHTTP: http.StatusBadRequest},
		{name: "prrequest/question/blank", reqKind: "prrequest", status: question, question: "  ", wantHTTP: http.StatusBadRequest},
		{name: "prrequest/question/with-kind", reqKind: "prrequest", status: question, kind: "once", question: "何に使いますか", wantHTTP: http.StatusBadRequest},
		{name: "dockerrequest/question", reqKind: "dockerrequest", status: question, question: "何に使いますか", wantHTTP: http.StatusBadRequest},
		{name: "clip/question", reqKind: "clip", status: question, question: "何に使いますか", wantHTTP: http.StatusBadRequest},

		// 未知のステータスは受理しない。
		{name: "request/unknown-status", reqKind: "request", status: "bogus", wantHTTP: http.StatusBadRequest},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := 1000 + i
			fc.send(t, console.Msg{Type: tc.reqKind, ID: id, BatchMetadata: tc.batchMetadata})
			approvalID := runApprovalID("r1", tc.reqKind, id)
			waitRegistered(t, fmt.Sprintf("%s の登録", approvalID), func() bool {
				_, ok := s.approvals.runEntry(approvalID)
				return ok
			})

			payload, err := json.Marshal(map[string]any{
				"id": approvalID, "status": tc.status, "kind": tc.kind, "question": tc.question,
			})
			if err != nil {
				t.Fatal(err)
			}
			resp, body := postJSON(t, rc, ts.URL+"/api/approvals/decide", payload, nil)
			if resp.StatusCode != tc.wantHTTP {
				t.Fatalf("POST /api/approvals/decide = %d, want %d: %s", resp.StatusCode, tc.wantHTTP, body)
			}
			if tc.wantHTTP != http.StatusOK {
				return
			}
			if !strings.Contains(string(body), `"ok":true`) {
				t.Fatalf("応答が ok ではない: %s", body)
			}
			select {
			case m := <-fc.msgs:
				if m.Type != tc.wantMsgType || m.ID != id ||
					m.Status != access.Status(tc.status) || m.Kind != access.Kind(tc.kind) ||
					m.Question != tc.question {
					t.Fatalf("コンソールへ届いた判断 = %+v, want type=%s id=%d status=%s kind=%q question=%q",
						m, tc.wantMsgType, id, tc.status, tc.kind, tc.question)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("判断が console.sock へ届かない")
			}
		})
	}
}

// TestApprovalsDecideMCPInputValidation は MCP 申請への判断 API のうち、既存テストで
// 足りていない入力検証 (拒否への種別・質問、許可/拒否/質問以外のステータス) を確かめる。
func TestApprovalsDecideMCPInputValidation(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	s := newOperatorTestServer(t, testOperatorAuth(t))
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	rc := newJarClient(t)
	if resp, body := loginWithPassword(t, rc, ts.URL, testOperatorUsername, testOperatorPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, body)
	}

	p := s.approvals.beginMCPApproval("launch", "token-a", "起動の依頼", nil)
	cases := []struct {
		name string
		body map[string]any
	}{
		{name: "denied/kind", body: map[string]any{"status": "denied", "kind": "once"}},
		{name: "denied/question", body: map[string]any{"status": "denied", "question": "なぜ?"}},
		{name: "status/timeout", body: map[string]any{"status": "timeout"}},
		{name: "status/unknown", body: map[string]any{"status": "bogus"}},
		{name: "status/empty", body: map[string]any{"status": ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{"id": p.ID()}
			for k, v := range tc.body {
				body[k] = v
			}
			payload, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			resp, respBody := postJSON(t, rc, ts.URL+"/api/approvals/decide", payload, nil)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("POST /api/approvals/decide = %d, want 400: %s", resp.StatusCode, respBody)
			}
		})
	}
	if p.Decision() != "" {
		t.Errorf("弾いたはずの依頼が決着した: %q", p.Decision())
	}
}
