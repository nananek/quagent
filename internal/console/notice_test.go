package console

import (
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/access"
)

func dialConsoleUI(t *testing.T, sock string) (*json.Encoder, *json.Decoder) {
	t.Helper()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	enc, dec := json.NewEncoder(c), json.NewDecoder(c)
	if err := enc.Encode(Msg{Type: "ui"}); err != nil {
		t.Fatal(err)
	}
	return enc, dec
}

func readConsoleMsg(t *testing.T, dec *json.Decoder, pred func(Msg) bool) Msg {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_ = dec.Buffered()
		var msg Msg
		if err := dec.Decode(&msg); err != nil {
			t.Fatalf("メッセージを読めない: %v", err)
		}
		if pred(msg) {
			return msg
		}
	}
	t.Fatal("待っているメッセージが来ない")
	return Msg{}
}

func TestServerNoticeBroadcastReplayAndSettle(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "console.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(dir, "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	_, dec1 := dialConsoleUI(t, sock)
	notice := Msg{
		Type: "notice", NoticeKind: "question",
		NoticeFields:      []NoticeField{{Label: "質問", Text: "どれ？"}},
		NoticeInteractive: true,
		NoticeInputs: []NoticeInput{{
			Key: "q0", Label: "選択", Type: "string", Required: true,
			Options: []NoticeOption{{Label: "A", Value: "a"}, {Label: "B", Value: "b"}},
		}},
	}
	s.Notify("opencode:frm_1", notice)

	got1 := readConsoleMsg(t, dec1, func(m Msg) bool { return m.Type == "notice" })
	if got1.NoticeKey != "opencode:frm_1" || got1.NoticeKind != "question" ||
		len(got1.NoticeFields) != 1 || !got1.NoticeInteractive || len(got1.NoticeInputs) != 1 {
		t.Fatalf("通知の配信 = %+v", got1)
	}

	// 後から接続した UI にも未決着の通知が再送される。
	_, dec2 := dialConsoleUI(t, sock)
	got2 := readConsoleMsg(t, dec2, func(m Msg) bool { return m.Type == "notice" })
	if got2.NoticeKey != "opencode:frm_1" || len(got2.NoticeInputs) != 1 {
		t.Fatalf("後着 UI への再送 = %+v", got2)
	}

	s.NotifySettled("opencode:frm_1", Msg{
		Type: "noticesettled", NoticeKind: "question",
		NoticeStatus: "回答済み", Status: access.Approved,
	})
	for name, dec := range map[string]*json.Decoder{"既存1": dec1, "既存2": dec2} {
		settled := readConsoleMsg(t, dec, func(m Msg) bool { return m.Type == "noticesettled" })
		if settled.NoticeKey != "opencode:frm_1" || settled.Status != access.Approved {
			t.Fatalf("%s への決着 = %+v", name, settled)
		}
	}

	// 決着した通知は新しい UI に再送しない。
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := json.NewEncoder(c).Encode(Msg{Type: "ui"}); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	var extra Msg
	if err := json.NewDecoder(c).Decode(&extra); err == nil {
		t.Fatalf("決着済みの通知が再送された: %+v", extra)
	}
}

type recordingNoticeAnswerer struct {
	mu         sync.Mutex
	msgs       []Msg
	used       bool
	acceptOnly bool
	ch         chan Msg
}

func (a *recordingNoticeAnswerer) ApplyDecision(m Msg) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.acceptOnly && a.used {
		return false, nil
	}
	a.used = true
	a.msgs = append(a.msgs, m)
	if a.ch != nil {
		select {
		case a.ch <- m:
		default:
		}
	}
	return true, nil
}

func TestServerApplyDecisionNoticeAnswer(t *testing.T) {
	s, _ := newTestConsole(t)
	s.Notify("opencode:frm_1", Msg{
		Type: "notice", NoticeKind: "question", NoticeInteractive: true,
		NoticeInputs: []NoticeInput{{
			Key: "q0", Label: "選択", Type: "string", Required: true,
			Options: []NoticeOption{{Label: "A", Value: "a"}, {Label: "B", Value: "b"}},
		}},
	})
	a := &recordingNoticeAnswerer{acceptOnly: true}
	s.SetNoticeAnswerer(a)

	applied, err := s.ApplyDecision(Msg{
		Type: "noticeanswer", NoticeKey: "opencode:frm_1",
		Status: access.Approved, NoticeAnswer: map[string]any{"q0": "B"},
	})
	if err != nil || !applied {
		t.Fatalf("ApplyDecision = %v, %v", applied, err)
	}
	if len(a.msgs) != 1 || a.msgs[0].NoticeKey != "opencode:frm_1" {
		t.Fatalf("中継へ渡った回答 = %+v", a.msgs)
	}
	if got, _ := a.msgs[0].NoticeAnswer["q0"].(string); got != "b" {
		t.Errorf("正規化後の回答 = %#v, want b", a.msgs[0].NoticeAnswer["q0"])
	}

	// 後着は applied=false で拒否される。
	applied, err = s.ApplyDecision(Msg{
		Type: "noticeanswer", NoticeKey: "opencode:frm_1",
		Status: access.Approved, NoticeAnswer: map[string]any{"q0": "a"},
	})
	if err != nil || applied {
		t.Fatalf("後着の ApplyDecision = %v, %v", applied, err)
	}

	// 入力仕様に反する回答は中継へ渡さず拒否する。
	applied, err = s.ApplyDecision(Msg{
		Type: "noticeanswer", NoticeKey: "opencode:frm_1",
		Status: access.Approved, NoticeAnswer: map[string]any{"q0": "zzz"},
	})
	if applied || err == nil || !strings.Contains(err.Error(), "選択肢") {
		t.Fatalf("不正回答の ApplyDecision = %v, %v", applied, err)
	}
}

func TestServerServeAcceptsNoticeAnswer(t *testing.T) {
	s, _ := newTestConsole(t)
	s.Notify("opencode:frm_serve", Msg{
		Type: "notice", NoticeKind: "question", NoticeInteractive: true,
		NoticeInputs: []NoticeInput{{Key: "q0", Label: "選択", Type: "string", Required: true,
			Options: []NoticeOption{{Label: "A", Value: "a"}}}},
	})
	a := &recordingNoticeAnswerer{ch: make(chan Msg, 1)}
	s.SetNoticeAnswerer(a)

	enc, _ := dialConsoleUI(t, s.sock)
	if err := enc.Encode(Msg{
		Type: "noticeanswer", NoticeKey: "opencode:frm_serve",
		Status: access.Approved, NoticeAnswer: map[string]any{"q0": "A"},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-a.ch:
		if got.Type != "noticeanswer" || got.NoticeKey != "opencode:frm_serve" {
			t.Fatalf("serve から渡った回答 = %+v", got)
		}
		if v, _ := got.NoticeAnswer["q0"].(string); v != "a" {
			t.Errorf("正規化後の回答 = %#v, want a", got.NoticeAnswer["q0"])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("serve が noticeanswer を受け付けない")
	}
}
