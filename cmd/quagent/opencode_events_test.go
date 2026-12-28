package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
)

type noticeRecord struct {
	key     string
	msg     console.Msg
	settled bool
}

type fakeNoticeSink struct {
	mu    sync.Mutex
	notes []noticeRecord
}

func (f *fakeNoticeSink) Notify(key string, msg console.Msg) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notes = append(f.notes, noticeRecord{key: key, msg: msg})
}

func (f *fakeNoticeSink) NotifySettled(key string, msg console.Msg) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notes = append(f.notes, noticeRecord{key: key, msg: msg, settled: true})
}

func (f *fakeNoticeSink) take(t *testing.T) noticeRecord {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.notes) == 0 {
		t.Fatal("通知が届いていない")
	}
	r := f.notes[0]
	f.notes = f.notes[1:]
	return r
}

func postOpencodeEvent(t *testing.T, h http.Handler, body any) *httptest.ResponseRecorder {
	t.Helper()
	var b []byte
	switch v := body.(type) {
	case string:
		b = []byte(v)
	case []byte:
		b = v
	default:
		var err error
		b, err = json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(http.MethodPost, opencodeEventsPath, bytes.NewReader(b))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestOpencodeFormNoticeCreatedAndReplied(t *testing.T) {
	sink := &fakeNoticeSink{}
	h := opencodeEventsHandler(newOpencodeNoticeRelay(sink))
	created := map[string]any{
		"type": "form", "phase": "created", "session_id": "ses-1", "form_id": "frm_1",
		"title": "Questions", "kind": "question",
		"fields": []any{
			map[string]any{
				"key": "q0", "title": "フレームワーク", "description": "どれを使いますか？",
				"type": "string", "required": true, "custom": true,
				"options": []any{
					map[string]any{"label": "React", "value": "react", "description": "UI ライブラリ"},
					map[string]any{"label": "Vue", "value": "vue"},
				},
			},
		},
	}
	rec := postOpencodeEvent(t, h, created)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("created の応答 = %d, want 204", rec.Code)
	}
	got := sink.take(t)
	if got.settled || got.key != "opencode:frm_1" {
		t.Fatalf("通知 = %+v", got)
	}
	if got.msg.Type != "notice" || got.msg.NoticeKind != "question" {
		t.Errorf("通知の種別 = %+v", got.msg)
	}
	if len(got.msg.NoticeFields) != 1 || got.msg.NoticeFields[0].Label != "フレームワーク" {
		t.Fatalf("通知の項目 = %+v", got.msg.NoticeFields)
	}
	if !got.msg.NoticeInteractive || len(got.msg.NoticeInputs) != 1 {
		t.Fatalf("回答入力の仕様 = interactive:%v inputs:%+v", got.msg.NoticeInteractive, got.msg.NoticeInputs)
	}
	in := got.msg.NoticeInputs[0]
	if in.Key != "q0" || in.Label != "フレームワーク" || in.Type != "string" || !in.Custom || len(in.Options) != 2 {
		t.Errorf("入力仕様 = %+v", in)
	}
	if in.Options[0].Label != "React" || in.Options[0].Value != "react" {
		t.Errorf("選択肢 = %+v", in.Options)
	}
	text := got.msg.NoticeFields[0].Text
	for _, want := range []string{"どれを使いますか？", "- React — UI ライブラリ", "- Vue", "（自由入力可）"} {
		if !strings.Contains(text, want) {
			t.Errorf("項目本文に %q が無い: %q", want, text)
		}
	}

	replied := map[string]any{
		"type": "form", "phase": "replied", "session_id": "ses-1", "form_id": "frm_1",
		"answer": map[string]any{"q0": []any{"React", "Vue"}},
	}
	rec = postOpencodeEvent(t, h, replied)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("replied の応答 = %d, want 204", rec.Code)
	}
	got = sink.take(t)
	if !got.settled || got.key != "opencode:frm_1" {
		t.Fatalf("決着通知 = %+v", got)
	}
	if got.msg.Type != "noticesettled" || got.msg.Status != access.Approved {
		t.Errorf("決着通知の種別/状態 = %+v", got.msg)
	}
	if !strings.Contains(got.msg.NoticeStatus, "回答済み") || !strings.Contains(got.msg.NoticeStatus, "フレームワーク: React, Vue") {
		t.Errorf("決着の結果 = %q", got.msg.NoticeStatus)
	}
}

