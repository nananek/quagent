package hub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/nananek/quagent/internal/remoterepo"
)

// hub の MCP エンドポイント (/mcp)。
//
// 認証は運用者が発行した MCP トークン (Authorization: Bearer) だけで、Web の
// ログイン Cookie は受け付けない。ツールは 6 つだけで、端末やコンソールは
// 公開しない。起動と終了は必ず人間の承認を挟み、承認は Web の承認画面
// (承認待ちの一覧) に載る。

// MCP サーバーが名乗る版と、1 リクエストで受ける本体の上限。
const (
	mcpServerVersion = "1.0.0"
	maxMCPBodyBytes  = 1 << 20
	// mcpOutcomeTTL は決着した承認の結果を覚えておく時間。過ぎたものは
	// 次のアクセスで忘れ、wait_approval は unknown を返すようになる。
	mcpOutcomeTTL = 30 * time.Minute
)

// mcpApprovalWait はツール呼び出しが承認の決着 (と実行結果) を待つ上限。
// 決まらなければ pending を返し、待ち手は wait_approval で続きを待つ。
// テストで短くできるよう変数にする。
var mcpApprovalWait = 50 * time.Second

// mcpStartupWait は wait_startup の 1 回の呼び出しで待つ上限。timeout_s は
// この値を超えない。テストで短くできるよう変数にする。
var mcpStartupWait = 50 * time.Second

// 結果の status の値。
const (
	mcpStatusPending    = "pending"
	mcpStatusDenied     = "denied"
	mcpStatusQuestion   = "question"
	mcpStatusExpired    = "expired"
	mcpStatusUnknown    = "unknown"
	mcpStatusStarted    = "started"
	mcpStatusTerminated = "terminated"
	mcpStatusFinished   = "already_finished"
	mcpStatusError      = "error"
)

// 承認依頼の action (承認一覧の kind は "mcp_" + action になる)。
const (
	mcpActionLaunch    = "launch"
	mcpActionTerminate = "terminate"
)

// mcpTokenCtxKey は認証済みトークンの情報をリクエストの context に載せる鍵。
type mcpTokenCtxKey struct{}

// mcpOutcome は MCP の承認 1 件の実行結果。Done は決着 (承認後の実行完了を
// 含む) で閉じる。Result は Done が閉じたあとにだけ読む。
type mcpOutcome struct {
	Done   chan struct{}
	Result map[string]any
	// resolvedAt は決着した時刻。ゼロなら未決着。
	resolvedAt time.Time
}

// mcpOutcomeOut は起動・終了・承認待ちのツールが返す結果。
type mcpOutcomeOut struct {
	Status     string `json:"status"`
	ApprovalID string `json:"approval_id,omitempty"`
	LaunchID   string `json:"launch_id,omitempty"`
	StartupURL string `json:"startup_url,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	Question   string `json:"question,omitempty"`
	Error      string `json:"error,omitempty"`
}

// mcpSessionsOut は list_sessions の出力。
type mcpSessionsOut struct {
	Sessions []map[string]string `json:"sessions"`
}

// mcpStartupOut は get_startup_log の出力。ログが無い ID では status だけを返す。
type mcpStartupOut struct {
	Status     string `json:"status"`
	Log        string `json:"log,omitempty"`
	LaunchID   string `json:"launch_id,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	Name       string `json:"name,omitempty"`
	Error      string `json:"error,omitempty"`
	UpdatedAt  string `json:"updated_at,omitempty"`
	SessionURL string `json:"session_url,omitempty"`
}

// mcpLaunchIn は launch_run の入力。launchRequest と同じ JSON 項目名を持ち、
// remote login だけはクライアントから受け取らず hub が設定から自動で決める。
// 省略した項目は CLI の既定に任せる (そのため全項目を省略可能にしてある)。
// mcpAgentsOut は list_agents の出力。
type mcpAgentsOut struct {
	Agents []mcpAgentOut `json:"agents"`
}

type mcpAgentOut struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Default     bool   `json:"default"`
}

func (s *Server) listAgentsOut() mcpAgentsOut {
	out := mcpAgentsOut{Agents: []mcpAgentOut{}}
	for _, a := range s.cfg.Agents {
		out.Agents = append(out.Agents, mcpAgentOut{Name: a.Name, Description: a.Description, Default: a.Default})
	}
	return out
}

// mcpExternalToolsOut は list_external_tools の出力。
type mcpExternalToolsOut struct {
	Tools []mcpExternalToolOut `json:"tools"`
}

type mcpExternalToolOut struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Enabled bool   `json:"enabled"`
}

func (s *Server) listExternalToolsOut() mcpExternalToolsOut {
	out := mcpExternalToolsOut{Tools: []mcpExternalToolOut{}}
	for _, t := range s.cfg.ExternalTools {
		out.Tools = append(out.Tools, mcpExternalToolOut{Name: t.Name, Kind: t.Kind, Enabled: t.Enabled})
	}
	return out
}

// mcpOpenCodeSessionIn は hub のセッション ID だけを取る opencode ツールの入力。
type mcpOpenCodeSessionIn struct {
	SessionID string `json:"session_id" jsonschema:"Hub session ID (from list_sessions)"`
}

// mcpOpenCodeSessionRefIn は hub のセッション ID と opencode のセッション ID を取る入力。
type mcpOpenCodeSessionRefIn struct {
	SessionID string `json:"session_id" jsonschema:"Hub session ID (from list_sessions)"`
	Session   string `json:"session" jsonschema:"OpenCode session ID (from list_opencode_sessions)"`
}

// mcpOpenCodeTurnIn は wait_opencode_turn の入力。
type mcpWaitOpenCodeTurnIn struct {
	SessionID string `json:"session_id" jsonschema:"Hub session ID (from list_sessions)"`
	Session   string `json:"session" jsonschema:"OpenCode session ID (from list_opencode_sessions)"`
	TimeoutS  int    `json:"timeout_s,omitempty" jsonschema:"Maximum seconds to wait (optional, capped at ~50s)."`
}

// mcpOpenCodeMessagesIn は get_opencode_messages の入力。
type mcpOpenCodeMessagesIn struct {
	SessionID string `json:"session_id" jsonschema:"Hub session ID (from list_sessions)"`
	Session   string `json:"session" jsonschema:"OpenCode session ID (from list_opencode_sessions)"`
	Limit     int    `json:"limit,omitempty" jsonschema:"Maximum number of messages to return (optional, default 20, max 50)."`
	MaxText   int    `json:"max_text,omitempty" jsonschema:"Maximum characters of each message text (optional, default and max 1000)."`
	Before    string `json:"before,omitempty" jsonschema:"Message ID to page older than (optional, from a previous get_opencode_messages result)."`
}

