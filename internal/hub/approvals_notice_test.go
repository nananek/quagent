package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
)

func TestApprovalRegistryNoticeUpsertAndSettle(t *testing.T) {
	reg := newApprovalRegistry()
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	notice := console.Msg{
		Type: "notice", NoticeKey: "opencode:frm_1", NoticeKind: "question",
		NoticeFields:      []console.NoticeField{{Label: "質問", Text: "どれ？"}},
		NoticeInteractive: true,
		NoticeInputs: []console.NoticeInput{{
			Key: "q0", Label: "選択", Type: "string", Required: true,
			Options: []console.NoticeOption{{Label: "A", Value: "a"}, {Label: "B", Value: "b"}},
		}},
	}
	reg.upsertRun(sess, notice)
	list := reg.list()
	if len(list) != 1 {
		t.Fatalf("通知の登録件数 = %d, want 1", len(list))
	}
	v := list[0]
	if v.ID != "run:r1:notice:opencode:frm_1" || v.Source != approvalSourceRun ||
		v.SessionID != "r1" || v.SessionName != "alpha" || v.Kind != "notice" {
		t.Errorf("通知の一覧項目 = %+v", v)
	}
	if v.Summary["notice_key"] != "opencode:frm_1" || v.Summary["notice_kind"] != "question" ||
		v.Summary["notice_interactive"] != true {
		t.Errorf("通知の summary = %+v", v.Summary)
	}
	if fields, ok := v.Summary["notice_fields"].([]console.NoticeField); !ok || len(fields) != 1 {
		t.Errorf("notice_fields = %#v", v.Summary["notice_fields"])
	}
	if inputs, ok := v.Summary["notice_inputs"].([]console.NoticeInput); !ok || len(inputs) != 1 {
		t.Errorf("notice_inputs = %#v", v.Summary["notice_inputs"])
	}
	if ref, ok := reg.runEntry(v.ID); !ok || ref.Kind != "notice" || ref.Msg.NoticeKey != "opencode:frm_1" {
		t.Errorf("runEntry = %+v ok=%v", ref, ok)
	}

	// 別の notice_key の決着では消えない。
	reg.settleRun("r1", console.Msg{Type: "noticesettled", NoticeKey: "opencode:frm_other"})
	if len(reg.list()) != 1 {
		t.Fatal("別キーの決着で通知が消えた")
	}
	reg.settleRun("r1", console.Msg{Type: "noticesettled", NoticeKey: "opencode:frm_1"})
	if len(reg.list()) != 0 {
		t.Fatal("決着した通知が一覧に残っている")
	}

	// キーの無い通知は登録しない。
	reg.upsertRun(sess, console.Msg{Type: "notice", NoticeKind: "question"})
	if len(reg.list()) != 0 {
		t.Fatal("キーの無い通知が登録された")
	}
}

func TestApprovalsTrackerNoticeAndDecideAPI(t *testing.T) {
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
	postDecide := func(body map[string]any) (int, string) {
		t.Helper()
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		resp, b := postJSON(t, rc, ts.URL+"/api/approvals/decide", payload, nil)
		return resp.StatusCode, string(b)
	}

	notice := console.Msg{
		Type: "notice", NoticeKey: "opencode:frm_track", NoticeKind: "question",
		NoticeFields:      []console.NoticeField{{Label: "質問", Text: "どれ？"}},
		NoticeInteractive: true,
		NoticeInputs: []console.NoticeInput{{
			Key: "q0", Label: "選択", Type: "string", Required: true,
			Options: []console.NoticeOption{{Label: "A", Value: "a"}, {Label: "B", Value: "b"}},
		}},
	}
	fc.send(t, notice)
	id := "run:r1:notice:opencode:frm_track"
	waitRegistered(t, "通知の一覧への反映", func() bool {
		_, ok := s.approvals.runEntry(id)
		return ok
	})

	// 不正な回答は 400 で、コンソールへ送らない。
	status, body := postDecide(map[string]any{
		"id": id, "status": "approved", "notice_answer": map[string]any{"q0": "zzz"},
	})
	if status != http.StatusBadRequest {
		t.Fatalf("不正回答の decide = %d: %s", status, body)
	}
	select {
	case m := <-fc.msgs:
		t.Fatalf("不正回答がコンソールへ送られた: %+v", m)
	default:
	}
	// 必須項目の空欄も 400。
	status, body = postDecide(map[string]any{
		"id": id, "status": "approved", "notice_answer": map[string]any{"q0": ""},
	})
	if status != http.StatusBadRequest || !strings.Contains(body, "必須") {
		t.Fatalf("空欄の decide = %d: %s", status, body)
	}

	// 正しい回答は検証・型変換されて noticeanswer になる。
	status, body = postDecide(map[string]any{
		"id": id, "status": "approved", "notice_answer": map[string]any{"q0": "B"},
	})
	if status != http.StatusOK || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("回答の decide = %d: %s", status, body)
	}
	select {
	case m := <-fc.msgs:
		if m.Type != "noticeanswer" || m.NoticeKey != "opencode:frm_track" ||
			m.Status != access.Approved || m.NoticeKind != "question" {
			t.Fatalf("コンソールへ届いた回答 = %+v", m)
		}
		if got, _ := m.NoticeAnswer["q0"].(string); got != "b" {
			t.Errorf("回答 = %#v, want b", m.NoticeAnswer["q0"])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("回答が console.sock へ届かない")
	}

	// 決着の broadcast で一覧から消える。
	fc.send(t, console.Msg{
		Type: "noticesettled", NoticeKey: "opencode:frm_track",
		Status: access.Approved, NoticeStatus: "回答済み",
	})
	waitRegistered(t, "通知の決着の反映", func() bool {
		_, ok := s.approvals.runEntry(id)
		return !ok
	})

	// 非回答の通知は 400 で返す。
	fc.send(t, console.Msg{
		Type: "notice", NoticeKey: "opencode:frm_readonly", NoticeKind: "form",
		NoticeFields: []console.NoticeField{{Label: "内容", Text: "確認のみ"}},
	})
	readonlyID := "run:r1:notice:opencode:frm_readonly"
	waitRegistered(t, "非回答通知の反映", func() bool {
		_, ok := s.approvals.runEntry(readonlyID)
		return ok
	})
	status, _ = postDecide(map[string]any{
		"id": readonlyID, "status": "approved", "notice_answer": map[string]any{"q0": "a"},
	})
	if status != http.StatusBadRequest {
		t.Errorf("非回答通知への回答 = %d, want 400", status)
	}
}

