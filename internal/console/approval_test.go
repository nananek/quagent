package console

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/access"
)

type recordingObserver struct {
	ch chan Msg
}

func (o *recordingObserver) Observe(m Msg) {
	select {
	case o.ch <- m:
	default:
	}
}

func newRecordingObserver() *recordingObserver {
	return &recordingObserver{ch: make(chan Msg, 256)}
}

func waitObserved(t *testing.T, o *recordingObserver, what string, pred func(Msg) bool) Msg {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case m := <-o.ch:
			if pred(m) {
				return m
			}
		case <-deadline:
			t.Fatalf("%s を待っているが来ない", what)
		}
	}
}

func newTestConsole(t *testing.T) (*Server, *access.Manager) {
	t.Helper()
	dir := t.TempDir()
	m, err := access.NewManager(noApply{}, filepath.Join(dir, "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, filepath.Join(dir, "console.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, m
}

// TestSetApprovalObserverReplaysPendingAndQuestion は、オブザーバ設定時に
// 保留中の申請を流し、決着 (問い返しを含む) が Status / Kind / Question 付きで
// 届くことを確かめる。
func TestSetApprovalObserverReplaysPendingAndQuestion(t *testing.T) {
	s, m := newTestConsole(t)
	// オブザーバ設定前に申請を積んでおく。
	req, err := m.Submit([]string{"example.com"}, "理由")
	if err != nil {
		t.Fatal(err)
	}
	rr, err := m.SubmitRelaxation(access.Relaxation{Host: "api.example.com", Headers: []string{"Authorization"}}, "緩和の理由")
	if err != nil {
		t.Fatal(err)
	}

	o := newRecordingObserver()
	s.SetApprovalObserver(o)

	gotReq := waitObserved(t, o, "request", func(m Msg) bool {
		return m.Type == "request" && m.ID == req.ID
	})
	if len(gotReq.Domains) != 1 || gotReq.Domains[0] != "example.com" || gotReq.Reason != "理由" {
		t.Errorf("request = %+v", gotReq)
	}
	waitObserved(t, o, "relaxrequest", func(m Msg) bool {
		return m.Type == "relaxrequest" && m.ID == rr.ID && m.RelaxHost == "api.example.com"
	})

	if err := m.Decide(req.ID, access.Decision{Status: access.Question, Question: "何に使う?"}); err != nil {
		t.Fatal(err)
	}
	gotSettled := waitObserved(t, o, "settled", func(m Msg) bool {
		return m.Type == "settled" && m.ID == req.ID
	})
	if gotSettled.Status != access.Question || gotSettled.Question != "何に使う?" {
		t.Errorf("settled = %+v", gotSettled)
	}

	if err := m.DecideRelaxation(rr.ID, access.Decision{Status: access.Question, Question: "どの API?"}); err != nil {
		t.Fatal(err)
	}
	gotRelax := waitObserved(t, o, "relaxsettled", func(m Msg) bool {
		return m.Type == "relaxsettled" && m.ID == rr.ID
	})
	if gotRelax.Status != access.Question || gotRelax.Question != "どの API?" {
		t.Errorf("relaxsettled = %+v", gotRelax)
	}

	// nil に戻しても落ちない。
	s.SetApprovalObserver(nil)
}

// TestApplyDecisionRequestAndRelaxation は Discord など外部からの判断を適用し、
// 二重回答 (後着) が applied=false で無視されることを確かめる。
func TestApplyDecisionRequestAndRelaxation(t *testing.T) {
	_, m := newTestConsole(t)

	req, err := m.Submit([]string{"example.com"}, "理由")
	if err != nil {
		t.Fatal(err)
	}
	applied, err := (&Server{m: m}).ApplyDecision(Msg{Type: "decide", ID: req.ID, Status: access.Approved, Kind: access.Once})
	if !applied || err != nil {
		t.Fatalf("ApplyDecision decide: applied=%v err=%v", applied, err)
	}
	res, ok := m.Settled(req.ID)
	if !ok || res.Status != access.Approved || res.Kind != access.Once {
		t.Fatalf("Settled = %+v ok=%v", res, ok)
	}
	applied, err = (&Server{m: m}).ApplyDecision(Msg{Type: "decide", ID: req.ID, Status: access.Denied})
	if applied || err == nil {
		t.Fatalf("後着の decide が適用された: applied=%v err=%v", applied, err)
	}
	if res2, _ := m.Settled(req.ID); res2.Status != access.Approved {
		t.Fatalf("結果が変わった: %+v", res2)
	}

	rr, err := m.SubmitRelaxation(access.Relaxation{Host: "api.example.com"}, "理由")
	if err != nil {
		t.Fatal(err)
	}
	applied, err = (&Server{m: m}).ApplyDecision(Msg{Type: "relaxdecide", ID: rr.ID, Status: access.Approved, Kind: access.Once})
	if !applied || err != nil {
		t.Fatalf("ApplyDecision relaxdecide: applied=%v err=%v", applied, err)
	}
	if res, ok := m.SettledRelaxation(rr.ID); !ok || res.Status != access.Approved {
		t.Fatalf("SettledRelaxation = %+v ok=%v", res, ok)
	}
	applied, err = (&Server{m: m}).ApplyDecision(Msg{Type: "relaxdecide", ID: rr.ID, Status: access.Denied})
	if applied || err == nil {
		t.Fatalf("後着の relaxdecide が適用された: applied=%v err=%v", applied, err)
	}

	// 未知の種別・不正な状態はエラー。
	if applied, err := (&Server{m: m}).ApplyDecision(Msg{Type: "bogus"}); applied || err == nil {
		t.Errorf("未知の種別: applied=%v err=%v", applied, err)
	}
}

// TestApplyDecisionPRAndDocker は PR / Docker の承認を外部から決着させ、
// 二重回答が applied=false になることを確かめる。
func TestApplyDecisionPRAndDocker(t *testing.T) {
	s, _ := newTestConsole(t)
	o := newRecordingObserver()
	s.SetApprovalObserver(o)

	prErr := make(chan error, 1)
	go func() {
		prErr <- s.AskPR(PRInfo{Branch: "feat/x", Base: "main", FromBranch: "existing-pr", Title: "t"})
	}()
	prMsg := waitObserved(t, o, "prrequest", func(m Msg) bool { return m.Type == "prrequest" })
	if prMsg.FromBranch != "existing-pr" {
		t.Fatalf("from_branch = %q, want existing-pr", prMsg.FromBranch)
	}
	if applied, err := s.ApplyDecision(Msg{Type: "prdecide", ID: prMsg.ID, Status: access.Denied}); !applied || err != nil {
		t.Fatalf("prdecide: applied=%v err=%v", applied, err)
	}
	if err := <-prErr; err == nil {
		t.Fatal("拒否したのに AskPR が成功した")
	}
	if applied, err := s.ApplyDecision(Msg{Type: "prdecide", ID: prMsg.ID, Status: access.Approved}); applied || err != nil {
		t.Fatalf("後着の prdecide: applied=%v err=%v", applied, err)
	}
	if applied, err := s.ApplyDecision(Msg{Type: "prdecide", ID: prMsg.ID, Status: access.Question, Question: "?"}); applied || err != nil {
		t.Fatalf("後着の prdecide question: applied=%v err=%v", applied, err)
	}

	// 質問は PR を決着させ、質問文を AskPR に返す。空の質問や不正な状態は拒否する。
	prErr = make(chan error, 1)
	go func() {
		prErr <- s.AskPR(PRInfo{Branch: "feat/q", Base: "main", Title: "t"})
	}()
	prMsg = waitObserved(t, o, "prrequest", func(m Msg) bool { return m.Type == "prrequest" && m.Branch == "feat/q" })
	if applied, err := s.ApplyDecision(Msg{Type: "prdecide", ID: prMsg.ID, Status: access.Question}); applied || err == nil {
		t.Fatalf("空の質問: applied=%v err=%v", applied, err)
	}
	if applied, err := s.ApplyDecision(Msg{Type: "prdecide", ID: prMsg.ID, Status: access.Question, Question: "根拠は?"}); !applied || err != nil {
		t.Fatalf("prdecide question: applied=%v err=%v", applied, err)
	}
	var qe *PRQuestionError
	if err := <-prErr; !errors.As(err, &qe) || qe.Question != "根拠は?" {
		t.Fatalf("質問の AskPR = %v, want 根拠は?", err)
	}
	settled := waitObserved(t, o, "prsettled", func(m Msg) bool { return m.Type == "prsettled" && m.ID == prMsg.ID })
	if settled.Status != access.Question || settled.Question != "根拠は?" {
		t.Fatalf("質問の prsettled = %+v", settled)
	}
	if applied, err := s.ApplyDecision(Msg{Type: "prdecide", ID: prMsg.ID, Status: access.Question, Question: "?"}); applied || err != nil {
		t.Fatalf("決着後の prdecide: applied=%v err=%v", applied, err)
	}

	dockerErr := make(chan error, 1)
	go func() {
		dockerErr <- s.AskDockerDownload(DockerImageInfo{Registry: "docker.io", Repository: "library/golang", Reference: "1.24"})
	}()
	dockerMsg := waitObserved(t, o, "dockerrequest", func(m Msg) bool { return m.Type == "dockerrequest" })
	if applied, err := s.ApplyDecision(Msg{Type: "dockerdecide", ID: dockerMsg.ID, Status: access.Approved}); !applied || err != nil {
		t.Fatalf("dockerdecide: applied=%v err=%v", applied, err)
	}
	if err := <-dockerErr; err != nil {
		t.Fatalf("承認したのに AskDockerDownload が失敗: %v", err)
	}
	if applied, err := s.ApplyDecision(Msg{Type: "dockerdecide", ID: dockerMsg.ID, Status: access.Denied}); applied || err != nil {
		t.Fatalf("後着の dockerdecide: applied=%v err=%v", applied, err)
	}
	if applied, err := s.ApplyDecision(Msg{Type: "dockerdecide", ID: dockerMsg.ID, Status: access.Question}); applied || err == nil {
		t.Fatalf("不正な dockerdecide: applied=%v err=%v", applied, err)
	}
}

// TestApplyDecisionClipAndBatch はクリップボードとパッケージ取得の承認を
// 外部から決着させ、後着・古い版・不正な種別を拒否することを確かめる。
func TestApplyDecisionClipAndBatch(t *testing.T) {
	s, _ := newTestConsole(t)
	o := newRecordingObserver()
	s.SetApprovalObserver(o)

	var copied []byte
	s.Clipboard = func(b []byte) error {
		copied = append([]byte(nil), b...)
		return nil
	}
	s.onClipboard(Msg{Data: []byte("copied text")})
	clipMsg := waitObserved(t, o, "clip", func(m Msg) bool { return m.Type == "clip" })
	if applied, err := s.ApplyDecision(Msg{Type: "clipdecide", ID: clipMsg.ID, Status: access.Approved}); !applied || err != nil {
		t.Fatalf("clipdecide: applied=%v err=%v", applied, err)
	}
	if string(copied) != "copied text" {
		t.Fatalf("copied = %q", copied)
	}
	if applied, err := s.ApplyDecision(Msg{Type: "clipdecide", ID: clipMsg.ID, Status: access.Denied}); applied || err != nil {
		t.Fatalf("後着の clipdecide: applied=%v err=%v", applied, err)
	}
	if applied, err := s.ApplyDecision(Msg{Type: "clipdecide", ID: clipMsg.ID, Status: access.Question}); applied || err == nil {
		t.Fatalf("不正な clipdecide: applied=%v err=%v", applied, err)
	}

	// バッチ: 合流で版が進んだら古い版の承認は無視され、現在の版で決着する。
	batchErr := make(chan error, 1)
	go func() {
		kind, err := s.AskBatchDownload(BatchDownloadInfo{
			Ecosystem: "npm",
			Items:     []BatchItem{{Ecosystem: "npm", Name: "left-pad"}},
		})
		if err == nil && kind != access.Once {
			err = &unexpectedKindError{kind}
		}
		batchErr <- err
	}()
	first := waitObserved(t, o, "batchrequest", func(m Msg) bool { return m.Type == "batchrequest" })
	// 合流させて revision を進める。
	secondErr := make(chan error, 1)
	go func() {
		_, err := s.AskBatchDownload(BatchDownloadInfo{
			Ecosystem: "npm",
			Items:     []BatchItem{{Ecosystem: "npm", Name: "express"}},
		})
		secondErr <- err
	}()
	updated := waitObserved(t, o, "batchrequest", func(m Msg) bool {
		return m.Type == "batchrequest" && m.ID == first.ID && m.BatchRevision > first.BatchRevision
	})
	// 古い版での承認は applied=false で、ダイアログは残る。
	applied, err := s.ApplyDecision(Msg{Type: "batchdecide", ID: first.ID, Status: access.Approved, Kind: access.Once, BatchRevision: first.BatchRevision})
	if applied || err != nil {
		t.Fatalf("古い版の batchdecide: applied=%v err=%v", applied, err)
	}
	if len(s.m.Pending()) != 0 {
		t.Fatal("access 側に pending が残っている")
	}
	if applied, err := s.ApplyDecision(Msg{Type: "batchdecide", ID: first.ID, Status: access.Approved, Kind: access.Always, BatchRevision: updated.BatchRevision}); applied || err == nil {
		t.Fatalf("不正な種別の batchdecide: applied=%v err=%v", applied, err)
	}
	if applied, err := s.ApplyDecision(Msg{Type: "batchdecide", ID: first.ID, Status: access.Approved, Kind: access.Once, BatchRevision: updated.BatchRevision}); !applied || err != nil {
		t.Fatalf("現在の版の batchdecide: applied=%v err=%v", applied, err)
	}
	if err := <-batchErr; err != nil {
		t.Fatalf("1 つ目の AskBatchDownload: %v", err)
	}
	if err := <-secondErr; err != nil {
		t.Fatalf("2 つ目の AskBatchDownload: %v", err)
	}
	if applied, err := s.ApplyDecision(Msg{Type: "batchdecide", ID: first.ID, Status: access.Approved, Kind: access.Once, BatchRevision: updated.BatchRevision}); applied || err != nil {
		t.Fatalf("後着の batchdecide: applied=%v err=%v", applied, err)
	}
}

type unexpectedKindError struct{ kind access.Kind }

func (e *unexpectedKindError) Error() string { return "unexpected kind: " + string(e.kind) }
