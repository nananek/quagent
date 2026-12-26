package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// opencode のターン待ちとイベント配信の状態。
const (
	openCodeTurnStateIdle         = "idle"
	openCodeTurnStateBusy         = "busy"
	openCodeTurnStateWaitingInput = "waiting_input"
)

// mcpOpenCodeWait は wait_opencode_turn の 1 回の呼び出しで待つ上限。
// テストで短くできるよう変数にする。
var mcpOpenCodeWait = 50 * time.Second

// openCodeTurnPollInterval は opencode の状態を観察する間隔。
// テストで短くできるよう変数にする。
var openCodeTurnPollInterval = time.Second

// openCodePendingForm は待機中の入力を表す 1 件。
type openCodePendingForm struct {
	Kind      string `json:"kind"`
	ID        string `json:"id"`
	Title     string `json:"title"`
	Summary   string `json:"summary"`
	SessionID string `json:"-"`
}

// openCodeTurnState は wait_opencode_turn と SSE が返すスナップショット。
// DescendantsRunning は取得できたときだけ入れる (0 件と取得失敗を区別する)。
type openCodeTurnState struct {
	State              string                `json:"state"`
	Outcome            string                `json:"outcome"`
	Busy               bool                  `json:"busy"`
	Idle               string                `json:"idle"`
	Updated            string                `json:"updated"`
	Tokens             openCodeTokenUsage    `json:"tokens"`
	Pending            []openCodePendingForm `json:"pending,omitempty"`
	DescendantsRunning *int                  `json:"descendants_running,omitempty"`
	DescendantsError   string                `json:"descendants_error,omitempty"`
}

func openCodeTurnStateFrom(st openCodeState) openCodeTurnState {
	state := openCodeTurnStateIdle
	if st.Busy {
		state = openCodeTurnStateBusy
	}
	return openCodeTurnState{
		State: state, Outcome: st.Outcome, Busy: st.Busy,
		Idle: st.Idle, Updated: st.Updated, Tokens: st.Tokens,
	}
}

// openCodeTurnSnapshot は未回答フォームと opencode の現在状態をまとめて読む。
// フォームがあれば state を waiting_input にし、pending を付ける。
func (s *Server) openCodeTurnSnapshot(ctx context.Context, sess *Session, sessionID string) (openCodeTurnState, <-chan struct{}, error) {
	pending, waitCh := s.openCodeFormsSnapshot(sess.ID, sessionID)
	st, err := s.fetchOpenCodeState(ctx, sess, sessionID)
	if err != nil {
		if len(pending) > 0 {
			return openCodeTurnState{
				State: openCodeTurnStateWaitingInput, Pending: pending,
			}, waitCh, nil
		}
		return openCodeTurnState{}, waitCh, err
	}
	out := openCodeTurnStateFrom(st)
	if len(pending) > 0 {
		out.State = openCodeTurnStateWaitingInput
		out.Pending = pending
	}
	return out, waitCh, nil
}

// waitOpenCodeTurn は opencode の 1 ターンを待ち、返り値に実行中の子孫
// セッション件数を添える。子孫の取得に失敗しても待ちの結果はそのまま返し、
// 失敗理由を DescendantsError に入れる。
func (s *Server) waitOpenCodeTurn(ctx context.Context, sess *Session, sessionID string, timeoutS int) (openCodeTurnState, error) {
	out, err := s.waitOpenCodeTurnCore(ctx, sess, sessionID, timeoutS)
	if err != nil {
		return out, err
	}
	count, derr := s.fetchOpenCodeDescendantsRunning(context.WithoutCancel(ctx), sess, sessionID)
	if derr != nil {
		out.DescendantsError = derr.Error()
	} else {
		out.DescendantsRunning = &count
	}
	return out, nil
}

