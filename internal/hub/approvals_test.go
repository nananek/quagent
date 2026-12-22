package hub

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
)

// TestApprovalRegistryRunUpsertAndSettle は run の申請を登録し、決着メッセージで
// 一覧から消えることを確かめる。
func TestApprovalRegistryRunUpsertAndSettle(t *testing.T) {
	reg := newApprovalRegistry()
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	reg.upsertRun(sess, console.Msg{
		Type: "request", ID: 1, Domains: []string{"example.com"}, Reason: "確認のため",
		DeadlineUnix: 4102444800,
	})

	list := reg.list()
	if len(list) != 1 {
		t.Fatalf("登録直後の件数 = %d, want 1", len(list))
	}
	v := list[0]
	if v.Source != approvalSourceRun || v.SessionID != "r1" || v.SessionName != "alpha" || v.Kind != "request" {
		t.Errorf("申請の情報が不正: %+v", v)
	}
	if v.ID != `run:r1:request:1` {
		t.Errorf("ID = %q, want run:r1:request:1", v.ID)
	}
	if v.Deadline == "" {
		t.Error("DeadlineUnix があるのに期限が空")
	}
	if v.Summary["reason"] != "確認のため" {
		t.Errorf("reason = %v", v.Summary["reason"])
	}
	if domains, ok := v.Summary["domains"].([]string); !ok || len(domains) != 1 || domains[0] != "example.com" {
		t.Errorf("domains = %v", v.Summary["domains"])
	}

	// 別 ID の決着では消えない。
	reg.settleRun("r1", console.Msg{Type: "settled", ID: 2})
	if len(reg.list()) != 1 {
		t.Fatal("別 ID の決着で申請が消えた")
	}
	reg.settleRun("r1", console.Msg{Type: "settled", ID: 1})
	if len(reg.list()) != 0 {
		t.Fatal("決着した申請が残っている")
	}

	// prrequest は prsettled で消える。
	reg.upsertRun(sess, console.Msg{Type: "prrequest", ID: 3, Branch: "feat/x", Base: "main", Title: "t"})
	if len(reg.list()) != 1 {
		t.Fatalf("prrequest が登録されない")
	}
	reg.settleRun("r1", console.Msg{Type: "prsettled", ID: 3})
	if len(reg.list()) != 0 {
		t.Fatal("prsettled で prrequest が消えない")
	}

	// 申請以外のメッセージは無視する。
	reg.upsertRun(sess, console.Msg{Type: "log", Text: "hello"})
	if len(reg.list()) != 0 {
		t.Fatal("log が申請として登録された")
	}

	// セッションが外れたら、そのセッションの申請も消える。
	reg.upsertRun(sess, console.Msg{Type: "request", ID: 4})
	reg.dropSession("r1")
	if len(reg.list()) != 0 {
		t.Fatal("セッション削除後も申請が残っている")
	}
}

// TestApprovalRegistrySettlementKinds は決着メッセージの種別と申請の種別の対応を
// 確かめる。
func TestApprovalRegistrySettlementKinds(t *testing.T) {
	reg := newApprovalRegistry()
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	cases := []struct {
		request    console.Msg
		settlement console.Msg
	}{
		{console.Msg{Type: "request", ID: 1}, console.Msg{Type: "settled", ID: 1}},
		{console.Msg{Type: "relaxrequest", ID: 2}, console.Msg{Type: "relaxsettled", ID: 2}},
		{console.Msg{Type: "prrequest", ID: 3}, console.Msg{Type: "prsettled", ID: 3}},
		{console.Msg{Type: "dockerrequest", ID: 4}, console.Msg{Type: "dockersettled", ID: 4}},
		{console.Msg{Type: "batchrequest", ID: 5}, console.Msg{Type: "batchsettled", ID: 5}},
		{console.Msg{Type: "clip", ID: 6}, console.Msg{Type: "clipsettled", ID: 6}},
	}
	for _, tc := range cases {
		reg.upsertRun(sess, tc.request)
		if len(reg.list()) != 1 {
			t.Fatalf("%s が登録されない", tc.request.Type)
		}
		reg.settleRun("r1", tc.settlement)
		if len(reg.list()) != 0 {
			t.Errorf("%s で %s が消えない", tc.settlement.Type, tc.request.Type)
		}
	}
}