// mcpOpenCodeSkillsIn は list_opencode_skills の入力。
type mcpOpenCodeSkillsIn struct {
	SessionID string `json:"session_id" jsonschema:"Hub session ID (from list_sessions)"`
	Full      bool   `json:"full,omitempty" jsonschema:"Return full skill descriptions instead of truncating them (optional, default false)."`
}

// mcpOpenCodeCreateIn は create_opencode_session の入力。
type mcpOpenCodeCreateIn struct {
	SessionID string `json:"session_id" jsonschema:"Hub session ID (from list_sessions)"`
	Title     string `json:"title,omitempty" jsonschema:"Title for the new OpenCode session."`
	Directory string `json:"directory,omitempty" jsonschema:"Working directory in the VM (optional, default /work)."`
}

// mcpOpenCodePromptIn は prompt_opencode_session の入力。
type mcpOpenCodePromptIn struct {
	SessionID string                `json:"session_id" jsonschema:"Hub session ID (from list_sessions)"`
	Session   string                `json:"session" jsonschema:"OpenCode session ID (from list_opencode_sessions)"`
	Text      string                `json:"text" jsonschema:"Prompt text to send to the OpenCode session."`
	Skills    []openCodePromptSkill `json:"skills,omitempty" jsonschema:"Skills to attach by id (optional, from list_opencode_skills)."`
}

// mcpOpenCodeCreateOut は create_opencode_session の出力。
type mcpOpenCodeCreateOut struct {
	ID string `json:"id"`
}

// mcpOpenCodePromptOut は prompt_opencode_session の出力。
type mcpOpenCodePromptOut struct {
	MessageID string `json:"message_id"`
}

// mcpOpenCodeInterruptOut は interrupt_opencode_session の出力。
type mcpOpenCodeInterruptOut struct {
	Interrupted bool `json:"interrupted"`
}

// mcpOpenCodeDeleteOut は delete_opencode_session の出力。
type mcpOpenCodeDeleteOut struct {
	Deleted bool `json:"deleted"`
}

// mcpOpenCodeSessionsOut は list_opencode_sessions の出力。
type mcpOpenCodeSessionsOut struct {
	Sessions []openCodeSessionSummary `json:"sessions"`
}

// mcpOpenCodeMessagesOut は get_opencode_messages の出力。
type mcpOpenCodeMessagesOut struct {
	Messages []openCodeMessageSummary `json:"messages"`
}

// mcpOpenCodeSkillsOut は list_opencode_skills の出力。
type mcpOpenCodeSkillsOut struct {
	Skills []openCodeSkillSummary `json:"skills"`
}

type mcpLaunchIn struct {
	URLs          []string `json:"urls" jsonschema:"Remote repository URLs to run (https / ssh / file or scp form). Every URL must match the hub's allowed hosts."`
	Agent         string   `json:"agent,omitempty" jsonschema:"Agent relay to run in the VM (agy / claude / codex / opencode / none). none starts no agent and provides no API relay, so it requires remote login (enabled automatically when the hub has a Tailscale auth key). Omit for the CLI default."`
	Branch        string   `json:"branch,omitempty" jsonschema:"Branch to check out in every repository (must exist in each). Omit for each repository default branch."`
	Image         string   `json:"image,omitempty" jsonschema:"VM image recipe name. Omit for the CLI default."`
	Theme         string   `json:"theme,omitempty" jsonschema:"Terminal color scheme for the agent TUI (light or dark). Omit to detect from the terminal or hub browser."`
	CPUs          int      `json:"cpus,omitempty" jsonschema:"Number of CPUs (0 = CLI default)."`
	MemMiB        int      `json:"mem_mib,omitempty" jsonschema:"Memory in MiB (0 = CLI default)."`
	Tools         string   `json:"tools,omitempty" jsonschema:"External tools to enable: empty / all / none / comma separated names. Cannot be combined with with_tools / without_tools."`
	WithTools     []string `json:"with_tools,omitempty" jsonschema:"Additional external tools to enable on top of the defaults (names from list_external_tools). Cannot be combined with tools."`
	WithoutTools  []string `json:"without_tools,omitempty" jsonschema:"External tools to drop from the defaults (names from list_external_tools). Cannot be combined with tools."`
	Allow         []string `json:"allow,omitempty" jsonschema:"Extra domains the VM may reach (allowed_hosts style names)."`
	LocalHead     bool     `json:"local_head,omitempty" jsonschema:"Use the local working tree as HEAD instead of a fresh clone."`
	NestedVirt    bool     `json:"nested_virt,omitempty" jsonschema:"Enable nested virtualization in the VM."`
	PRApprovalOff bool     `json:"pr_approval_off,omitempty" jsonschema:"Skip human approval for pull requests created from this run."`
	Note          string   `json:"note,omitempty" jsonschema:"Optional note shown to the reviewer in the approval request, e.g. the answer to a question returned by a previous request."`
}

// request は入力を launchRequest に写す。
func (in mcpLaunchIn) request() launchRequest {
	return launchRequest{
		URLs: in.URLs, Agent: in.Agent, Branch: in.Branch, Image: in.Image, Theme: in.Theme, CPUs: in.CPUs, MemMiB: in.MemMiB,
		Tools: in.Tools, WithTools: in.WithTools, WithoutTools: in.WithoutTools,
		Allow: in.Allow, LocalHead: in.LocalHead,
		NestedVirt: in.NestedVirt, PRApprovalOff: in.PRApprovalOff,
	}
}

// mcpTerminateIn は terminate_session の入力。備考 (note) を付けられる。
type mcpTerminateIn struct {
	ID   string `json:"id" jsonschema:"Session ID (sessions[].id returned by list_sessions)"`
	Note string `json:"note,omitempty" jsonschema:"Optional note shown to the reviewer in the approval request, e.g. the answer to a question returned by a previous request."`
}

// mcpSessionIDIn はセッション ID を取るツールの入力。
type mcpSessionIDIn struct {
	ID string `json:"id" jsonschema:"Session ID (sessions[].id returned by list_sessions)"`
}

