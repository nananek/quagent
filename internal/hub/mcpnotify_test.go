package hub

import (
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/notifyhub"
)

// fakeNotifyMsg は notifyhub の回線メッセージの写し (テスト用)。
type fakeNotifyMsg struct {
	Type      string       `json:"type"`
	SessionID string       `json:"session_id,omitempty"`
	Key       string       `json:"key,omitempty"`
	Msg       *console.Msg `json:"msg,omitempty"`
	Settled   bool         `json:"settled,omitempty"`
	SettleMsg *console.Msg `json:"settle_msg,omitempty"`
	UpdateSeq uint64       `json:"update_seq,omitempty"`
	AckSeq    uint64       `json:"ack_seq,omitempty"`
	RequestID string       `json:"request_id,omitempty"`
	Seq       uint64       `json:"seq,omitempty"`
	Decision  any          `json:"decision,omitempty"`
}

// fakeNotifyHub は discord-hub の代わりに Unix socket で受ける偽物。
type fakeNotifyHub struct {
	t       *testing.T
	ln      net.Listener
	conn    net.Conn
	enc     *json.Encoder
	mu      sync.Mutex
	updates chan fakeNotifyMsg
}

func startFakeNotifyHub(t *testing.T) *fakeNotifyHub {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "discord-hub.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeNotifyHub{t: t, ln: ln, updates: make(chan fakeNotifyMsg, 64)}
	go f.serve()
	t.Cleanup(func() { ln.Close() })
	return f
}

func (f *fakeNotifyHub) serve() {
	conn, err := f.ln.Accept()
	if err != nil {
		return
	}
	f.mu.Lock()
	f.conn = conn
	f.enc = json.NewEncoder(conn)
	f.mu.Unlock()
	dec := json.NewDecoder(conn)
	for {
		var m fakeNotifyMsg
		if err := dec.Decode(&m); err != nil {
			return
		}
		if m.Type == "register" {
			f.send(map[string]any{"type": "registered", "session_id": m.SessionID})
			continue
		}
		f.updates <- m
	}
}

func (f *fakeNotifyHub) send(v any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.enc != nil {
		_ = f.enc.Encode(v)
	}
}

func (f *fakeNotifyHub) waitUpdate(t *testing.T, what string, pred func(fakeNotifyMsg) bool) fakeNotifyMsg {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case m := <-f.updates:
			if pred(m) {
				return m
			}
		case <-deadline:
			t.Fatalf("%s の update が届かない", what)
		}
	}
}

func (f *fakeNotifyHub) ack(u fakeNotifyMsg, requestID string) {
	f.send(map[string]any{
		"type": "request_ack", "key": u.Key,
		"update_seq": u.UpdateSeq, "request_id": requestID,
	})
}

func (f *fakeNotifyHub) decideQuestion(u fakeNotifyMsg, requestID string, seq uint64, question string) {
	f.send(map[string]any{
		"type": "decision", "key": u.Key, "request_id": requestID, "seq": seq,
		"decision": map[string]any{
			"type": "mcpdecide", "id": u.Msg.ID,
			"status": string(access.Question), "question": question,
		},
	})
}

func (f *fakeNotifyHub) decide(u fakeNotifyMsg, requestID string, seq uint64, status access.Status) {
	f.send(map[string]any{
		"type": "decision", "key": u.Key, "request_id": requestID, "seq": seq,
		"decision": map[string]any{"type": "mcpdecide", "id": u.Msg.ID, "status": string(status)},
	})
}

func setupMCPNotifyRelay(t *testing.T) (*Server, *mcpNotifyRelay, *fakeNotifyHub) {
	t.Helper()
	fake := startFakeNotifyHub(t)
	sock := fake.ln.Addr().String()
	srv := &Server{approvals: newApprovalRegistry()}
	relay := &mcpNotifyRelay{
		srv:  srv,
		seq:  map[int]string{},
		byID: map[string]int{},
		next: 10000,
	}
	bridge := notifyhub.StartBridge(notifyhub.BridgeConfig{
		Socket: sock, SessionID: mcpNotifySessionID, Secret: "test-secret",
		Repo: "quagent hub (MCP)",
	}, relay, func(string) {})
	relay.bridge = bridge
	srv.mcpNotify = relay
	srv.mcpApprovalCreated = relay.Created
	srv.approvals.onMCPResolved = func(p *mcpApprovalPending) { relay.Resolved(p) }
	t.Cleanup(bridge.Close)
	return srv, relay, fake
}