func TestOpencodeFormNoticeWebsearchAndCancelled(t *testing.T) {
	sink := &fakeNoticeSink{}
	h := opencodeEventsHandler(newOpencodeNoticeRelay(sink))
	created := map[string]any{
		"type": "form", "phase": "created", "session_id": "ses-2", "form_id": "frm_2",
		"title": "Web Search", "kind": "websearch.provider",
		"fields": []any{map[string]any{
			"key": "choice", "description": "Allow OpenCode to search the web?",
			"type": "string", "required": true,
			"options": []any{
				map[string]any{"label": "Allow search via Exa", "value": "allow"},
				map[string]any{"label": "Disable web search", "value": "disable"},
			},
		}},
	}
	if rec := postOpencodeEvent(t, h, created); rec.Code != http.StatusNoContent {
		t.Fatalf("created の応答 = %d", rec.Code)
	}
	got := sink.take(t)
	if got.msg.NoticeKind != "websearch" {
		t.Errorf("websearch の NoticeKind = %q", got.msg.NoticeKind)
	}
	if len(got.msg.NoticeFields) != 1 || got.msg.NoticeFields[0].Label != "選択" {
		t.Fatalf("websearch の項目 = %+v", got.msg.NoticeFields)
	}
	if !got.msg.NoticeInteractive {
		t.Errorf("websearch フォームが回答可能になっていない")
	}
	if len(got.msg.NoticeInputs) != 1 || got.msg.NoticeInputs[0].Options[0].Value != "allow" {
		t.Errorf("websearch の入力仕様 = %+v", got.msg.NoticeInputs)
	}
	if !strings.Contains(got.msg.NoticeFields[0].Text, "- Allow search via Exa") {
		t.Errorf("選択肢が無い: %q", got.msg.NoticeFields[0].Text)
	}

	cancelled := map[string]any{
		"type": "form", "phase": "cancelled", "session_id": "ses-2", "form_id": "frm_2",
		"message": "やめた",
	}
	if rec := postOpencodeEvent(t, h, cancelled); rec.Code != http.StatusNoContent {
		t.Fatalf("cancelled の応答 = %d", rec.Code)
	}
	got = sink.take(t)
	if !got.settled || got.msg.Status != access.Denied {
		t.Errorf("cancelled の決着 = %+v", got)
	}
	if got.msg.NoticeStatus != "キャンセル: やめた" {
		t.Errorf("cancelled の結果 = %q", got.msg.NoticeStatus)
	}
}

func TestOpencodeFormNoticeAnswerWithoutCreate(t *testing.T) {
	sink := &fakeNoticeSink{}
	h := opencodeEventsHandler(newOpencodeNoticeRelay(sink))
	replied := map[string]any{
		"type": "form", "phase": "replied", "session_id": "ses", "form_id": "frm_3",
		"answer": map[string]any{"b": []any{"2"}, "a": []any{"1"}},
	}
	if rec := postOpencodeEvent(t, h, replied); rec.Code != http.StatusNoContent {
		t.Fatalf("応答 = %d", rec.Code)
	}
	got := sink.take(t)
	if !strings.Contains(got.msg.NoticeStatus, "a: 1") || !strings.Contains(got.msg.NoticeStatus, "b: 2") {
		t.Errorf("キー順の回答が無い: %q", got.msg.NoticeStatus)
	}
}