// TestApprovalRegistryBatchRevisionRefresh は同じ key の batchrequest を再送した
// とき、版と内容が更新され、最初に見た時刻は変わらないことを確かめる。
func TestApprovalRegistryBatchRevisionRefresh(t *testing.T) {
	reg := newApprovalRegistry()
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	reg.upsertRun(sess, console.Msg{
		Type: "batchrequest", ID: 9, BatchEcosystem: "go", BatchRevision: 1,
		BatchItems: []console.BatchItem{{Ecosystem: "go", Name: "a", Version: "1.0"}},
	})
	first := reg.list()
	if len(first) != 1 {
		t.Fatalf("件数 = %d, want 1", len(first))
	}
	reg.upsertRun(sess, console.Msg{
		Type: "batchrequest", ID: 9, BatchEcosystem: "go", BatchRevision: 2,
		BatchItems: []console.BatchItem{
			{Ecosystem: "go", Name: "a", Version: "1.0"},
			{Ecosystem: "go", Name: "b", Version: "2.0"},
		},
	})
	second := reg.list()
	if len(second) != 1 {
		t.Fatalf("再送で件数が増えた: %d", len(second))
	}
	if second[0].RequestedAt != first[0].RequestedAt {
		t.Errorf("最初に見た時刻が変わった: %q -> %q", first[0].RequestedAt, second[0].RequestedAt)
	}
	if got := second[0].Summary["batch_revision"]; got != 2 {
		t.Errorf("batch_revision = %v, want 2", got)
	}
	items, ok := second[0].Summary["batch_items"].([]console.BatchItem)
	if !ok || len(items) != 2 {
		t.Errorf("batch_items = %v", second[0].Summary["batch_items"])
	}
}

// TestApprovalRegistryListSorting は一覧が依頼時刻の古い順に並ぶことを確かめる。
func TestApprovalRegistryListSorting(t *testing.T) {
	reg := newApprovalRegistry()
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	reg.upsertRun(sess, console.Msg{Type: "request", ID: 1})
	reg.upsertRun(sess, console.Msg{Type: "request", ID: 2})
	base := time.Now().Add(-time.Hour)
	reg.mu.Lock()
	for key, e := range reg.runs {
		switch key.msgID {
		case 1:
			e.requestedAt = base.Add(time.Minute)
		case 2:
			e.requestedAt = base
		}
	}
	reg.mu.Unlock()
	list := reg.list()
	if len(list) != 2 {
		t.Fatalf("件数 = %d, want 2", len(list))
	}
	if list[0].ID != `run:r1:request:2` || list[1].ID != `run:r1:request:1` {
		t.Errorf("並び順が古い順でない: %q, %q", list[0].ID, list[1].ID)
	}
}

func shortenMCPTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := MCPApprovalTimeout
	MCPApprovalTimeout = d
	t.Cleanup(func() { MCPApprovalTimeout = old })
}

