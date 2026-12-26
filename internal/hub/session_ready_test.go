package hub

import (
	"bufio"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nananek/quagent/internal/vmfiles"
)

func shortenMCPSessionReadyWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := mcpSessionReadyWait
	mcpSessionReadyWait = d
	t.Cleanup(func() { mcpSessionReadyWait = old })
}

func shortenSessionReadyPoll(t *testing.T, d time.Duration) {
	t.Helper()
	old := sessionReadyPollInterval
	sessionReadyPollInterval = d
	t.Cleanup(func() { sessionReadyPollInterval = old })
}

type fakeReadyOpenCode struct {
	mu     sync.Mutex
	status int
	calls  int
}

func (f *fakeReadyOpenCode) setStatus(status int) {
	f.mu.Lock()
	f.status = status
	f.mu.Unlock()
}

func (f *fakeReadyOpenCode) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func startFakeReadyOpenCode(t *testing.T, sock string) *fakeReadyOpenCode {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeReadyOpenCode{status: http.StatusServiceUnavailable}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/session" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		f.mu.Lock()
		f.calls++
		status := f.status
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = w.Write([]byte(`{"data":[]}`))
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return f
}

type fakeAgentFiles struct {
	mu      sync.Mutex
	running bool
	respErr string
	reqs    []vmfiles.Request
}

func (f *fakeAgentFiles) set(running bool) {
	f.mu.Lock()
	f.running = running
	f.mu.Unlock()
}

func (f *fakeAgentFiles) setError(msg string) {
	f.mu.Lock()
	f.respErr = msg
	f.mu.Unlock()
}

func (f *fakeAgentFiles) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func (f *fakeAgentFiles) last() vmfiles.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reqs) == 0 {
		return vmfiles.Request{}
	}
	return f.reqs[len(f.reqs)-1]
}

func startFakeAgentFiles(t *testing.T, sock string) *fakeAgentFiles {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeAgentFiles{}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(3 * time.Second))
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil {
					return
				}
				var req vmfiles.Request
				if err := json.Unmarshal(line, &req); err != nil {
					_ = json.NewEncoder(c).Encode(vmfiles.Response{Error: err.Error()})
					return
				}
				f.mu.Lock()
				f.reqs = append(f.reqs, req)
				running, respErr := f.running, f.respErr
				f.mu.Unlock()
				switch {
				case respErr != "":
					_ = json.NewEncoder(c).Encode(vmfiles.Response{Error: respErr})
				case req.Op == vmfiles.OpAgentStatus:
					_ = json.NewEncoder(c).Encode(vmfiles.Response{Running: running})
				default:
					_ = json.NewEncoder(c).Encode(vmfiles.Response{Error: "unexpected request: " + req.Op})
				}
			}(c)
		}
	}()
	return f
}

func TestMCPWaitSessionReadyNoneAndValidation(t *testing.T) {
	shortenMCPSessionReadyWait(t, 5*time.Second)
	shortenSessionReadyPoll(t, 10*time.Millisecond)
	s, token := mcpTestServer(t)
	none := mustTestSession(t, "r-none", "none-sess", "/repo/n", "none")
	if err := s.reg.add(none); err != nil {
		t.Fatal(err)
	}
	bogus := mustTestSession(t, "r-bogus", "bogus", "/repo/b", "bogus")
	if err := s.reg.add(bogus); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	out := mcpStructured(t, callMCPTool(t, session, "wait_session_ready", map[string]any{"session_id": "r-none"}))
	if out["state"] != sessionReadyStateReady {
		t.Fatalf("none の state = %v, want ready", out["state"])
	}
	if detail, _ := out["detail"].(string); detail == "" {
		t.Error("none の detail が空")
	}

	failed := mcpStructured(t, callMCPTool(t, session, "wait_session_ready", map[string]any{"session_id": "r-bogus"}))
	if failed["state"] != sessionReadyStateFailed || failed["reason"] == "" {
		t.Fatalf("未知エージェント = %v, want failed + reason", failed)
	}

	if res := callMCPTool(t, session, "wait_session_ready", map[string]any{"session_id": "nope"}); !res.IsError {
		t.Errorf("未知セッションがエラーにならない: %#v", res.StructuredContent)
	}
	if res := callMCPTool(t, session, "wait_session_ready", map[string]any{"session_id": "r-none", "timeout_s": -1}); !res.IsError {
		t.Errorf("負の timeout_s がエラーにならない: %#v", res.StructuredContent)
	}
}

