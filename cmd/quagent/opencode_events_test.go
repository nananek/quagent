package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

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