// Discord のボタン判断が承認レジストリへ届き、Web の判断は決着として
// Discord 側へ返り、Discord 側の時間切れは判断として扱わないことを確かめる。
func TestMCPNotifyRelayFlow(t *testing.T) {
	srv, _, fake := setupMCPNotifyRelay(t)

	// 起動の承認依頼が Discord へ届き、ボタンで承認される。
	p := srv.beginMCPApproval(mcpActionLaunch, "tok", "run の起動: repo", map[string]any{
		"repo": "https://example.com/r.git", "agent": "none", "remote": true,
	})
	up := fake.waitUpdate(t, "mcplaunch", func(m fakeNotifyMsg) bool {
		return m.Type == "update" && m.Msg != nil && m.Msg.Type == "mcplaunch"
	})
	if up.Msg.Reason != "run の起動: repo" || !strings.Contains(up.Msg.Text, "エージェント: none") || !strings.Contains(up.Msg.Text, "リモートログイン: 有効") {
		t.Errorf("カード内容: %+v", up.Msg)
	}
	if up.Msg.DeadlineUnix <= 0 {
		t.Errorf("期限がカードへ渡っていない: %+v", up.Msg)
	}
	fake.ack(up, "req-1")
	fake.decide(up, "req-1", 1, access.Approved)
	select {
	case <-p.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("Discord の承認が届かない")
	}
	if p.Decision() != approvalApproved || p.DecidedBy() != approvalDecidedByDiscord {
		t.Errorf("決着: decision=%q by=%q", p.Decision(), p.DecidedBy())
	}
	settled := fake.waitUpdate(t, "mcplaunchsettled", func(m fakeNotifyMsg) bool {
		return m.Type == "update" && m.Settled && m.SettleMsg != nil && m.SettleMsg.Type == "mcplaunchsettled"
	})
	if settled.SettleMsg.Status != access.Approved {
		t.Errorf("決着メッセージ: %+v", settled.SettleMsg)
	}

	// 終了の承認依頼を Web で拒否すると、決着が Discord へ返る。
	p2 := srv.beginMCPApproval(mcpActionTerminate, "tok", "セッションの終了: x", nil)
	up2 := fake.waitUpdate(t, "mcpterminate", func(m fakeNotifyMsg) bool {
		return m.Type == "update" && m.Msg != nil && m.Msg.Type == "mcpterminate"
	})
	fake.ack(up2, "req-2")
	if !srv.approvals.decideMCP(p2.ID(), approvalDecidedByWeb, false) {
		t.Fatal("Web の判断が通らない")
	}
	settled2 := fake.waitUpdate(t, "mcpterminatesettled", func(m fakeNotifyMsg) bool {
		return m.Type == "update" && m.Settled && m.SettleMsg != nil && m.SettleMsg.Type == "mcpterminatesettled"
	})
	if settled2.SettleMsg.Status != access.Denied || !strings.Contains(settled2.SettleMsg.Text, "Web") {
		t.Errorf("Web 判断の決着: %+v", settled2.SettleMsg)
	}

	// Discord 側の時間切れは判断として扱わない。
	p3 := srv.beginMCPApproval(mcpActionLaunch, "tok", "run の起動: y", nil)
	up3 := fake.waitUpdate(t, "mcplaunch 2件目", func(m fakeNotifyMsg) bool {
		return m.Type == "update" && m.Msg != nil && m.Msg.Type == "mcplaunch"
	})
	fake.ack(up3, "req-3")
	fake.decide(up3, "req-3", 2, access.TimedOut)
	select {
	case <-p3.Done():
		t.Fatal("時間切れが判断として扱われた")
	case <-time.After(500 * time.Millisecond):
	}
	if p3.Decision() != "" {
		t.Errorf("時間切れ後の決着: %q", p3.Decision())
	}
}