// mcpApprovalIDIn は wait_approval の入力。
type mcpApprovalIDIn struct {
	ApprovalID string `json:"approval_id" jsonschema:"approval_id returned by launch_run or terminate_session with status pending"`
}

// mcpWaitStartupIn は wait_startup の入力。
type mcpWaitStartupIn struct {
	ID       string `json:"id" jsonschema:"launch_id or session id (from launch_run / wait_approval or list_sessions)"`
	TimeoutS int    `json:"timeout_s,omitempty" jsonschema:"Maximum seconds to wait (optional, capped at ~50s)."`
}

// handleMCP は MCP のエンドポイント (/mcp) を返す。認証は Bearer トークンだけを
// 受け付け、通ったら MCP のハンドラへ渡す。トークンの情報は context に載せ、
// リクエストごとに作る MCP サーバーのツールが読む。
func (s *Server) handleMCP() http.Handler {
	inner := mcp.NewStreamableHTTPHandler(s.mcpServerForRequest, &mcp.StreamableHTTPOptions{Stateless: true})
	h := http.MaxBytesHandler(inner, maxMCPBodyBytes)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info, ok := s.authMCPToken(w, r)
		if !ok {
			return
		}
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), mcpTokenCtxKey{}, info)))
	})
}

// authMCPToken は Authorization: Bearer <token> を照合する。トークンが無い・
// 形式が不正・一致しない場合は 401 を返す。ストアを開けないときは 500。
func (s *Server) authMCPToken(w http.ResponseWriter, r *http.Request) (mcpTokenInfo, bool) {
	token, ok := bearerToken(r.Header.Get("Authorization"))
	if !ok {
		s.mcpUnauthorized(w)
		return mcpTokenInfo{}, false
	}
	store, err := s.loadMCPTokenStore()
	if err != nil {
		s.logf("MCP トークンストアを開けない: %v", err)
		http.Error(w, "MCP トークンストアを開けない", http.StatusInternalServerError)
		return mcpTokenInfo{}, false
	}
	info, ok := store.authenticate(token)
	if !ok {
		s.mcpUnauthorized(w)
		return mcpTokenInfo{}, false
	}
	return info, true
}

// mcpUnauthorized は Bearer を求める 401 を返す。
func (s *Server) mcpUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	http.Error(w, "MCP のトークンが必要です", http.StatusUnauthorized)
}

// bearerToken は Authorization ヘッダーから Bearer トークンを取り出す。
func bearerToken(header string) (string, bool) {
	scheme, rest, found := strings.Cut(strings.TrimSpace(header), " ")
	if !found || !strings.EqualFold(scheme, "bearer") {
		return "", false
	}
	token := strings.TrimSpace(rest)
	if token == "" || strings.ContainsAny(token, " \t") {
		return "", false
	}
	return token, true
}

// mcpServerForRequest はリクエストごとに MCP サーバーを作る。ツールは認証済み
// トークンの名前を closure に持つ。
func (s *Server) mcpServerForRequest(r *http.Request) *mcp.Server {
	info, _ := r.Context().Value(mcpTokenCtxKey{}).(mcpTokenInfo)
	return s.newMCPServer(info.Name)
}