func TestOpencodeEventsRejectsBadRequests(t *testing.T) {
	sink := &fakeNoticeSink{}
	h := opencodeEventsHandler(newOpencodeNoticeRelay(sink))

	req := httptest.NewRequest(http.MethodGet, opencodeEventsPath, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
		t.Errorf("GET の応答 = %d Allow=%q", rec.Code, rec.Header().Get("Allow"))
	}

	bad := []any{
		`{"type":"form","phase":"created","form_id":"bad id"}`,
		`{"type":"other","phase":"created","form_id":"frm_1"}`,
		`{"type":"form","phase":"unknown","form_id":"frm_1"}`,
		`{"type":"form","phase":"created","form_id":"frm_1","extra":1}`,
		`{"type":"form","phase":"created","form_id":"frm_1"}{"x":1}`,
	}
	for _, body := range bad {
		if rec := postOpencodeEvent(t, h, body); rec.Code != http.StatusBadRequest {
			t.Errorf("不正な本文 %q の応答 = %d, want 400", body, rec.Code)
		}
	}

	huge := `{"type":"form","phase":"created","form_id":"frm_big","title":"` + strings.Repeat("a", opencodeEventsMaxBody) + `"}`
	if rec := postOpencodeEvent(t, h, huge); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("巨大な本文の応答 = %d, want 413", rec.Code)
	}

	if rec := postOpencodeEvent(t, opencodeEventsHandler(nil), `{}`); rec.Code != http.StatusNoContent {
		t.Errorf("relay 無しの応答 = %d, want 204", rec.Code)
	}
	if len(sink.notes) != 0 {
		t.Errorf("不正な要求で通知が届いた: %+v", sink.notes)
	}
}

func TestOpencodeFormNoticeLimitsAndSanitization(t *testing.T) {
	sink := &fakeNoticeSink{}
	h := opencodeEventsHandler(newOpencodeNoticeRelay(sink))
	fields := make([]any, 0, opencodeMaxNoticeFields+3)
	for i := 0; i < opencodeMaxNoticeFields+3; i++ {
		fields = append(fields, map[string]any{
			"key": "q" + string(rune('0'+i%10)), "description": "line1\nline2\x1b[2J",
		})
	}
	created := map[string]any{
		"type": "form", "phase": "created", "form_id": "frm_4", "kind": "question",
		"fields": fields,
	}
	if rec := postOpencodeEvent(t, h, created); rec.Code != http.StatusNoContent {
		t.Fatalf("応答 = %d", rec.Code)
	}
	got := sink.take(t)
	if len(got.msg.NoticeFields) != opencodeMaxNoticeFields {
		t.Errorf("項目数 = %d, want %d", len(got.msg.NoticeFields), opencodeMaxNoticeFields)
	}
}