// 詳細の整形: 指定した項目は値で、未指定の項目は既定の文言で並ぶことを
// 確かめる。
func TestMCPNotifyDetailText(t *testing.T) {
	got := mcpNotifyDetailText(map[string]any{
		"urls":  []string{"https://github.com/nananek/quagent.git"},
		"agent": "none", "remote": false, "image": "", "cpus": 0, "mem_mib": 0,
		"tools": "", "allow": []string{}, "local_head": false,
		"nested_virt": false, "pr_approval_off": false,
	})
	want := "リポジトリ: https://github.com/nananek/quagent.git\nエージェント: none\nリモートログイン: 無効\nイメージ: 既定\nCPU: 既定\nメモリ: 既定\n外部ツール: 既定\n許可ドメイン: なし\nローカル HEAD: 使わない\nNested Virtualization: 無効\nPR 承認の省略: 省略しない"
	if got != want {
		t.Errorf("既定の文言: got %q, want %q", got, want)
	}

	got = mcpNotifyDetailText(map[string]any{
		"agent": "claude", "remote": true, "branch": "feat/x", "cpus": 4, "mem_mib": 8192,
		"allow": []string{"example.com", "api.example.com"}, "local_head": true,
	})
	want = "エージェント: claude\nリモートログイン: 有効\nブランチ: feat/x\nCPU: 4\nメモリ: 8 GiB\n許可ドメイン: example.com, api.example.com\nローカル HEAD: 使う"
	if got != want {
		t.Errorf("指定項目の整形: got %q, want %q", got, want)
	}
}

// TestMCPNotifyDetailTextPinned は Discord 本文の全文を主要ケースで固定する。
func TestMCPNotifyDetailTextPinned(t *testing.T) {
	t.Run("MCP launch_run の全項目未指定", func(t *testing.T) {
		detail := launchApprovalDetail(launchRequest{
			URLs: []string{"https://github.com/nananek/quagent.git"},
		})
		want := "リポジトリ: https://github.com/nananek/quagent.git\n" +
			"エージェント: 既定 (opencode)\n" +
			"リモートログイン: 無効\n" +
			"イメージ: 既定\n" +
			"ブランチ: 既定ブランチ\n" +
			"CPU: 既定\n" +
			"メモリ: 既定\n" +
			"外部ツール: 既定\n" +
			"追加するツール: なし\n" +
			"除外するツール: なし\n" +
			"許可ドメイン: なし\n" +
			"ローカル HEAD: 使わない\n" +
			"Nested Virtualization: 無効\n" +
			"PR 承認の省略: 省略しない"
		if got := mcpNotifyDetailText(detail); got != want {
			t.Errorf("全項目未指定の本文 = %q, want %q", got, want)
		}
	})

	t.Run("全項目指定", func(t *testing.T) {
		detail := launchApprovalDetail(launchRequest{
			URLs:          []string{"https://github.com/org/a.git", "https://github.com/org/b.git"},
			Agent:         "claude",
			Remote:        true,
			Branch:        "feat/x",
			Image:         "arch",
			CPUs:          4,
			MemMiB:        8192,
			Tools:         "all",
			WithTools:     []string{"github"},
			WithoutTools:  []string{"docs"},
			Allow:         []string{"example.com", "api.example.com"},
			LocalHead:     true,
			NestedVirt:    true,
			PRApprovalOff: true,
		})
		want := "リポジトリ: https://github.com/org/a.git\n" +
			"https://github.com/org/b.git\n" +
			"エージェント: claude\n" +
			"リモートログイン: 有効\n" +
			"イメージ: arch\n" +
			"ブランチ: feat/x\n" +
			"CPU: 4\n" +
			"メモリ: 8 GiB\n" +
			"外部ツール: all\n" +
			"追加するツール: github\n" +
			"除外するツール: docs\n" +
			"許可ドメイン: example.com, api.example.com\n" +
			"ローカル HEAD: 使う\n" +
			"Nested Virtualization: 有効\n" +
			"PR 承認の省略: 省略する"
		if got := mcpNotifyDetailText(detail); got != want {
			t.Errorf("全項目指定の本文 = %q, want %q", got, want)
		}
	})

	t.Run("terminate 系", func(t *testing.T) {
		got := mcpNotifyDetailText(map[string]any{
			"repo":         "/repo/a",
			"session_name": "alpha",
			"session_id":   "r1",
		})
		want := "リポジトリ: /repo/a\nセッション: alpha\nセッション ID: r1"
		if got != want {
			t.Errorf("terminate の本文 = %q, want %q", got, want)
		}
	})

	t.Run("未知キーは辞書順で末尾", func(t *testing.T) {
		got := mcpNotifyDetailText(map[string]any{
			"urls":  []string{"https://github.com/nananek/quagent.git"},
			"zeta":  "最後",
			"alpha": "先頭",
			"empty": "",
		})
		want := "リポジトリ: https://github.com/nananek/quagent.git\nalpha: 先頭\nzeta: 最後"
		if got != want {
			t.Errorf("未知キーの本文 = %q, want %q", got, want)
		}
	})

	t.Run("note を含む", func(t *testing.T) {
		detail := launchApprovalDetail(launchRequest{
			URLs: []string{"https://github.com/nananek/quagent.git"},
		})
		detail["note"] = "調査用に使います"
		want := "リポジトリ: https://github.com/nananek/quagent.git\n" +
			"エージェント: 既定 (opencode)\n" +
			"リモートログイン: 無効\n" +
			"イメージ: 既定\n" +
			"ブランチ: 既定ブランチ\n" +
			"CPU: 既定\n" +
			"メモリ: 既定\n" +
			"外部ツール: 既定\n" +
			"追加するツール: なし\n" +
			"除外するツール: なし\n" +
			"許可ドメイン: なし\n" +
			"ローカル HEAD: 使わない\n" +
			"Nested Virtualization: 無効\n" +
			"PR 承認の省略: 省略しない\n" +
			"備考: 調査用に使います"
		if got := mcpNotifyDetailText(detail); got != want {
			t.Errorf("note 付きの本文 = %q, want %q", got, want)
		}
	})
}