func TestMCPWaitSessionReadyOpenCode(t *testing.T) {
	shortenMCPSessionReadyWait(t, 5*time.Second)
	shortenSessionReadyPoll(t, 10*time.Millisecond)
	s, token := mcpTestServer(t)
	sock := filepath.Join(t.TempDir(), "opencode.sock")
	fake := startFakeReadyOpenCode(t, sock)
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.OpenCode = sock
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}

	failedSess := mustTestSession(t, "r-failed", "failed", "/repo/f", "opencode")
	if err := s.reg.add(failedSess); err != nil {
		t.Fatal(err)
	}
	s.BeginStartupLog("r-failed", "failed")
	s.FailStartupLog("r-failed", "docker が失敗した")

	goneSess := mustTestSession(t, "r-gone", "gone", "/repo/g", "opencode")
	goneSock := filepath.Join(t.TempDir(), "gone.sock")
	goneFake := startFakeReadyOpenCode(t, goneSock)
	goneSess.OpenCode = goneSock
	if err := s.reg.add(goneSess); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	// API が 200 を返すまでは待ち、timeout で返ったら再呼び出しできる。
	shortenMCPSessionReadyWait(t, 80*time.Millisecond)
	out := mcpStructured(t, callMCPTool(t, session, "wait_session_ready", map[string]any{
		"session_id": "r1",
	}))
	if out["state"] != sessionReadyStateTimeout {
		t.Fatalf("起動前の state = %v, want timeout", out["state"])
	}
	if fake.callCount() == 0 {
		t.Error("OpenCode の API を確認していない")
	}
	shortenMCPSessionReadyWait(t, 5*time.Second)
	fake.setStatus(http.StatusOK)
	out = mcpStructured(t, callMCPTool(t, session, "wait_session_ready", map[string]any{
		"session_id": "r1",
	}))
	if out["state"] != sessionReadyStateReady {
		t.Fatalf("応答後の state = %v, want ready", out["state"])
	}

	// 起動ログが failed なら失敗として理由を返す。
	out = mcpStructured(t, callMCPTool(t, session, "wait_session_ready", map[string]any{
		"session_id": "r-failed",
	}))
	if out["state"] != sessionReadyStateFailed || out["reason"] != "docker が失敗した" {
		t.Fatalf("起動失敗の結果 = %v", out)
	}

	// 待機中にセッションが消えたら failed。
	goneFake.setStatus(http.StatusServiceUnavailable)
	result := make(chan *mcp.CallToolResult, 1)
	go func() {
		result <- callMCPTool(t, session, "wait_session_ready", map[string]any{
			"session_id": "r-gone",
		})
	}()
	waitRegistered(t, "wait_session_ready の OpenCode 確認", func() bool {
		return goneFake.callCount() >= 1
	})
	s.reg.remove("r-gone")
	select {
	case res := <-result:
		out = mcpStructured(t, res)
	case <-time.After(5 * time.Second):
		t.Fatal("セッション消滅後に wait_session_ready が返らない")
	}
	if out["state"] != sessionReadyStateFailed {
		t.Fatalf("セッション消滅の state = %v, want failed", out["state"])
	}
	if reason, _ := out["reason"].(string); !strings.Contains(reason, "セッションが終了") {
		t.Errorf("セッション消滅の reason = %q", reason)
	}

	// OpenCode の socket が無いセッションは failed。
	noSock := mustTestSession(t, "r-nosock", "nosock", "/repo/n", "opencode")
	if err := s.reg.add(noSock); err != nil {
		t.Fatal(err)
	}
	out = mcpStructured(t, callMCPTool(t, session, "wait_session_ready", map[string]any{
		"session_id": "r-nosock",
	}))
	if out["state"] != sessionReadyStateFailed || out["reason"] == "" {
		t.Fatalf("opencode socket 無しの結果 = %v", out)
	}
}