// waitOpenCodeTurnCore は opencode の 1 ターンを待つ。現在の busy/idle を基準にし、
// busy > idle を一度見たあとに idle >= busy へ戻ったら idle として返す。
// timeout 時は現在のスナップショットをそのまま返す (busy なら state=busy、
// ターンが起きていない・終わっているなら state=idle)。
func (s *Server) waitOpenCodeTurnCore(ctx context.Context, sess *Session, sessionID string, timeoutS int) (openCodeTurnState, error) {
	if timeoutS < 0 {
		return openCodeTurnState{}, errors.New("timeout_s の値が不正")
	}
	wait := mcpOpenCodeWait
	if timeoutS > 0 {
		if req := time.Duration(timeoutS) * time.Second; req < wait {
			wait = req
		}
	}
	deadline := time.Now().Add(wait)
	interval := openCodeTurnPollInterval
	if interval <= 0 {
		interval = time.Second
	}

	snap, waitCh, err := s.openCodeTurnSnapshot(ctx, sess, sessionID)
	if err != nil {
		return openCodeTurnState{}, err
	}
	if snap.State == openCodeTurnStateWaitingInput {
		return snap, nil
	}
	seenBusy := snap.Busy

	timeoutSnapshot := func() (openCodeTurnState, error) {
		final, _, err := s.openCodeTurnSnapshot(ctx, sess, sessionID)
		if err != nil {
			return openCodeTurnState{}, err
		}
		return final, nil
	}

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return timeoutSnapshot()
		}
		d := interval
		if remaining < d {
			d = remaining
		}
		timer := time.NewTimer(d)
		var changed <-chan struct{}
		changed = waitCh
		select {
		case <-ctx.Done():
			timer.Stop()
			return snap, nil
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
		next, nextCh, err := s.openCodeTurnSnapshot(ctx, sess, sessionID)
		if err != nil {
			return openCodeTurnState{}, err
		}
		waitCh = nextCh
		snap = next
		if snap.State == openCodeTurnStateWaitingInput {
			return snap, nil
		}
		if snap.Busy {
			seenBusy = true
			continue
		}
		if seenBusy {
			return snap, nil
		}
	}
}

// openCodeSessionEventsAPIPath は
// /api/sessions/<id>/opencode/<ses>/events (と /api/session/ の別名) を解く。
func openCodeSessionEventsAPIPath(path string) (id, sessionID string, ok bool) {
	for _, prefix := range []string{"/api/sessions/", "/api/session/"} {
		rest, found := strings.CutPrefix(path, prefix)
		if !found || rest == "" {
			continue
		}
		rawID, tail, has := strings.Cut(rest, "/")
		if !has || rawID == "" {
			return "", "", false
		}
		after, found := strings.CutPrefix(tail, "opencode/")
		if !found || after == "" {
			return "", "", false
		}
		rawSes, suffix, has := strings.Cut(after, "/")
		if !has || rawSes == "" {
			return "", "", false
		}
		if suffix != "events" && suffix != "stream" {
			return "", "", false
		}
		id, err := url.PathUnescape(rawID)
		if err != nil || id == "" || strings.ContainsRune(id, '/') {
			return "", "", false
		}
		sessionID, err = url.PathUnescape(rawSes)
		if err != nil || strings.TrimSpace(sessionID) == "" || strings.ContainsRune(sessionID, '/') {
			return "", "", false
		}
		return id, sessionID, true
	}
	return "", "", false
}

// handleOpenCodeSessionEvents は opencode セッションの状態を SSE で流す。
// 起動ログの handleStartupEvents と同じく、初回に現在の状態を送り、変化のたびに
// 最新のスナップショットを送る。終端状態 (idle) を送ったら閉じる。
func (s *Server) handleOpenCodeSessionEvents(w http.ResponseWriter, r *http.Request, sess *Session, sessionID string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "ストリーミングできない", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	interval := openCodeTurnPollInterval
	if interval <= 0 {
		interval = time.Second
	}

	last := ""
	send := func() (terminal bool, wait <-chan struct{}, ok bool) {
		snap, waitCh, err := s.openCodeTurnSnapshot(r.Context(), sess, sessionID)
		if err != nil {
			return true, nil, false
		}
		b, err := json.Marshal(snap)
		if err != nil {
			return true, nil, false
		}
		text := string(b)
		if text != last {
			if _, err := fmt.Fprintf(w, "data: %s\n\n", text); err != nil {
				return true, nil, false
			}
			flusher.Flush()
			last = text
		}
		return snap.State == openCodeTurnStateIdle, waitCh, true
	}

	terminal, waitCh, ok := send()
	if terminal || !ok {
		return
	}
	poll := time.NewTicker(interval)
	defer poll.Stop()
	keep := time.NewTicker(15 * time.Second)
	defer keep.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-waitCh:
			terminal, next, ok := send()
			if terminal || !ok {
				return
			}
			waitCh = next
		case <-poll.C:
			terminal, next, ok := send()
			if terminal || !ok {
				return
			}
			waitCh = next
		case <-keep.C:
			if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