func TestOpencodeNoticeWaitAndApplyDecision(t *testing.T) {
	sink := &fakeNoticeSink{}
	relay := newOpencodeNoticeRelay(sink)
	ev := opencodeFormEvent{
		Type: "form", Phase: "created", FormID: "frm_wait", Kind: "question",
		Fields: []opencodeFormField{{
			Key: "q0", Title: "選択", Type: "string", Required: true,
			Options: []opencodeFormOption{{Label: "A", Value: "a"}, {Label: "B", Value: "b"}},
		}},
	}
	relay.Created("opencode:frm_wait", ev)
	if got := sink.take(t); !got.msg.NoticeInteractive {
		t.Fatal("回答可能な通知になっていない")
	}

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer waitCancel()
	done := make(chan noticeWaitOut, 1)
	go func() {
		res, ok := relay.Wait(waitCtx, "opencode:frm_wait", time.Second)
		done <- noticeWaitOut{res: res, ok: ok}
	}()
	waitForNoticeWaiter(t, relay, "opencode:frm_wait")

	applied, err := relay.ApplyDecision(console.Msg{
		Type: opencodeNoticeAnswerDecision, NoticeKey: "opencode:frm_wait",
		Status: access.Approved, NoticeAnswer: map[string]any{"q0": "b"},
	})
	if err != nil || !applied {
		t.Fatalf("ApplyDecision = %v, %v", applied, err)
	}
	got := <-done
	if !got.ok || got.res.Status != "answered" || got.res.Answer["q0"] != "b" {
		t.Fatalf("Wait の結果 = %+v ok=%v", got.res, got.ok)
	}

	// 回答はもう待ち手が無いので false。
	if applied, _ := relay.ApplyDecision(console.Msg{
		Type: opencodeNoticeAnswerDecision, NoticeKey: "opencode:frm_wait",
		Status: access.Approved, NoticeAnswer: map[string]any{"q0": "a"},
	}); applied {
		t.Error("決着済みフォームへの回答が通った")
	}

	// 待ち手が登録される前に回答が届いても、次の Wait で取り出せる。
	relay.Created("opencode:frm_early", opencodeFormEvent{
		Type: "form", Phase: "created", FormID: "frm_early",
		Fields: []opencodeFormField{{Key: "q0", Type: "string"}},
	})
	sink.take(t)
	if applied, _ := relay.ApplyDecision(console.Msg{
		Type: opencodeNoticeAnswerDecision, NoticeKey: "opencode:frm_early",
		Status: access.Approved, NoticeAnswer: map[string]any{"q0": "先着"},
	}); !applied {
		t.Fatal("待ち手前の回答が通らなかった")
	}
	early, ok := relay.Wait(context.Background(), "opencode:frm_early", time.Second)
	if !ok || early.Status != "answered" || early.Answer["q0"] != "先着" {
		t.Fatalf("先着回答の取り出し = %+v ok=%v", early, ok)
	}

	// timeout は pending。
	relay.Created("opencode:frm_pending", opencodeFormEvent{
		Type: "form", Phase: "created", FormID: "frm_pending",
		Fields: []opencodeFormField{{Key: "q0", Type: "string"}},
	})
	sink.take(t)
	res, ok := relay.Wait(context.Background(), "opencode:frm_pending", 20*time.Millisecond)
	if !ok || res.Status != "pending" {
		t.Fatalf("timeout の結果 = %+v ok=%v", res, ok)
	}

	// 画面側で決着すると待ち手は settled で起きる。
	done2 := make(chan noticeWaitOut, 1)
	go func() {
		res, ok := relay.Wait(context.Background(), "opencode:frm_pending", time.Second)
		done2 <- noticeWaitOut{res: res, ok: ok}
	}()
	waitForNoticeWaiter(t, relay, "opencode:frm_pending")
	relay.Settled("opencode:frm_pending", opencodeFormEvent{
		Type: "form", Phase: "cancelled", FormID: "frm_pending", Message: "画面でキャンセル",
	})
	got = <-done2
	if !got.ok || got.res.Status != "settled" {
		t.Fatalf("画面決着後の Wait = %+v ok=%v", got.res, got.ok)
	}
	settled := sink.take(t)
	if settled.msg.NoticeStatus != "キャンセル: 画面でキャンセル" {
		t.Errorf("キャンセル通知 = %q", settled.msg.NoticeStatus)
	}
}

type noticeWaitOut struct {
	res opencodeWaitResult
	ok  bool
}

func waitForNoticeWaiter(t *testing.T, relay *opencodeNoticeRelay, key string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		relay.mu.Lock()
		n := 0
		if f := relay.forms[key]; f != nil {
			n = len(f.waiters)
		}
		relay.mu.Unlock()
		if n > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("待ち手が登録されなかった")
}

func TestOpencodeNoticeNonInteractiveAndFailed(t *testing.T) {
	sink := &fakeNoticeSink{}
	relay := newOpencodeNoticeRelay(sink)
	fields := make([]opencodeFormField, 0, opencodeMaxModalInputs+1)
	for i := 0; i < opencodeMaxModalInputs+1; i++ {
		fields = append(fields, opencodeFormField{Key: "q" + string(rune('0'+i)), Type: "string"})
	}
	relay.Created("opencode:frm_many", opencodeFormEvent{Type: "form", Phase: "created", FormID: "frm_many", Fields: fields})
	got := sink.take(t)
	if got.msg.NoticeInteractive {
		t.Error("項目が 5 個を超えるフォームが回答可能になった")
	}
	if res, ok := relay.Wait(context.Background(), "opencode:frm_many", time.Second); !ok || res.Status != "unavailable" {
		t.Errorf("非回答フォームの Wait = %+v ok=%v", res, ok)
	}
	if res, ok := relay.Wait(context.Background(), "opencode:unknown", time.Second); !ok || res.Status != "settled" {
		t.Errorf("不明フォームの Wait = %+v ok=%v", res, ok)
	}

	relay.Created("opencode:frm_fail", opencodeFormEvent{
		Type: "form", Phase: "created", FormID: "frm_fail",
		Fields: []opencodeFormField{{Key: "q0", Type: "string"}},
	})
	sink.take(t)
	relay.Settled("opencode:frm_fail", opencodeFormEvent{
		Type: "form", Phase: "failed", FormID: "frm_fail", Message: "invalid answer",
	})
	failed := sink.take(t)
	if failed.msg.Status != access.Denied || failed.msg.NoticeStatus != "回答を送信できなかった: invalid answer" {
		t.Errorf("失敗通知 = %+v", failed.msg)
	}
}