// TestMCPApprovalDecide は MCP の承認依頼が待ち手を起こし、二度目の判断を
// 受け付けないことを確かめる。許可と拒否の両方を見る。
func TestMCPApprovalDecide(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	for _, tc := range []struct {
		name     string
		approved bool
		want     string
		action   string
		wantKind string
	}{
		{"許可", true, approvalApproved, "launch", "mcp_launch"},
		{"拒否", false, approvalDenied, "terminate", "mcp_terminate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := newApprovalRegistry()
			p := reg.beginMCPApproval(tc.action, "token-a", "依頼の概要", map[string]any{"repo": "/repo/a"})
			if p.ID() == "" {
				t.Fatal("ID が空")
			}
			list := reg.list()
			if len(list) != 1 {
				t.Fatalf("件数 = %d, want 1", len(list))
			}
			v := list[0]
			if v.Source != approvalSourceMCP || v.Kind != tc.wantKind || v.Deadline == "" {
				t.Errorf("申請の情報が不正: %+v", v)
			}
			if v.Summary["action"] != tc.action || v.Summary["token_name"] != "token-a" ||
				v.Summary["summary"] != "依頼の概要" {
				t.Errorf("summary が不正: %v", v.Summary)
			}

			waited := make(chan string, 1)
			go func() {
				d, _ := p.Wait(context.Background())
				waited <- d
			}()
			if !reg.decideMCP(p.ID(), approvalDecidedByWeb, tc.approved) {
				t.Fatal("判断が通らない")
			}
			select {
			case got := <-waited:
				if got != tc.want {
					t.Errorf("待ち手に届いた決着 = %q, want %q", got, tc.want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("待ち手が起きない")
			}
			if p.Decision() != tc.want {
				t.Errorf("Decision() = %q, want %q", p.Decision(), tc.want)
			}
			if p.DecidedBy() != approvalDecidedByWeb {
				t.Errorf("DecidedBy() = %q, want web", p.DecidedBy())
			}
			// 二度目の判断は通らず、一覧からも消えている。
			if reg.decideMCP(p.ID(), approvalDecidedByWeb, !tc.approved) {
				t.Error("二度目の判断が通った")
			}
			if len(reg.list()) != 0 {
				t.Error("決着した依頼が一覧に残っている")
			}
		})
	}
}

// TestMCPApprovalExpires は期限を過ぎた依頼が時間切れで待ち手を起こし、一覧から
// 消えることを確かめる。
func TestMCPApprovalExpires(t *testing.T) {
	shortenMCPTimeout(t, 30*time.Millisecond)
	reg := newApprovalRegistry()
	p := reg.beginMCPApproval("launch", "token-a", "期限切れの確認", nil)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	decision, ok := p.Wait(ctx)
	if !ok {
		t.Fatal("期限切れを待てなかった")
	}
	if decision != approvalExpired {
		t.Fatalf("決着 = %q, want expired", decision)
	}
	waitRegistered(t, "期限切れの依頼の除去", func() bool { return len(reg.list()) == 0 })
	if reg.decideMCP(p.ID(), approvalDecidedByWeb, true) {
		t.Error("期限切れの依頼に判断できてしまう")
	}
}

// approvalsConsole は run の承認コンソール (console.sock) を模した相手。hub の常設
// 中継が UI として繋がるのを待ち、テストから申請と決着を送り、hub が送った
// 判断を記録する。
type approvalsConsole struct {
	t    *testing.T
	ln   net.Listener
	msgs chan console.Msg

	mu   sync.Mutex
	conn net.Conn
	enc  *json.Encoder

	ready     chan struct{}
	readyOnce sync.Once
}

func newApprovalsConsole(t *testing.T, sock string) *approvalsConsole {
	t.Helper()
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	fc := &approvalsConsole{t: t, ln: ln, msgs: make(chan console.Msg, 16), ready: make(chan struct{})}
	go fc.accept()
	t.Cleanup(func() {
		ln.Close()
		fc.mu.Lock()
		if fc.conn != nil {
			_ = fc.conn.Close()
		}
		fc.mu.Unlock()
	})
	return fc
}

func (fc *approvalsConsole) accept() {
	for {
		c, err := fc.ln.Accept()
		if err != nil {
			return
		}
		go fc.serve(c)
	}
}

func (fc *approvalsConsole) serve(c net.Conn) {
	dec := json.NewDecoder(c)
	var hello console.Msg
	if dec.Decode(&hello) != nil || hello.Type != "ui" {
		c.Close()
		return
	}
	enc := json.NewEncoder(c)
	fc.mu.Lock()
	fc.conn, fc.enc = c, enc
	fc.mu.Unlock()
	fc.readyOnce.Do(func() { close(fc.ready) })
	for {
		var m console.Msg
		if dec.Decode(&m) != nil {
			return
		}
		fc.msgs <- m
	}
}

// waitUI は hub の常設中継が繋がるまで待つ。
func (fc *approvalsConsole) waitUI(t *testing.T) {
	t.Helper()
	select {
	case <-fc.ready:
	case <-time.After(5 * time.Second):
		t.Fatal("hub の承認コンソール中継が繋がらない")
	}
}

// send はコンソールから hub のクライアントへメッセージを送る。
func (fc *approvalsConsole) send(t *testing.T, m console.Msg) {
	t.Helper()
	fc.waitUI(t)
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if err := fc.enc.Encode(m); err != nil {
		t.Fatal(err)
	}
}

// TestApprovalsTrackerAndDecideAPI は常設の中継が承認待ちを一覧に集め、判断 API が
// 正しい判断メッセージを console.sock へ送り、決着の broadcast で一覧から消える
// ことを確かめる。
func TestApprovalsTrackerAndDecideAPI(t *testing.T) {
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

	listApprovals := func() []map[string]any {
		t.Helper()
		status, body := getBodyStatus(t, rc, ts.URL+"/api/approvals")
		if status != http.StatusOK {
			t.Fatalf("GET /api/approvals = %d: %s", status, body)
		}
		var resp struct {
			Approvals []map[string]any `json:"approvals"`
		}
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatalf("一覧の JSON を読めない: %v: %s", err, body)
		}
		return resp.Approvals
	}
	post := func(payload []byte) (int, string) {
		t.Helper()
		resp, b := postJSON(t, rc, ts.URL+"/api/approvals/decide", payload, nil)
		return resp.StatusCode, string(b)
	}

	// 1. ブラウザが開いていなくても、コンソールの申請が一覧に出る。
	fc.send(t, console.Msg{
		Type: "request", ID: 11, Domains: []string{"example.com"}, Reason: "テストのため",
		DeadlineUnix: 4102444800,
	})
	var entry map[string]any
	waitRegistered(t, "承認待ちの反映", func() bool {
		list := listApprovals()
		if len(list) != 1 {
			return false
		}
		entry = list[0]
		return true
	})
	if entry["source"] != "run" || entry["session_id"] != "r1" || entry["session_name"] != "alpha" ||
		entry["kind"] != "request" {
		t.Fatalf("一覧の申請が不正: %v", entry)
	}
	if entry["deadline"] == "" {
		t.Errorf("期限が無い: %v", entry)
	}
	summary, _ := entry["summary"].(map[string]any)
	if summary["reason"] != "テストのため" {
		t.Errorf("summary.reason = %v", summary["reason"])
	}
	id, _ := entry["id"].(string)
	if id == "" {
		t.Fatalf("ID が無い: %v", entry)
	}

	// 2. 判断を送ると、console.sock へ decide が流れる。
	payload, _ := json.Marshal(map[string]any{"id": id, "status": "approved", "kind": "once"})
	if status, body := post(payload); status != http.StatusOK || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("判断の送信 = %d: %s", status, body)
	}
	select {
	case m := <-fc.msgs:
		if m.Type != "decide" || m.ID != 11 || m.Status != access.Approved || m.Kind != access.Once {
			t.Fatalf("コンソールへ届いた判断 = %+v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("判断が console.sock へ届かない")
	}
	// 決着の broadcast が来るまでは一覧に残る。
	if len(listApprovals()) != 1 {
		t.Fatal("settled が来る前に一覧から消えた")
	}
	fc.send(t, console.Msg{Type: "settled", ID: 11, Status: access.Approved})
	waitRegistered(t, "決着の反映", func() bool { return len(listApprovals()) == 0 })

	// 3. batchrequest は版をそのまま返す。
	fc.send(t, console.Msg{
		Type: "batchrequest", ID: 12, BatchEcosystem: "go", BatchRevision: 3,
		BatchItems: []console.BatchItem{{Ecosystem: "go", Name: "golang.org/x/net", Version: "v0.1.0"}},
	})
	waitRegistered(t, "batchrequest の反映", func() bool { return len(listApprovals()) == 1 })
	payload, _ = json.Marshal(map[string]any{
		"id": `run:r1:batchrequest:12`, "status": "approved", "kind": "session",
	})
	if status, body := post(payload); status != http.StatusOK {
		t.Fatalf("batch の判断 = %d: %s", status, body)
	}
	select {
	case m := <-fc.msgs:
		if m.Type != "batchdecide" || m.ID != 12 || m.Status != access.Approved ||
			m.Kind != access.Session || m.BatchRevision != 3 {
			t.Fatalf("batch の判断 = %+v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("batch の判断が届かない")
	}
	fc.send(t, console.Msg{Type: "batchsettled", ID: 12, Status: access.Approved, Kind: access.Session})
	waitRegistered(t, "batch の決着の反映", func() bool { return len(listApprovals()) == 0 })

	// 4. 質問 (問い返し) は request / relaxrequest に返せる。
	fc.send(t, console.Msg{Type: "request", ID: 13, Domains: []string{"example.net"}, Reason: "質問の確認"})
	waitRegistered(t, "質問用の request の反映", func() bool { return len(listApprovals()) == 1 })
	payload, _ = json.Marshal(map[string]any{
		"id": `run:r1:request:13`, "status": "question", "question": "何に使いますか",
	})
	if status, body := post(payload); status != http.StatusOK {
		t.Fatalf("質問の送信 = %d: %s", status, body)
	}
	select {
	case m := <-fc.msgs:
		if m.Type != "decide" || m.ID != 13 || m.Status != access.Question || m.Question != "何に使いますか" {
			t.Fatalf("質問の判断 = %+v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("質問が届かない")
	}
	fc.send(t, console.Msg{Type: "settled", ID: 13, Status: access.Question})
	waitRegistered(t, "質問の決着の反映", func() bool { return len(listApprovals()) == 0 })

	// 5. セッションが外れたら中継が止まり、承認待ちも消える。
	fc.send(t, console.Msg{Type: "request", ID: 14, Domains: []string{"example.org"}})
	waitRegistered(t, "切断前の反映", func() bool { return len(listApprovals()) == 1 })
	if err := reg.Close(); err != nil {
		t.Fatal(err)
	}
	waitRegistered(t, "セッション削除後の承認待ちの除去", func() bool { return len(listApprovals()) == 0 })
	waitRegistered(t, "中継の停止", func() bool { return s.trackerFor("r1") == nil })
}

// TestApprovalsDecideWithoutTracker は常設中継の無いセッションの申請へ判断を
// 送ろうとしたら 502 になることを確かめる。
func TestApprovalsDecideWithoutTracker(t *testing.T) {
	s := newOperatorTestServer(t, testOperatorAuth(t))
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	s.approvals.upsertRun(sess, console.Msg{Type: "request", ID: 1, Domains: []string{"example.com"}})
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	rc := newJarClient(t)
	if resp, body := loginWithPassword(t, rc, ts.URL, testOperatorUsername, testOperatorPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, body)
	}
	payload, _ := json.Marshal(map[string]any{"id": `run:r1:request:1`, "status": "approved", "kind": "once"})
	resp, body := postJSON(t, rc, ts.URL+"/api/approvals/decide", payload, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("中継の無いセッションへの判断 = %d, want 502: %s", resp.StatusCode, body)
	}
	if len(s.approvals.list()) != 1 {
		t.Error("送れなかった判断で申請が消えた")
	}
}

// TestApprovalsAPIAuthorization は画面と API の認証・Origin 検査・入力の検証を
// 確かめる。
func TestApprovalsAPIAuthorization(t *testing.T) {
	s := newPasskeyTestServer(t)
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	s.approvals.upsertRun(sess, console.Msg{
		Type: "prrequest", ID: 5, Repo: "/repo/a", Branch: "feat/x", Base: "main", Title: "PR の確認",
	})
	mcp := s.approvals.beginMCPApproval("launch", "token-a", "起動の依頼", map[string]any{"repo": "/repo/a"})
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	// 1. 未認証は 401。
	if status, _ := getBodyStatus(t, newJarClient(t), ts.URL+"/api/approvals"); status != http.StatusUnauthorized {
		t.Errorf("未認証の GET /api/approvals = %d, want 401", status)
	}
	resp, _ := postJSON(t, newJarClient(t), ts.URL+"/api/approvals/decide",
		[]byte(`{"id":"x","status":"approved"}`), nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("未認証の decide = %d, want 401", resp.StatusCode)
	}
	status, page := getBodyStatus(t, newJarClient(t), ts.URL+"/approvals")
	if status != http.StatusUnauthorized || !strings.Contains(page, `id="passkey-login"`) {
		t.Errorf("未認証の /approvals = %d (ログイン画面か): %s", status, page)
	}

	// 2. ワンタイム URL を交換した端末 (運用者ではない) も 401。
	lc := newJarClient(t)
	if resp, err := lc.Get(ts.URL + "/s/" + sess.secret); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
	}
	if status, _ := getBodyStatus(t, lc, ts.URL+"/api/approvals"); status != http.StatusUnauthorized {
		t.Errorf("端末セッションの GET /api/approvals = %d, want 401", status)
	}
	resp, _ = postJSON(t, lc, ts.URL+"/api/approvals/decide",
		[]byte(`{"id":"x","status":"approved"}`), nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("端末セッションの decide = %d, want 401", resp.StatusCode)
	}
	status, page = getBodyStatus(t, lc, ts.URL+"/approvals")
	if status != http.StatusUnauthorized || strings.Contains(page, `data-screen="approvals"`) {
		t.Errorf("端末セッションの /approvals = %d: %s", status, page)
	}

	// 3. 運用者は画面と一覧 API を使える。
	rc := newJarClient(t)
	if resp, body := loginWithPassword(t, rc, ts.URL, testOperatorUsername, testOperatorPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, body)
	}
	status, page = getBodyStatus(t, rc, ts.URL+"/approvals")
	if status != http.StatusOK {
		t.Fatalf("運用者の /approvals = %d: %s", status, page)
	}
	for _, want := range []string{
		`data-screen="approvals"`,
		`href="/approvals" class="active" aria-current="page"`,
		"/assets/approvals.js",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("/approvals に %q が無い", want)
		}
	}
	status, body := getBodyStatus(t, rc, ts.URL+"/api/approvals")
	if status != http.StatusOK {
		t.Fatalf("運用者の GET /api/approvals = %d: %s", status, body)
	}
	var listed struct {
		Approvals []approvalView `json:"approvals"`
	}
	if err := json.Unmarshal([]byte(body), &listed); err != nil {
		t.Fatalf("一覧の JSON を読めない: %v: %s", err, body)
	}
	if len(listed.Approvals) != 2 {
		t.Fatalf("一覧の件数 = %d, want 2: %s", len(listed.Approvals), body)
	}

	postDecide := func(body map[string]any, headers map[string]string) (int, string) {
		t.Helper()
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		resp, b := postJSON(t, rc, ts.URL+"/api/approvals/decide", payload, headers)
		return resp.StatusCode, string(b)
	}

	// 4. 余所の Origin からの判断は 403。
	status, body = postDecide(map[string]any{"id": mcp.ID(), "status": "approved"},
		map[string]string{"Origin": "https://evil.example.com"})
	if status != http.StatusForbidden {
		t.Errorf("余所の Origin の decide = %d, want 403: %s", status, body)
	}
	if len(s.approvals.list()) != 2 {
		t.Fatal("403 の判断で申請が変わった")
	}

	// 5. 未知の ID は 404。
	for _, id := range []string{`run:r1:request:999`, "mcp:unknown"} {
		status, body = postDecide(map[string]any{"id": id, "status": "approved"}, nil)
		if status != http.StatusNotFound {
			t.Errorf("未知の ID %q の decide = %d, want 404: %s", id, status, body)
		}
	}

	// 6. MCP への空の質問は 400 (決着しない)。種類の指定も受け付けない。
	status, body = postDecide(map[string]any{"id": mcp.ID(), "status": "question", "question": " "}, nil)
	if status != http.StatusBadRequest {
		t.Errorf("MCP への空の質問 = %d, want 400: %s", status, body)
	}
	status, body = postDecide(map[string]any{"id": mcp.ID(), "status": "approved", "kind": "once"}, nil)
	if status != http.StatusBadRequest {
		t.Errorf("MCP への種類付きの承認 = %d, want 400: %s", status, body)
	}

	// 7. 申請の種別に合わない種類は 400 (prrequest に always)。
	status, body = postDecide(map[string]any{
		"id": `run:r1:prrequest:5`, "status": "approved", "kind": "always",
	}, nil)
	if status != http.StatusBadRequest {
		t.Errorf("prrequest への always = %d, want 400: %s", status, body)
	}
	// prrequest に質問も返せない。
	status, body = postDecide(map[string]any{
		"id": `run:r1:prrequest:5`, "status": "question", "question": "?",
	}, nil)
	if status != http.StatusBadRequest {
		t.Errorf("prrequest への質問 = %d, want 400: %s", status, body)
	}
	// 未知のフィールドは 400 (DisallowUnknownFields)。
	status, body = postDecide(map[string]any{"id": mcp.ID(), "status": "approved", "extra": 1}, nil)
	if status != http.StatusBadRequest {
		t.Errorf("未知のフィールド付きの decide = %d, want 400: %s", status, body)
	}

	// 8. MCP の依頼は運用者から決着でき、二度目は 404。
	status, body = postDecide(map[string]any{"id": mcp.ID(), "status": "denied"}, nil)
	if status != http.StatusOK || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("MCP の拒否 = %d: %s", status, body)
	}
	if mcp.Decision() != approvalDenied || mcp.DecidedBy() != approvalDecidedByWeb {
		t.Errorf("MCP の決着 = %q (%q)", mcp.Decision(), mcp.DecidedBy())
	}
	status, body = postDecide(map[string]any{"id": mcp.ID(), "status": "approved"}, nil)
	if status != http.StatusNotFound {
		t.Errorf("決着済みの MCP への再判断 = %d, want 404: %s", status, body)
	}
}