// TestMCPNotifyRelayQuestion は Discord の質問が承認レジストリへ質問として
// 届き、決着が質問文つきで Discord のカードへ返ることを確かめる。
func TestMCPNotifyRelayQuestion(t *testing.T) {
	srv, _, fake := setupMCPNotifyRelay(t)

	p := srv.beginMCPApproval(mcpActionLaunch, "tok", "run の起動: repo", nil)
	up := fake.waitUpdate(t, "mcplaunch", func(m fakeNotifyMsg) bool {
		return m.Type == "update" && m.Msg != nil && m.Msg.Type == "mcplaunch"
	})
	fake.ack(up, "req-q")
	fake.decideQuestion(up, "req-q", 1, "何の作業に使いますか?")
	select {
	case <-p.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("Discord の質問が届かない")
	}
	if p.Decision() != approvalQuestion || p.DecidedBy() != approvalDecidedByDiscord {
		t.Errorf("決着: decision=%q by=%q", p.Decision(), p.DecidedBy())
	}
	if p.Question() != "何の作業に使いますか?" {
		t.Errorf("質問文: %q", p.Question())
	}
	settled := fake.waitUpdate(t, "mcplaunchsettled", func(m fakeNotifyMsg) bool {
		return m.Type == "update" && m.Settled && m.SettleMsg != nil && m.SettleMsg.Type == "mcplaunchsettled"
	})
	if settled.SettleMsg.Status != access.Question || settled.SettleMsg.Question != "何の作業に使いますか?" {
		t.Errorf("決着メッセージ: %+v", settled.SettleMsg)
	}
	if !strings.Contains(settled.SettleMsg.Text, "Discord") {
		t.Errorf("決着の経路が本文に無い: %+v", settled.SettleMsg)
	}
}