func TestOpencodeWaitHandler(t *testing.T) {
	sink := &fakeNoticeSink{}
	relay := newOpencodeNoticeRelay(sink)
	relay.Created("opencode:frm_http", opencodeFormEvent{
		Type: "form", Phase: "created", FormID: "frm_http",
		Fields: []opencodeFormField{{Key: "q0", Type: "string"}},
	})
	sink.take(t)
	h := opencodeWaitHandler(relay)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, opencodeEventsWaitPath,
		strings.NewReader(`{"session_id":"ses-1","form_id":"frm_http"}`))
	done := make(chan struct{})
	go func() {
		h.ServeHTTP(rec, req)
		close(done)
	}()
	waitForNoticeWaiter(t, relay, "opencode:frm_http")
	if applied, _ := relay.ApplyDecision(console.Msg{
		Type: opencodeNoticeAnswerDecision, NoticeKey: "opencode:frm_http",
		Status: access.Approved, NoticeAnswer: map[string]any{"q0": "回答"},
	}); !applied {
		t.Fatal("ApplyDecision が通らなかった")
	}
	<-done
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var res opencodeWaitResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Status != "answered" || res.Answer["q0"] != "回答" {
		t.Errorf("応答 = %+v", res)
	}

	bad := httptest.NewRecorder()
	h.ServeHTTP(bad, httptest.NewRequest(http.MethodPost, opencodeEventsWaitPath, strings.NewReader(`{"form_id":"bad id"}`)))
	if bad.Code != http.StatusBadRequest {
		t.Errorf("不正 form_id の応答 = %d", bad.Code)
	}

	// Discord 未設定相当の nil 中継では unavailable を返してプラグインの待ちを止める。
	nilRec := httptest.NewRecorder()
	opencodeWaitHandler(nil).ServeHTTP(nilRec, httptest.NewRequest(http.MethodPost, opencodeEventsWaitPath, strings.NewReader(`{}`)))
	if nilRec.Code != http.StatusOK || !strings.Contains(nilRec.Body.String(), `"unavailable"`) {
		t.Errorf("nil 中継の応答 = %d %q", nilRec.Code, nilRec.Body.String())
	}
}

type fakeApprovalApplier struct {
	msgs []console.Msg
}

func (f *fakeApprovalApplier) ApplyDecision(msg console.Msg) (bool, error) {
	f.msgs = append(f.msgs, msg)
	return true, nil
}

func TestOpencodeDecisionApplierRoutesFormAnswer(t *testing.T) {
	sink := &fakeNoticeSink{}
	relay := newOpencodeNoticeRelay(sink)
	relay.Created("opencode:frm_route", opencodeFormEvent{
		Type: "form", Phase: "created", FormID: "frm_route",
		Fields: []opencodeFormField{{Key: "q0", Type: "string"}},
	})
	sink.take(t)
	approvals := &fakeApprovalApplier{}
	applier := opencodeDecisionApplier{approvals: approvals, relay: relay}
	done := make(chan noticeWaitOut, 1)
	go func() {
		res, ok := relay.Wait(context.Background(), "opencode:frm_route", time.Second)
		done <- noticeWaitOut{res: res, ok: ok}
	}()
	waitForNoticeWaiter(t, relay, "opencode:frm_route")
	applied, err := applier.ApplyDecision(console.Msg{
		Type: opencodeNoticeAnswerDecision, NoticeKey: "opencode:frm_route",
		Status: access.Approved, NoticeAnswer: map[string]any{"q0": "x"},
	})
	if err != nil || !applied {
		t.Fatalf("フォーム回答のルーティング = %v, %v", applied, err)
	}
	if got := <-done; got.res.Status != "answered" {
		t.Errorf("Wait = %+v", got.res)
	}
	if len(approvals.msgs) != 0 {
		t.Errorf("フォーム回答が承認側へ流れた: %+v", approvals.msgs)
	}
	if applied, err := applier.ApplyDecision(console.Msg{Type: "decide", ID: 1}); err != nil || !applied {
		t.Fatalf("承認判断のルーティング = %v, %v", applied, err)
	}
	if len(approvals.msgs) != 1 || approvals.msgs[0].Type != "decide" {
		t.Errorf("承認側へ流れなかった: %+v", approvals.msgs)
	}
}