// TestApprovalsNavOrder は全画面の共通ナビゲーションが
// セッション一覧 / 承認待ち / 設定 の順に並び、承認待ち画面が現在位置を
// 示していることを確かめる。
func TestApprovalsNavOrder(t *testing.T) {
	for _, name := range []string{
		"assets/index.html",
		"assets/sessions.html",
		"assets/session_detail.html",
		"assets/settings.html",
		"assets/startup.html",
		"assets/approvals.html",
	} {
		html := readAsset(t, name)
		i := strings.Index(html, `href="/"`)
		j := strings.Index(html, `href="/approvals"`)
		k := strings.Index(html, `href="/settings"`)
		if i < 0 || j < 0 || k < 0 || !(i < j && j < k) {
			t.Errorf("%s のナビゲーションが セッション一覧 / 承認待ち / 設定 の順でない: %d %d %d", name, i, j, k)
		}
		if !strings.Contains(html, ">承認待ち</a>") {
			t.Errorf("%s に承認待ちのリンクが無い", name)
		}
	}
	approvals := readAsset(t, "assets/approvals.html")
	if !strings.Contains(approvals, `href="/approvals" class="active" aria-current="page"`) {
		t.Error("approvals.html の承認待ちリンクが現在位置を示していない")
	}
	if !strings.Contains(approvals, "/assets/approvals.js") {
		t.Error("approvals.html に承認待ちの JS が無い")
	}
	for _, html := range []string{approvals, readAsset(t, "assets/approvals.js")} {
		if strings.Contains(html, "<script>") || strings.Contains(html, "<style") {
			t.Error("approvals の資産にインラインの script/style がある")
		}
	}
	if assetContentType["approvals.js"] == "" {
		t.Error("approvals.js が配信許可リストに無い")
	}
}

