package hub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/vmfiles"
)

// wait_session_ready が返す状態。
const (
	sessionReadyStateReady    = "ready"
	sessionReadyStateStarting = "starting"
	sessionReadyStateFailed   = "failed"
	sessionReadyStateTimeout  = "timeout"
)

// mcpSessionReadyWait は wait_session_ready の 1 回の呼び出しで待つ上限。
// テストで短くできるよう変数にする。
var mcpSessionReadyWait = 50 * time.Second

// sessionReadyPollInterval はエージェントの準備完了を観察する間隔。
// テストで短くできるよう変数にする。
var sessionReadyPollInterval = time.Second

// mcpWaitSessionReadyIn は wait_session_ready の入力。
type mcpWaitSessionReadyIn struct {
	SessionID string `json:"session_id" jsonschema:"Hub session ID (from list_sessions)"`
	TimeoutS  int    `json:"timeout_s,omitempty" jsonschema:"Maximum seconds to wait (optional, capped at ~50s)."`
}

// mcpWaitSessionReadyOut は wait_session_ready の出力。
type mcpWaitSessionReadyOut struct {
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	Reason string `json:"reason,omitempty"`
}

func sessionReadyOut(state, detail string) mcpWaitSessionReadyOut {
	return mcpWaitSessionReadyOut{State: state, Detail: console.Sanitize(detail)}
}

func sessionReadyFailed(reason string) mcpWaitSessionReadyOut {
	return mcpWaitSessionReadyOut{State: sessionReadyStateFailed, Reason: console.Sanitize(reason)}
}

// waitSessionReadyOut はセッションのエージェントが仕事を受けられる状態に
// なるまで待つ。timeout_s を省略した場合や上限を超える場合は
// mcpSessionReadyWait で区切る。timeout で返ったら呼び出し側が再呼び出しする。
func (s *Server) waitSessionReadyOut(ctx context.Context, sessionID string, timeoutS int) (mcpWaitSessionReadyOut, error) {
	if timeoutS < 0 {
		return mcpWaitSessionReadyOut{}, errors.New("timeout_s の値が不正")
	}
	sess, ok := s.reg.get(sessionID)
	if !ok {
		return mcpWaitSessionReadyOut{}, fmt.Errorf("セッションが見つからない: %s", sessionID)
	}
	wait := mcpSessionReadyWait
	if timeoutS > 0 {
		if req := time.Duration(timeoutS) * time.Second; req < wait {
			wait = req
		}
	}
	deadline := time.Now().Add(wait)
	loopCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	interval := sessionReadyPollInterval
	if interval <= 0 {
		interval = time.Second
	}
	for {
		out, done := s.sessionReadySnapshot(loopCtx, sess)
		if done {
			return out, nil
		}
		if ctx.Err() != nil {
			return out, nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			out.State = sessionReadyStateTimeout
			return out, nil
		}
		d := interval
		if remaining < d {
			d = remaining
		}
		timer := time.NewTimer(d)
		select {
		case <-ctx.Done():
			timer.Stop()
			return out, nil
		case <-timer.C:
		}
	}
}

// sessionReadySnapshot は現在の準備状態を判定する。第 2 戻り値が true なら
// ready か failed で確定している。false のとき State は starting。
func (s *Server) sessionReadySnapshot(ctx context.Context, sess *Session) (mcpWaitSessionReadyOut, bool) {
	cur, ok := s.reg.get(sess.ID)
	if !ok || cur != sess {
		return sessionReadyFailed("セッションが終了した"), true
	}
	if info, _ := s.startupSnapshot(sess.ID); info.State == StartupStateFailed {
		reason := info.Error
		if reason == "" {
			reason = "起動に失敗した"
		}
		return sessionReadyFailed(reason), true
	}
	switch sess.Agent {
	case "none":
		return sessionReadyOut(sessionReadyStateReady, "エージェントは自動起動しない (agent=none)"), true
	case "opencode":
		if sess.OpenCode == "" {
			return sessionReadyFailed("このセッションは OpenCode を使えない (opencode socket が無い)"), true
		}
		if _, err := s.openCodeRequest(ctx, sess, openCodeAPIRequest{
			method: http.MethodGet, path: "/api/session",
		}); err != nil {
			return sessionReadyOut(sessionReadyStateStarting, "OpenCode の HTTP API の応答待ち"), false
		}
		return sessionReadyOut(sessionReadyStateReady, "OpenCode の HTTP API が応答した"), true
	case "claude", "codex", "agy":
		if sess.Files == "" {
			return sessionReadyFailed(fmt.Sprintf("%s のエージェント状態を確認できない (files.sock が無い)", sess.Agent)), true
		}
		resp, err := s.callSessionFilesRaw(ctx, sess, vmfiles.Request{
			Op: vmfiles.OpAgentStatus, Agent: sess.Agent,
		})
		if err != nil {
			return sessionReadyOut(sessionReadyStateStarting,
				fmt.Sprintf("%s のエージェント状態を確認できない", sess.Agent)), false
		}
		if resp.Error != "" {
			return sessionReadyFailed(fmt.Sprintf("%s のエージェント状態を確認できない: %s",
				sess.Agent, strings.TrimSpace(resp.Error))), true
		}
		if resp.Running {
			return sessionReadyOut(sessionReadyStateReady,
				fmt.Sprintf("%s のエージェントプロセスが動作中", sess.Agent)), true
		}
		return sessionReadyOut(sessionReadyStateStarting,
			fmt.Sprintf("%s のエージェントプロセスの起動待ち", sess.Agent)), false
	default:
		return sessionReadyFailed(fmt.Sprintf("不明なエージェント: %q", sess.Agent)), true
	}
}