func TestMCPWaitSessionReadyAgentProcess(t *testing.T) {
	shortenMCPSessionReadyWait(t, 5*time.Second)
	shortenSessionReadyPoll(t, 10*time.Millisecond)
	s, token := mcpTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	for _, agent := range []string{"claude", "codex", "agy"} {
		t.Run(agent, func(t *testing.T) {
			sock := filepath.Join(t.TempDir(), "files.sock")
			fake := startFakeAgentFiles(t, sock)
			sess := mustTestSession(t, "r-"+agent, agent, "/repo/"+agent, agent)
			sess.Files = sock
			if err := s.reg.add(sess); err != nil {
				t.Fatal(err)
			}
			result := make(chan *mcp.CallToolResult, 1)
			go func() {
				result <- callMCPTool(t, session, "wait_session_ready", map[string]any{
					"session_id": "r-" + agent,
				})
			}()
			waitRegistered(t, agent+" のプロセス確認", func() bool {
				return fake.count() >= 1
			})
			select {
			case res := <-result:
				t.Fatalf("プロセス起動前に返った: %#v", res.StructuredContent)
			case <-time.After(30 * time.Millisecond):
			}
			fake.set(true)
			select {
			case res := <-result:
				out := mcpStructured(t, res)
				if out["state"] != sessionReadyStateReady {
					t.Fatalf("プロセス起動後の state = %v, want ready", out["state"])
				}
				if detail, _ := out["detail"].(string); !strings.Contains(detail, agent) {
					t.Errorf("detail = %q, want agent 名を含む", detail)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("プロセス起動後に wait_session_ready が返らない")
			}
			last := fake.last()
			if last.Op != vmfiles.OpAgentStatus || last.Agent != agent {
				t.Errorf("送信した要求 = %+v", last)
			}
		})
	}

	// プロセスが起きなければ timeout。
	timeoutSock := filepath.Join(t.TempDir(), "files.sock")
	timeoutFake := startFakeAgentFiles(t, timeoutSock)
	timeoutSess := mustTestSession(t, "r-timeout", "timeout", "/repo/t", "claude")
	timeoutSess.Files = timeoutSock
	if err := s.reg.add(timeoutSess); err != nil {
		t.Fatal(err)
	}
	shortenMCPSessionReadyWait(t, 80*time.Millisecond)
	out := mcpStructured(t, callMCPTool(t, session, "wait_session_ready", map[string]any{
		"session_id": "r-timeout",
	}))
	if out["state"] != sessionReadyStateTimeout || timeoutFake.count() == 0 {
		t.Fatalf("プロセス未起動の結果 = %v (calls=%d)", out, timeoutFake.count())
	}
	shortenMCPSessionReadyWait(t, 5*time.Second)

	// ゲストがエラーを返したら failed。
	fakeErrSock := filepath.Join(t.TempDir(), "files.sock")
	errFake := startFakeAgentFiles(t, fakeErrSock)
	errFake.setError(`不明な操作: "agent_status"`)
	errSess := mustTestSession(t, "r-err", "err", "/repo/e", "codex")
	errSess.Files = fakeErrSock
	if err := s.reg.add(errSess); err != nil {
		t.Fatal(err)
	}
	out = mcpStructured(t, callMCPTool(t, session, "wait_session_ready", map[string]any{
		"session_id": "r-err",
	}))
	if out["state"] != sessionReadyStateFailed {
		t.Fatalf("ゲストエラーの state = %v, want failed", out["state"])
	}
	if reason, _ := out["reason"].(string); !strings.Contains(reason, "不明な操作") {
		t.Errorf("ゲストエラーの reason = %q", reason)
	}

	// files.sock が無いセッションは failed。
	noFiles := mustTestSession(t, "r-nofiles", "nofiles", "/repo/n", "agy")
	if err := s.reg.add(noFiles); err != nil {
		t.Fatal(err)
	}
	out = mcpStructured(t, callMCPTool(t, session, "wait_session_ready", map[string]any{
		"session_id": "r-nofiles",
	}))
	if out["state"] != sessionReadyStateFailed || out["reason"] == "" {
		t.Fatalf("files.sock 無しの結果 = %v", out)
	}
}