// TestMCPApprovalQuestion は質問での決着が待ち手へ届き、質問文と判断経路が
// 残り、二度目の判断が通らないことを確かめる。
func TestMCPApprovalQuestion(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	reg := newApprovalRegistry()
	resolved := make(chan *mcpApprovalPending, 1)
	reg.onMCPResolved = func(p *mcpApprovalPending) { resolved <- p }
	p := reg.beginMCPApproval("launch", "token-a", "起動の依頼", nil)

	if reg.questionMCP("mcp:unknown", approvalDecidedByWeb, "なぜ?") {
		t.Error("未知の ID に質問できてしまう")
	}
	if !reg.questionMCP(p.ID(), approvalDecidedByDiscord, "何の作業に使いますか?") {
		t.Fatal("質問の決着が通らない")
	}
	decision, ok := p.Wait(context.Background())
	if !ok || decision != approvalQuestion {
		t.Errorf("待ち手の決着 = %q, ok=%v, want question", decision, ok)
	}
	if p.Question() != "何の作業に使いますか?" {
		t.Errorf("Question() = %q", p.Question())
	}
	if p.DecidedBy() != approvalDecidedByDiscord {
		t.Errorf("DecidedBy() = %q, want discord", p.DecidedBy())
	}
	select {
	case got := <-resolved:
		if got != p {
			t.Error("onMCPResolved に別の依頼が渡った")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("onMCPResolved が呼ばれない")
	}
	if reg.questionMCP(p.ID(), approvalDecidedByWeb, "二度目") {
		t.Error("二度目の質問が通った")
	}
	if reg.decideMCP(p.ID(), approvalDecidedByWeb, true) {
		t.Error("質問で決着した依頼に判断できてしまう")
	}
	if len(reg.list()) != 0 {
		t.Error("決着した依頼が一覧に残っている")
	}
}

// TestApprovalsDecideMCPQuestion は Web の判断 API が MCP の依頼へ質問を
// 返せることと、空の質問・種類付き・質問付きの承認は弾くことを確かめる。
func TestApprovalsDecideMCPQuestion(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	s := newOperatorTestServer(t, testOperatorAuth(t))
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	rc := newJarClient(t)
	if resp, body := loginWithPassword(t, rc, ts.URL, testOperatorUsername, testOperatorPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, body)
	}
	post := func(payload []byte) int {
		t.Helper()
		resp, _ := postJSON(t, rc, ts.URL+"/api/approvals/decide", payload, nil)
		return resp.StatusCode
	}

	p := s.approvals.beginMCPApproval("launch", "token-a", "起動の依頼", nil)
	payload, _ := json.Marshal(map[string]any{"id": p.ID(), "status": "question", "question": "  何に使いますか?  "})
	if status := post(payload); status != http.StatusOK {
		t.Fatalf("質問の判断 = %d, want 200", status)
	}
	if p.Decision() != approvalQuestion || p.Question() != "何に使いますか?" || p.DecidedBy() != approvalDecidedByWeb {
		t.Errorf("決着: decision=%q question=%q by=%q", p.Decision(), p.Question(), p.DecidedBy())
	}

	// 決着済みへの質問は 404。
	payload, _ = json.Marshal(map[string]any{"id": p.ID(), "status": "question", "question": "遅い質問"})
	if status := post(payload); status != http.StatusNotFound {
		t.Errorf("決着済みへの質問 = %d, want 404", status)
	}

	p2 := s.approvals.beginMCPApproval("terminate", "token-a", "終了の依頼", nil)
	// 空の質問は 400 で、依頼は決着しない。
	payload, _ = json.Marshal(map[string]any{"id": p2.ID(), "status": "question", "question": "  "})
	if status := post(payload); status != http.StatusBadRequest {
		t.Errorf("空の質問 = %d, want 400", status)
	}
	// 種類付きの質問も 400。
	payload, _ = json.Marshal(map[string]any{"id": p2.ID(), "status": "question", "question": "なぜ?", "kind": "once"})
	if status := post(payload); status != http.StatusBadRequest {
		t.Errorf("種類付きの質問 = %d, want 400", status)
	}
	// 承認に質問文を付けるのも 400。
	payload, _ = json.Marshal(map[string]any{"id": p2.ID(), "status": "approved", "question": "なぜ?"})
	if status := post(payload); status != http.StatusBadRequest {
		t.Errorf("質問付きの承認 = %d, want 400", status)
	}
	if p2.Decision() != "" {
		t.Errorf("弾いたはずの依頼が決着した: %q", p2.Decision())
	}
}