// TestOpencodeEventsCollectFormsWithoutSink は Discord の送り先が無くても
// 未回答フォームを relay が保持し、hub 向けの observer に届けることを確かめる。
func TestOpencodeEventsCollectFormsWithoutSink(t *testing.T) {
	relay := newOpencodeNoticeRelay(nil)
	snapshots := make(chan []console.OpenCodeForm, 8)
	relay.SetFormsObserver(func(forms []console.OpenCodeForm) {
		snapshots <- append([]console.OpenCodeForm(nil), forms...)
	})
	<-snapshots // 設定直後の空スナップショット

	h := opencodeEventsHandler(relay)
	created := map[string]any{
		"type": "form", "phase": "created", "session_id": "ses-1", "form_id": "frm_nosink",
		"title": "Questions", "kind": "question",
		"fields": []any{map[string]any{
			"key": "q0", "title": "フレームワーク", "description": "どれを使いますか？", "type": "string",
		}},
	}
	if rec := postOpencodeEvent(t, h, created); rec.Code != http.StatusNoContent {
		t.Fatalf("created の応答 = %d, want 204", rec.Code)
	}
	forms := relay.ActiveForms()
	if len(forms) != 1 || forms[0].ID != "frm_nosink" || forms[0].SessionID != "ses-1" ||
		forms[0].Title != "Questions" || !strings.Contains(forms[0].Summary, "フレームワーク") {
		t.Fatalf("ActiveForms = %+v", forms)
	}
	select {
	case got := <-snapshots:
		if len(got) != 1 || got[0].ID != "frm_nosink" {
			t.Fatalf("observer の通知 = %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("observer にフォームが届かない")
	}

	// 送り先が無いときの回答待ちは unavailable (プラグインを待たせ続けない)。
	waitRec := httptest.NewRecorder()
	opencodeWaitHandler(relay).ServeHTTP(waitRec, httptest.NewRequest(http.MethodPost,
		opencodeEventsWaitPath, strings.NewReader(`{"session_id":"ses-1","form_id":"frm_nosink"}`)))
	if waitRec.Code != http.StatusOK || !strings.Contains(waitRec.Body.String(), `"unavailable"`) {
		t.Fatalf("送り先なしの wait = %d %q", waitRec.Code, waitRec.Body.String())
	}

	replied := map[string]any{
		"type": "form", "phase": "replied", "session_id": "ses-1", "form_id": "frm_nosink",
		"answer": map[string]any{"q0": []any{"react"}},
	}
	if rec := postOpencodeEvent(t, h, replied); rec.Code != http.StatusNoContent {
		t.Fatalf("replied の応答 = %d, want 204", rec.Code)
	}
	if forms := relay.ActiveForms(); len(forms) != 0 {
		t.Errorf("replied 後の ActiveForms = %+v", forms)
	}
	select {
	case got := <-snapshots:
		if len(got) != 0 {
			t.Errorf("replied 後の observer の通知 = %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("observer に消滅が届かない")
	}
}

// TestOpencodeNoticeRelayActiveForms は relay の未回答フォームが ActiveForms と
// observer に反映され、回答・決着で消えることを確かめる。
func TestOpencodeNoticeRelayActiveForms(t *testing.T) {
	sink := &fakeNoticeSink{}
	relay := newOpencodeNoticeRelay(sink)
	var mu sync.Mutex
	var snapshots [][]console.OpenCodeForm
	relay.SetFormsObserver(func(forms []console.OpenCodeForm) {
		mu.Lock()
		defer mu.Unlock()
		snapshots = append(snapshots, append([]console.OpenCodeForm(nil), forms...))
	})
	lastSnapshot := func() []console.OpenCodeForm {
		mu.Lock()
		defer mu.Unlock()
		if len(snapshots) == 0 {
			t.Fatal("フォームの通知が無い")
		}
		return snapshots[len(snapshots)-1]
	}

	relay.Created("opencode:frm_active", opencodeFormEvent{
		Type: "form", Phase: "created", SessionID: "ses-1", FormID: "frm_active",
		Title: "Questions", Kind: "question",
		Fields: []opencodeFormField{{
			Key: "q0", Title: "フレームワーク", Description: "どれを使いますか？", Type: "string",
			Options: []opencodeFormOption{{Label: "React", Value: "react"}},
		}},
	})
	sink.take(t)
	forms := relay.ActiveForms()
	if len(forms) != 1 {
		t.Fatalf("ActiveForms = %+v", forms)
	}
	if forms[0].ID != "frm_active" || forms[0].SessionID != "ses-1" ||
		forms[0].Title != "Questions" || !strings.Contains(forms[0].Summary, "フレームワーク: どれを使いますか？") {
		t.Errorf("ActiveForms[0] = %+v", forms[0])
	}
	if got := lastSnapshot(); len(got) != 1 || got[0].ID != "frm_active" {
		t.Errorf("observer の初期通知 = %+v", got)
	}

	// 回答済み (result あり) は未回答フォームから外れる。
	if applied, err := relay.ApplyDecision(console.Msg{
		Type: opencodeNoticeAnswerDecision, NoticeKey: "opencode:frm_active",
		Status: access.Approved, NoticeAnswer: map[string]any{"q0": "react"},
	}); err != nil || !applied {
		t.Fatalf("ApplyDecision = %v, %v", applied, err)
	}
	if forms := relay.ActiveForms(); len(forms) != 0 {
		t.Errorf("回答後の ActiveForms = %+v", forms)
	}
	if got := lastSnapshot(); len(got) != 0 {
		t.Errorf("回答後の observer = %+v", got)
	}

	// 決着 (削除) でも observer が空を配る。
	relay.Created("opencode:frm_settle", opencodeFormEvent{
		Type: "form", Phase: "created", SessionID: "ses-1", FormID: "frm_settle",
		Title: "Web Search", Kind: "websearch.provider",
		Fields: []opencodeFormField{{Key: "choice", Type: "string"}},
	})
	sink.take(t)
	if got := lastSnapshot(); len(got) != 1 || got[0].ID != "frm_settle" || got[0].Title != "Web Search" {
		t.Errorf("2 件目の observer = %+v", got)
	}
	relay.Settled("opencode:frm_settle", opencodeFormEvent{
		Type: "form", Phase: "cancelled", SessionID: "ses-1", FormID: "frm_settle",
	})
	sink.take(t)
	if forms := relay.ActiveForms(); len(forms) != 0 {
		t.Errorf("決着後の ActiveForms = %+v", forms)
	}
	if got := lastSnapshot(); len(got) != 0 {
		t.Errorf("決着後の observer = %+v", got)
	}
}

func TestOpencodeNoticeRelayFanoutAndNoticeKey(t *testing.T) {
	direct := &fakeNoticeSink{}
	consoleSink := &fakeNoticeSink{}
	relay := newOpencodeNoticeRelay(direct)
	relay.AddSink(consoleSink)
	relay.Created("opencode:frm_fanout", opencodeFormEvent{
		Type: "form", Phase: "created", FormID: "frm_fanout", Kind: "question",
		Fields: []opencodeFormField{{Key: "q0", Type: "string"}},
	})
	for name, sink := range map[string]*fakeNoticeSink{"直接": direct, "コンソール": consoleSink} {
		got := sink.take(t)
		if got.key != "opencode:frm_fanout" || got.msg.Type != "notice" ||
			got.msg.NoticeKey != "opencode:frm_fanout" || got.settled {
			t.Errorf("%s への通知 = %+v", name, got)
		}
	}
	relay.Settled("opencode:frm_fanout", opencodeFormEvent{
		Type: "form", Phase: "cancelled", FormID: "frm_fanout", Message: "やめた",
	})
	for name, sink := range map[string]*fakeNoticeSink{"直接": direct, "コンソール": consoleSink} {
		got := sink.take(t)
		if got.key != "opencode:frm_fanout" || got.msg.Type != "noticesettled" ||
			got.msg.NoticeKey != "opencode:frm_fanout" || !got.settled {
			t.Errorf("%s への決着 = %+v", name, got)
		}
	}
}