// newMCPServer は 1 リクエストぶんの MCP サーバーを作ってツールを並べる。
func (s *Server) newMCPServer(tokenName string) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "quagent-hub", Version: mcpServerVersion}, nil)
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}
	destructive := &mcp.ToolAnnotations{DestructiveHint: boolPtr(true)}

	mcp.AddTool(srv, &mcp.Tool{
		Name: "launch_run",
		Description: "Ask the human reviewer to start a run from remote repositories in a new VM. " +
			"Remote login (Tailscale SSH) is enabled automatically by the hub when it can obtain a Tailscale auth key, and is not an input. " +
			"Blocks for up to ~50s; if the reviewer has not decided yet it returns status=pending with an approval_id, " +
			"then call wait_approval with that id. The approval stays valid for 10 minutes; " +
			"a late approval still starts the run and wait_approval returns status=started. " +
			"Statuses: started (with launch_id and startup_url), pending, denied, expired, error, " +
			"question (the reviewer sent a question instead of deciding and the run was not started; " +
			"read the question text, then call launch_run again with the answer in note). " +
			"Invalid input is rejected before any approval is created.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpLaunchIn) (*mcp.CallToolResult, mcpOutcomeOut, error) {
		req := in.request()
		remote, err := s.autoMCPLaunchRemote(req.Agent)
		if err != nil {
			return nil, mcpOutcomeOut{}, err
		}
		req.Remote = remote
		_, refs, err := s.checkLaunchRequest(req)
		if err != nil {
			return nil, mcpOutcomeOut{}, err
		}
		note, err := cleanMCPNote(in.Note)
		if err != nil {
			return nil, mcpOutcomeOut{}, err
		}
		detail := launchApprovalDetail(req)
		if note != "" {
			detail["note"] = note
		}
		id, o := s.startMCPAction(mcpActionLaunch, tokenName,
			launchApprovalSummary(refs, req.Agent), detail,
			func() map[string]any { return s.executeLaunch(req) })
		return nil, s.awaitMCPOutcome(id, o), nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "terminate_session",
		Description: "Ask the human reviewer to terminate a session (the agent and its VM). " +
			"Blocks for up to ~50s; if the reviewer has not decided yet it returns status=pending with an approval_id, " +
			"then call wait_approval with that id. An unknown session id is rejected before any approval is created. " +
			"Statuses: terminated, pending, denied, expired, already_finished (the session was gone when the approval arrived), " +
			"question (the reviewer sent a question instead of deciding and nothing was terminated; " +
			"read the question text, then call terminate_session again with the answer in note).",
		Annotations: destructive,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpTerminateIn) (*mcp.CallToolResult, mcpOutcomeOut, error) {
		sess, ok := s.reg.get(in.ID)
		if !ok {
			return nil, mcpOutcomeOut{}, fmt.Errorf("セッションが見つからない: %s", in.ID)
		}
		note, err := cleanMCPNote(in.Note)
		if err != nil {
			return nil, mcpOutcomeOut{}, err
		}
		summary := fmt.Sprintf("セッションの終了: %s (%s)", sess.Name, sess.Repo)
		detail := map[string]any{
			"session_id": sess.ID, "session_name": sess.Name, "repo": sess.Repo,
		}
		if note != "" {
			detail["note"] = note
		}
		id, o := s.startMCPAction(mcpActionTerminate, tokenName, summary, detail,
			func() map[string]any { return s.executeTerminate(in.ID) })
		return nil, s.awaitMCPOutcome(id, o), nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "wait_approval",
		Description: "Keep waiting for a pending launch_run / terminate_session approval (blocks for up to ~50s per call). Returns the outcome once the reviewer decides and the action ran, status=pending while still undecided, or status=unknown when the approval is unknown or already forgotten.",
		Annotations: readOnly,
	}, func(_ context.Context, _ *mcp.CallToolRequest, in mcpApprovalIDIn) (*mcp.CallToolResult, mcpOutcomeOut, error) {
		return nil, s.waitApprovalOutcome(in.ApprovalID), nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_sessions",
		Description: "List the sessions currently registered with this hub, sorted by name. Same information as the hub's session pages.",
		Annotations: readOnly,
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, mcpSessionsOut, error) {
		return nil, s.listSessionsOut(), nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_session",
		Description: "Get the detail of one session (state, repo, agent, remote connection info ...). Unknown ids are an error.",
		Annotations: readOnly,
	}, func(_ context.Context, _ *mcp.CallToolRequest, in mcpSessionIDIn) (*mcp.CallToolResult, map[string]string, error) {
		sess, ok := s.reg.get(in.ID)
		if !ok {
			return nil, nil, fmt.Errorf("セッションが見つからない: %s", in.ID)
		}
		return nil, sessionDetailInfo(sess), nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "wait_startup",
		Description: "Wait for a launch or session startup log to reach a terminal state (running / failed / unavailable), blocking for up to timeout_s (default and maximum ~50s). Returns the same {status, log} as get_startup_log. If it is still starting at the timeout, returns the current snapshot with status=starting; call wait_startup again to keep waiting.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpWaitStartupIn) (*mcp.CallToolResult, mcpStartupOut, error) {
		out, err := s.waitStartupOut(ctx, in.ID, in.TimeoutS)
		if err != nil {
			return nil, mcpStartupOut{}, err
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "wait_session_ready",
		Description: "Wait until the agent in a session is ready to accept work, blocking for up to timeout_s (default and maximum ~50s). " +
			"Checks readiness per agent: opencode is ready once GET /api/session answers 200 (service.json is readable and the HTTP API responds); " +
			"claude / codex / agy are ready once the agent process is running in the VM; none is ready immediately. " +
			"Returns state=ready (with detail), state=failed (with reason when the startup log failed or the session/VM ended), " +
			"or state=timeout when it is still not ready at the timeout; call wait_session_ready again to keep waiting. " +
			"Unknown session ids and invalid timeout_s are errors.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpWaitSessionReadyIn) (*mcp.CallToolResult, mcpWaitSessionReadyOut, error) {
		out, err := s.waitSessionReadyOut(ctx, in.SessionID, in.TimeoutS)
		if err != nil {
			return nil, mcpWaitSessionReadyOut{}, err
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_startup_log",
		Description: "Get the startup log of a launch (launch_id) or a session (session id). status is starting / running / failed, or unavailable when the hub has no log for that id.",
		Annotations: readOnly,
	}, func(_ context.Context, _ *mcp.CallToolRequest, in mcpSessionIDIn) (*mcp.CallToolResult, mcpStartupOut, error) {
		return nil, s.startupLogOut(in.ID), nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_agents",
		Description: "List the agents that launch_run can start in the VM (name, description, and which one is used when agent is omitted).",
		Annotations: readOnly,
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, mcpAgentsOut, error) {
		return nil, s.listAgentsOut(), nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_external_tools",
		Description: "List the external tools that launch_run can attach to a session: the names usable in tools / with_tools / without_tools, each tool kind (mcp or openapi), and whether it is enabled by default.",
		Annotations: readOnly,
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, mcpExternalToolsOut, error) {
		return nil, s.listExternalToolsOut(), nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_resources",
		Description: "Get the hub host's resource usage: CPU percent and load average, memory totals and usage, and disk totals / free space for the filesystems holding the hub state directory and the operator's home. Same information as the hub's resources page. Values that cannot be measured are omitted.",
		Annotations: readOnly,
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, hostResources, error) {
		return nil, collectHostResources(), nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_opencode_sessions",
		Description: "List the OpenCode sessions in one session's VM, newest first, with id, title, directory, busy, waiting_input and updated_at. Unknown session ids and sessions without OpenCode are errors.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpOpenCodeSessionIn) (*mcp.CallToolResult, mcpOpenCodeSessionsOut, error) {
		sess, err := s.openCodeSessionForMCP(in.SessionID)
		if err != nil {
			return nil, mcpOpenCodeSessionsOut{}, err
		}
		sessions, err := s.fetchOpenCodeSessionsWithWaiting(ctx, sess)
		if err != nil {
			return nil, mcpOpenCodeSessionsOut{}, err
		}
		return nil, mcpOpenCodeSessionsOut{Sessions: sessions}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_opencode_state",
		Description: "Get the state of one OpenCode session in a session's VM: busy, idle, outcome, updated and token usage. Unknown session ids, unknown OpenCode session ids and sessions without OpenCode are errors.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpOpenCodeSessionRefIn) (*mcp.CallToolResult, openCodeState, error) {
		sess, err := s.openCodeSessionForMCP(in.SessionID)
		if err != nil {
			return nil, openCodeState{}, err
		}
		sessionID, err := cleanOpenCodeMCPID(in.Session)
		if err != nil {
			return nil, openCodeState{}, err
		}
		out, err := s.fetchOpenCodeState(ctx, sess, sessionID)
		if err != nil {
			return nil, openCodeState{}, err
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "wait_opencode_turn",
		Description: "Wait for one OpenCode session turn to finish in a session's VM. Reads the current busy/idle baseline, then observes GET /api/session/<session> about every second. Returns state=idle with the final outcome, busy, idle, updated and tokens once a busy turn returns to idle. If unanswered input forms are pending, returns state=waiting_input with pending [{kind, id, title, summary}] (answer them through the existing Discord/OpenCode path). At timeout_s (optional, capped at ~50s), returns the current snapshot as-is: state=busy while a busy turn is still running, or state=idle when no turn is running; call wait_opencode_turn again to keep waiting. Idle, waiting_input and timeout results also include descendants_running: the number of running child/grandchild OpenCode sessions, found by walking GET /api/session?parentID=<id> and checking GET /api/session/active (subagents may keep running after the parent returns idle). If that descendant lookup fails, the wait result is still returned and descendants_running is omitted with descendants_error. Unknown session ids, unknown OpenCode session ids and sessions without OpenCode are errors.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpWaitOpenCodeTurnIn) (*mcp.CallToolResult, openCodeTurnState, error) {
		sess, err := s.openCodeSessionForMCP(in.SessionID)
		if err != nil {
			return nil, openCodeTurnState{}, err
		}
		sessionID, err := cleanOpenCodeMCPID(in.Session)
		if err != nil {
			return nil, openCodeTurnState{}, err
		}
		out, err := s.waitOpenCodeTurn(ctx, sess, sessionID, in.TimeoutS)
		if err != nil {
			return nil, openCodeTurnState{}, err
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_opencode_messages",
		Description: "Get recent messages of one OpenCode session, newest first, summarized as id, type, time, text, truncated and tools. limit defaults to 20 and is capped at 50; max_text sets the maximum characters of each message text (optional, default and max 1000); before is a message id to page to older messages. Unknown session ids, unknown OpenCode session ids and sessions without OpenCode are errors.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpOpenCodeMessagesIn) (*mcp.CallToolResult, mcpOpenCodeMessagesOut, error) {
		sess, err := s.openCodeSessionForMCP(in.SessionID)
		if err != nil {
			return nil, mcpOpenCodeMessagesOut{}, err
		}
		sessionID, err := cleanOpenCodeMCPID(in.Session)
		if err != nil {
			return nil, mcpOpenCodeMessagesOut{}, err
		}
		messages, err := s.fetchOpenCodeMessages(ctx, sess, sessionID, in.Limit, in.Before, in.MaxText)
		if err != nil {
			return nil, mcpOpenCodeMessagesOut{}, err
		}
		return nil, mcpOpenCodeMessagesOut{Messages: messages}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_opencode_skills",
		Description: "List the OpenCode skills available in the VM's /work directory, with id, name and description. Descriptions are truncated to 200 characters by default; set full=true for full descriptions. Unknown session ids and sessions without OpenCode are errors.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpOpenCodeSkillsIn) (*mcp.CallToolResult, mcpOpenCodeSkillsOut, error) {
		sess, err := s.openCodeSessionForMCP(in.SessionID)
		if err != nil {
			return nil, mcpOpenCodeSkillsOut{}, err
		}
		skills, err := s.fetchOpenCodeSkills(ctx, sess, in.Full)
		if err != nil {
			return nil, mcpOpenCodeSkillsOut{}, err
		}
		return nil, mcpOpenCodeSkillsOut{Skills: skills}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "create_opencode_session",
		Description: "Create a new OpenCode session in one session's VM with the given title and directory (directory defaults to /work) and return its id. Unknown session ids and sessions without OpenCode are errors.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpOpenCodeCreateIn) (*mcp.CallToolResult, mcpOpenCodeCreateOut, error) {
		sess, err := s.openCodeSessionForMCP(in.SessionID)
		if err != nil {
			return nil, mcpOpenCodeCreateOut{}, err
		}
		id, err := s.createOpenCodeSession(ctx, sess, in.Title, in.Directory)
		if err != nil {
			return nil, mcpOpenCodeCreateOut{}, err
		}
		return nil, mcpOpenCodeCreateOut{ID: id}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "prompt_opencode_session",
		Description: "Send a prompt to one OpenCode session in a session's VM and start the agent, returning message_id once queued. text must be non-empty and at most 32000 characters; skills optionally attaches skills by id. Unknown session ids, unknown OpenCode session ids and sessions without OpenCode are errors.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpOpenCodePromptIn) (*mcp.CallToolResult, mcpOpenCodePromptOut, error) {
		sess, err := s.openCodeSessionForMCP(in.SessionID)
		if err != nil {
			return nil, mcpOpenCodePromptOut{}, err
		}
		sessionID, err := cleanOpenCodeMCPID(in.Session)
		if err != nil {
			return nil, mcpOpenCodePromptOut{}, err
		}
		messageID, err := s.promptOpenCodeSession(ctx, sess, sessionID, in.Text, in.Skills)
		if err != nil {
			return nil, mcpOpenCodePromptOut{}, err
		}
		return nil, mcpOpenCodePromptOut{MessageID: messageID}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "interrupt_opencode_session",
		Description: "Interrupt one OpenCode session's running agent in a session's VM. Returns whether an execution was interrupted. Unknown session ids, unknown OpenCode session ids and sessions without OpenCode are errors.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpOpenCodeSessionRefIn) (*mcp.CallToolResult, mcpOpenCodeInterruptOut, error) {
		sess, err := s.openCodeSessionForMCP(in.SessionID)
		if err != nil {
			return nil, mcpOpenCodeInterruptOut{}, err
		}
		sessionID, err := cleanOpenCodeMCPID(in.Session)
		if err != nil {
			return nil, mcpOpenCodeInterruptOut{}, err
		}
		interrupted, err := s.interruptOpenCodeSession(ctx, sess, sessionID)
		if err != nil {
			return nil, mcpOpenCodeInterruptOut{}, err
		}
		return nil, mcpOpenCodeInterruptOut{Interrupted: interrupted}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "delete_opencode_session",
		Description: "Delete one OpenCode session and its child sessions in a session's VM. Unknown session ids, unknown OpenCode session ids and sessions without OpenCode are errors.",
		Annotations: destructive,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpOpenCodeSessionRefIn) (*mcp.CallToolResult, mcpOpenCodeDeleteOut, error) {
		sess, err := s.openCodeSessionForMCP(in.SessionID)
		if err != nil {
			return nil, mcpOpenCodeDeleteOut{}, err
		}
		sessionID, err := cleanOpenCodeMCPID(in.Session)
		if err != nil {
			return nil, mcpOpenCodeDeleteOut{}, err
		}
		if err := s.deleteOpenCodeSession(ctx, sess, sessionID); err != nil {
			return nil, mcpOpenCodeDeleteOut{}, err
		}
		return nil, mcpOpenCodeDeleteOut{Deleted: true}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "read_file",
		Description: "Read a file from a session's VM. Only paths under /work or /tmp are allowed; .. and symlinks that escape them are rejected. " +
			"Returns {content, eof, size}; content is paged by byte offset and limit (limit defaults to 65536 bytes and is capped at 262144 bytes). " +
			"Unknown session ids, sessions without file access and non-regular files are errors.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpReadFileIn) (*mcp.CallToolResult, mcpReadFileOut, error) {
		out, err := s.readFileOut(ctx, in)
		if err != nil {
			return nil, mcpReadFileOut{}, err
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "list_dir",
		Description: "List a directory in a session's VM. Only paths under /work or /tmp are allowed; .. and symlinks that escape them are rejected. " +
			"Returns {entries: [{name, type (directory / file / symlink), size}]} up to 1000 sorted entries (truncated=true when more exist). " +
			"Unknown session ids, sessions without file access and non-directories are errors.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpListDirIn) (*mcp.CallToolResult, mcpListDirOut, error) {
		out, err := s.listDirOut(ctx, in)
		if err != nil {
			return nil, mcpListDirOut{}, err
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "pull_file",
		Description: "Pull a file's contents from a session's VM as base64 (up to 8 MiB). Only paths under /work or /tmp are allowed; .. and symlinks that escape them are rejected. " +
			"Returns {path, size, encoding (base64), content_base64, data_base64, data, content} where the base64 aliases hold the same encoded bytes. " +
			"Unknown session ids, sessions without file access, non-regular files and files over the size limit are errors.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpPullFileIn) (*mcp.CallToolResult, mcpPullFileOut, error) {
		out, err := s.pullFileOut(ctx, in)
		if err != nil {
			return nil, mcpPullFileOut{}, err
		}
		return nil, out, nil
	})

	return srv
}

// boolPtr は *bool を作る (アノテーションの既定値がポインタのため)。
func boolPtr(b bool) *bool { return &b }

// openCodeSessionForMCP は hub のセッションから opencode socket を持つものを取り出す。
func (s *Server) openCodeSessionForMCP(sessionID string) (*Session, error) {
	sess, ok := s.reg.get(sessionID)
	if !ok {
		return nil, fmt.Errorf("セッションが見つからない: %s", sessionID)
	}
	if sess.OpenCode == "" {
		return nil, fmt.Errorf("このセッションは opencode を使えない: %s", sessionID)
	}
	return sess, nil
}

// cleanOpenCodeMCPID は opencode のセッション ID 入力を整える。
func cleanOpenCodeMCPID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return "", errors.New("session を指定してください")
	}
	return id, nil
}

// mcpNoteMaxRunes は承認依頼の備考 (note) の長さの上限 (文字数)。
const mcpNoteMaxRunes = 500

// cleanMCPNote は備考を整える。前後の空白を落とし、長すぎればエラーに
// する。承認を作る前に呼ぶ。
func cleanMCPNote(note string) (string, error) {
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > mcpNoteMaxRunes {
		return "", fmt.Errorf("note は %d 文字までです", mcpNoteMaxRunes)
	}
	return note, nil
}

// ---- 承認と実行の待ち合わせ ----

// beginMCPApproval は MCP からの承認依頼を作る。依頼を作ったら、差し込み口
// (mcpApprovalCreated) があれば作った 1 件の写しを渡す。
func (s *Server) beginMCPApproval(action, tokenName, summary string, detail map[string]any) *mcpApprovalPending {
	p := s.approvals.beginMCPApproval(action, tokenName, summary, detail)
	if s.mcpApprovalCreated != nil {
		if view, ok := s.approvalView(p.ID()); ok {
			s.mcpApprovalCreated(view)
		}
	}
	return p
}

// approvalView は承認待ちの一覧から ID に一致する 1 件を取り出す。
func (s *Server) approvalView(id string) (approvalView, bool) {
	for _, v := range s.approvals.list() {
		if v.ID == id {
			return v, true
		}
	}
	return approvalView{}, false
}

// startMCPAction は承認依頼を作り、決着したら exec を実行する goroutine を
// 1 本だけ起こして、結果待ちの入れ物と承認 ID を返す。拒否・質問・期限切れ
// では exec を呼ばない。ツール呼び出しが先に返っても、あとから承認されれば
// 実行する。
func (s *Server) startMCPAction(action, tokenName, summary string, detail map[string]any, exec func() map[string]any) (string, *mcpOutcome) {
	pending := s.beginMCPApproval(action, tokenName, summary, detail)
	id := pending.ID()
	o := s.newMCPOutcome(id)
	go func() {
		<-pending.Done()
		var result map[string]any
		switch pending.Decision() {
		case approvalApproved:
			result = exec()
		case approvalDenied:
			result = map[string]any{"status": mcpStatusDenied, "approval_id": id}
		case approvalQuestion:
			result = map[string]any{"status": mcpStatusQuestion, "approval_id": id, "question": pending.Question()}
		default:
			result = map[string]any{"status": mcpStatusExpired, "approval_id": id}
		}
		s.resolveMCPOutcome(o, result)
	}()
	return id, o
}

// newMCPOutcome は承認 ID の結果待ちの入れ物を作って登録する。
func (s *Server) newMCPOutcome(id string) *mcpOutcome {
	o := &mcpOutcome{Done: make(chan struct{})}
	s.mcpOutcomesMu.Lock()
	defer s.mcpOutcomesMu.Unlock()
	s.pruneMCPOutcomesLocked(time.Now())
	if s.mcpOutcomes == nil {
		s.mcpOutcomes = map[string]*mcpOutcome{}
	}
	s.mcpOutcomes[id] = o
	return o
}

// resolveMCPOutcome は結果を記録して待ち手を起こす。決着は 1 件につき一度きり。
func (s *Server) resolveMCPOutcome(o *mcpOutcome, result map[string]any) {
	s.mcpOutcomesMu.Lock()
	defer s.mcpOutcomesMu.Unlock()
	if !o.resolvedAt.IsZero() {
		return
	}
	o.Result = result
	o.resolvedAt = time.Now()
	close(o.Done)
}

// pruneMCPOutcomesLocked は決着から mcpOutcomeTTL を過ぎた結果を忘れる。
func (s *Server) pruneMCPOutcomesLocked(now time.Time) {
	for id, o := range s.mcpOutcomes {
		if !o.resolvedAt.IsZero() && now.Sub(o.resolvedAt) >= mcpOutcomeTTL {
			delete(s.mcpOutcomes, id)
		}
	}
}

// lookupMCPOutcome は承認 ID の結果待ちを返す。決着済みなら結果も返す。
func (s *Server) lookupMCPOutcome(id string) (o *mcpOutcome, result map[string]any, ok bool) {
	s.mcpOutcomesMu.Lock()
	defer s.mcpOutcomesMu.Unlock()
	s.pruneMCPOutcomesLocked(time.Now())
	o, ok = s.mcpOutcomes[id]
	if !ok {
		return nil, nil, false
	}
	if o.resolvedAt.IsZero() {
		return o, nil, true
	}
	return o, o.Result, true
}

// waitMCPOutcome は結果が出るまで最大 wait だけ待つ。決着済みならすぐ返す。
func waitMCPOutcome(o *mcpOutcome, wait time.Duration) (map[string]any, bool) {
	select {
	case <-o.Done:
		return o.Result, true
	case <-time.After(wait):
		return nil, false
	}
}

// awaitMCPOutcome はツール呼び出しの待ち。決まらなければ pending を返す。
func (s *Server) awaitMCPOutcome(id string, o *mcpOutcome) mcpOutcomeOut {
	if res, ok := waitMCPOutcome(o, mcpApprovalWait); ok {
		return outcomeOut(res)
	}
	return mcpOutcomeOut{Status: mcpStatusPending, ApprovalID: id}
}

// waitApprovalOutcome は wait_approval の中身。結果の入れ物があれば決着を
// 待ち、無ければ承認待ちの一覧に残っているかどうかだけを見る。
func (s *Server) waitApprovalOutcome(id string) mcpOutcomeOut {
	if o, result, ok := s.lookupMCPOutcome(id); ok {
		if result != nil {
			return outcomeOut(result)
		}
		return s.awaitMCPOutcome(id, o)
	}
	for _, v := range s.approvals.list() {
		if v.ID == id && v.Source == approvalSourceMCP {
			return mcpOutcomeOut{Status: mcpStatusPending, ApprovalID: id}
		}
	}
	return mcpOutcomeOut{Status: mcpStatusUnknown, ApprovalID: id}
}

// outcomeOut は実行結果の map をツールの出力に写す。
func outcomeOut(res map[string]any) mcpOutcomeOut {
	return mcpOutcomeOut{
		Status:     strOf(res, "status"),
		ApprovalID: strOf(res, "approval_id"),
		LaunchID:   strOf(res, "launch_id"),
		StartupURL: strOf(res, "startup_url"),
		SessionID:  strOf(res, "session_id"),
		Question:   strOf(res, "question"),
		Error:      strOf(res, "error"),
	}
}

// strOf は map の値を文字列として取り出す。
func strOf(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

// ---- 実行 ----

// launchProcess は run の子プロセスを起動する関数を返す (テストで差し替え可能)。
func (s *Server) launchProcess() func(string, launchOptions) (io.ReadCloser, func() error, error) {
	if s.cfg.LaunchProcess != nil {
		return s.cfg.LaunchProcess
	}
	return defaultLaunchProcess
}

// launchApprovalSummary は承認画面に出す起動の概要を作る。URL は資格情報を
// 含まない正規化済みのホストとパスだけを使う。
func launchApprovalSummary(refs []remoterepo.Ref, agent string) string {
	parts := make([]string, 0, len(refs))
	for _, ref := range refs {
		if ref.Scheme == "file" {
			parts = append(parts, "file://"+ref.FilePath)
			continue
		}
		parts = append(parts, ref.HostKey+"/"+ref.Path)
	}
	name := agent
	if name == "" {
		name = "既定"
	}
	return fmt.Sprintf("run の起動: %s (agent=%s)", strings.Join(parts, ", "), name)
}

// launchApprovalDetail は承認画面に出す起動の全項目を返す。
func launchApprovalDetail(req launchRequest) map[string]any {
	detail := make(map[string]any, len(launchFieldMetas))
	for _, f := range launchFieldMetas {
		detail[f.key] = f.value(req)
	}
	return detail
}

// validateLaunchFields は起動リクエストの各項目 (URL の許可照合を除く) を
// 確かめる。Web の起動 API と MCP の launch_run で同じ規則を使う。
func validateLaunchFields(req launchRequest) error {
	if req.Agent != "" && !validLaunchAgent(req.Agent) {
		return errors.New("agent の値が不正")
	}
	if req.Agent == "remote" {
		return errors.New("agent の \"remote\" は廃止されました。エージェントを自動起動しない場合は agent に \"none\" を指定し、remote login を有効にしてください")
	}
	if req.Agent == "none" && !req.Remote {
		return errors.New("agent が \"none\" のときは remote login が必要です (API 中継も remote login も無い VM は起動できません)")
	}
	if req.Image != "" && !validLaunchAgent(req.Image) {
		return errors.New("image の値が不正")
	}
	if req.Theme != "" && req.Theme != "light" && req.Theme != "dark" {
		return errors.New("theme の値が不正")
	}
	if req.Branch != "" && remoterepo.ValidateBranch(req.Branch) != nil {
		return errors.New("branch の値が不正")
	}
	if req.CPUs < 0 || req.CPUs > 64 {
		return errors.New("cpus の値が不正")
	}
	if req.MemMiB < 0 || (req.MemMiB > 0 && req.MemMiB < 256) || req.MemMiB > 262144 {
		return errors.New("mem_mib の値が不正")
	}
	if !validLaunchTools(req.Tools) {
		return errors.New("tools の値が不正")
	}
	if req.Tools != "" && (len(req.WithTools) > 0 || len(req.WithoutTools) > 0) {
		return errors.New("tools と with_tools / without_tools は同時に指定できない")
	}
	for _, field := range []struct {
		label string
		names []string
	}{{"with_tools", req.WithTools}, {"without_tools", req.WithoutTools}} {
		if len(field.names) > 32 {
			return fmt.Errorf("%s は 32 件までです", field.label)
		}
		for _, name := range field.names {
			if !validLaunchAgent(name) {
				return fmt.Errorf("%s の名前が不正: %s", field.label, name)
			}
		}
	}
	if len(req.Allow) > 32 {
		return errors.New("allow は 32 件までです")
	}
	for _, d := range req.Allow {
		if !validLaunchDomain(d) {
			return errors.New("allow のドメインが不正: " + d)
		}
	}
	if len(req.URLs) == 0 {
		return errors.New("リモート URL を 1 つ以上指定してください")
	}
	if len(req.URLs) > maxLaunchURLs {
		return fmt.Errorf("リモート URL は %d 件までです", maxLaunchURLs)
	}
	return nil
}

// autoMCPLaunchRemote は MCP の launch_run で remote login を有効にするかを
// hub の設定から決める。Tailscale の auth key を取得できるなら有効にする。
// agent が none のときは remote login が必須なので、取得できない理由を返す。
func (s *Server) autoMCPLaunchRemote(agent string) (bool, error) {
	if _, err := s.cfg.Remote.AuthKey(); err == nil {
		return true, nil
	} else if agent == "none" {
		return false, fmt.Errorf("agent が \"none\" のときは remote login が必要だが、%w", err)
	}
	return false, nil
}

// checkLaunchRequest は launch_run の入力を handleLaunch と同じ規則で確かめ、
// 正規化した URL と照合用の参照を返す。承認を作る前に呼ぶ。
func (s *Server) checkLaunchRequest(req launchRequest) ([]string, []remoterepo.Ref, error) {
	if err := validateLaunchFields(req); err != nil {
		return nil, nil, err
	}
	rules, err := s.launchRepoRules()
	if err != nil {
		s.logf("remote_repos.allowed_hosts を解釈できない: %v", err)
		return nil, nil, errors.New("リモートリポジトリの許可ホスト設定が不正")
	}
	if len(rules) == 0 {
		return nil, nil, errors.New("remote_repos.allowed_hosts が空なのでリモートリポジトリを起動できない")
	}
	urls := make([]string, 0, len(req.URLs))
	refs := make([]remoterepo.Ref, 0, len(req.URLs))
	for _, raw := range req.URLs {
		trimmed, ref, err := validateLaunchURL(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("リモート URL が不正: %s: %v", remoterepo.RedactURL(raw), err)
		}
		if !remoterepo.Allowed(ref, rules) {
			return nil, nil, fmt.Errorf("リモート URL は許可されていない: %s", remoterepo.RedactURL(trimmed))
		}
		urls = append(urls, trimmed)
		refs = append(refs, ref)
	}
	return urls, refs, nil
}

// executeLaunch は承認された起動を実行する。共通実行コアを呼び、結果を
// MCP の構造化出力へ写す。承認までの間に設定が変わりうるので、コア内で
// 入力は実行時にもう一度確かめられる。
func (s *Server) executeLaunch(req launchRequest) map[string]any {
	launchID, err := s.startLaunch(req)
	if err != nil {
		return map[string]any{"status": mcpStatusError, "error": err.Error()}
	}
	return map[string]any{
		"status":      mcpStatusStarted,
		"launch_id":   launchID,
		"startup_url": "/startup/" + url.PathEscape(launchID),
	}
}

// executeTerminate は承認されたセッション終了を実行する。実行時にセッションを
// 引き直し、既に終わっていれば already_finished を返す。
func (s *Server) executeTerminate(sessionID string) map[string]any {
	sess, ok := s.reg.get(sessionID)
	if !ok {
		return map[string]any{"status": mcpStatusFinished, "session_id": sessionID}
	}
	sent, err := s.requestTerminate(sess)
	if err != nil {
		return map[string]any{
			"status": mcpStatusError, "error": "エージェントを終了できない", "session_id": sessionID,
		}
	}
	if sent {
		s.logf("セッションの終了を要求 (MCP): %s", sess.Name)
	}
	return map[string]any{"status": mcpStatusTerminated, "session_id": sessionID}
}

// ---- 読み取りツール ----

// listSessionsOut は登録中のセッションを名前順に並べて返す。中身はセッション
// 画面と同じ sessionDetailInfo。
func (s *Server) listSessionsOut() mcpSessionsOut {
	sessions := s.reg.list()
	out := mcpSessionsOut{Sessions: make([]map[string]string, 0, len(sessions))}
	for _, sess := range sessions {
		out.Sessions = append(out.Sessions, sessionDetailInfo(sess))
	}
	sort.Slice(out.Sessions, func(i, j int) bool {
		if out.Sessions[i]["name"] != out.Sessions[j]["name"] {
			return out.Sessions[i]["name"] < out.Sessions[j]["name"]
		}
		return out.Sessions[i]["id"] < out.Sessions[j]["id"]
	})
	return out
}

// startupLogOut は起動ログを返す。ログが無い ID は status=unavailable だけを返す。
func (s *Server) startupLogOut(id string) mcpStartupOut {
	return startupOutOf(s.startupInfo(id))
}

// waitStartupOut は起動ログが terminal になるまで待つ。timeout_s を省略した
// 場合や上限を超える場合は mcpStartupWait で区切る。terminal にならなければ
// 現時点のスナップショットをそのまま返す。
func (s *Server) waitStartupOut(ctx context.Context, id string, timeoutS int) (mcpStartupOut, error) {
	if timeoutS < 0 {
		return mcpStartupOut{}, errors.New("timeout_s の値が不正")
	}
	wait := mcpStartupWait
	if timeoutS > 0 {
		if req := time.Duration(timeoutS) * time.Second; req < wait {
			wait = req
		}
	}
	deadline := time.Now().Add(wait)
	for {
		info, updated := s.startupSnapshot(id)
		if info.State != StartupStateStarting {
			return startupOutOf(info), nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 || updated == nil {
			return startupOutOf(info), nil
		}
		timer := time.NewTimer(remaining)
		select {
		case <-updated:
			timer.Stop()
		case <-timer.C:
			info, _ = s.startupSnapshot(id)
			return startupOutOf(info), nil
		case <-ctx.Done():
			timer.Stop()
			return startupOutOf(info), nil
		}
	}
}

// startupOutOf は startupInfo を MCP の出力に写す。
func startupOutOf(info startupInfo) mcpStartupOut {
	if info.State == StartupStateUnavailable {
		return mcpStartupOut{Status: StartupStateUnavailable}
	}
	out := mcpStartupOut{
		Status:     info.State,
		Log:        info.Log,
		LaunchID:   info.ID,
		Name:       info.Name,
		Error:      info.Error,
		UpdatedAt:  info.UpdatedAt,
		SessionURL: info.SessionURL,
	}
	if info.SessionExists {
		if rest, ok := strings.CutPrefix(info.SessionURL, "/sessions/"); ok {
			if unescaped, err := url.PathUnescape(rest); err == nil {
				out.SessionID = unescaped
			}
		}
	}
	return out
}