func TestIsDecisionNoticeAnswer(t *testing.T) {
	if !isDecision("noticeanswer") {
		t.Error("noticeanswer は判断として通すべき")
	}
}

func TestWebNoticeUIHooks(t *testing.T) {
	shared := readAsset(t, "assets/hub-ui.js")
	for _, want := range []string{
		"function noticeTitle(kind)", "function appendNoticeFields(card, fields)",
		"function buildNoticeForm(inputs, onSubmit)", "noticeTitle,", "appendNoticeFields,", "buildNoticeForm,",
	} {
		if !strings.Contains(shared, want) {
			t.Errorf("hub-ui.js に %q が無い", want)
		}
	}
	app := readAsset(t, "assets/app.js")
	for _, want := range []string{
		`type: "noticeanswer"`, "notice_key: noticeKey", "notice_answer: answer",
		`case "notice":`, "notice_fields", "notice_interactive", "notice_inputs",
		`case "noticesettled":`, "回答待ち",
	} {
		if !strings.Contains(app, want) {
			t.Errorf("app.js に %q が無い", want)
		}
	}
	approvals := readAsset(t, "assets/approvals.js")
	for _, want := range []string{
		`case "notice":`, "ui.noticeTitle", "ui.appendNoticeFields", "ui.buildNoticeForm",
		"notice_answer", "回答待ち",
	} {
		if !strings.Contains(approvals, want) {
			t.Errorf("approvals.js に %q が無い", want)
		}
	}
}

func TestApprovalsDecideNoticeLargeMultibyteAnswer(t *testing.T) {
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

	inputs := make([]console.NoticeInput, 0, 5)
	answer := map[string]any{}
	long := strings.Repeat("😀", console.MaxNoticeAnswerRunes)
	for i := 0; i < 5; i++ {
		key := "q" + string(rune('0'+i))
		inputs = append(inputs, console.NoticeInput{Key: key, Label: key, Type: "string"})
		answer[key] = long
	}
	notice := console.Msg{
		Type: "notice", NoticeKey: "opencode:frm_large", NoticeKind: "question",
		NoticeFields:      []console.NoticeField{{Label: "質問", Text: "長文"}},
		NoticeInteractive: true, NoticeInputs: inputs,
	}
	fc.send(t, notice)
	id := "run:r1:notice:opencode:frm_large"
	waitRegistered(t, "長文通知の反映", func() bool {
		_, ok := s.approvals.runEntry(id)
		return ok
	})
	payload, err := json.Marshal(map[string]any{
		"id": id, "status": "approved", "notice_answer": answer,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) <= 8<<10 {
		t.Fatalf("テスト用の JSON が 8 KiB 以下で上限を検証できない: %d", len(payload))
	}
	resp, body := postJSON(t, rc, ts.URL+"/api/approvals/decide", payload, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("大きな回答の decide = %d: %s", resp.StatusCode, body)
	}
	select {
	case m := <-fc.msgs:
		if m.Type != "noticeanswer" || m.NoticeKey != "opencode:frm_large" {
			t.Fatalf("コンソールへ届いた回答 = %+v", m)
		}
		if got, _ := m.NoticeAnswer["q0"].(string); len([]rune(got)) != console.MaxNoticeAnswerRunes {
			t.Errorf("q0 の長さ = %d runes", len([]rune(got)))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("大きな回答が console.sock へ届かない")
	}
}
