package hub

import (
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

	"github.com/nananek/quagent/internal/paths"
)

// waitRegistered は条件が満たされるまで短時間ごとに確かめる。
func waitRegistered(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s を待てなかった", what)
}

// startTestHub は run の state を走査する hub を起動し、サーバーと登録用 socket を返す。
func startTestHub(t *testing.T, interval time.Duration) (*Server, string) {
	t.Helper()
	s := New(Config{
		Addr:             "127.0.0.1:0",
		BaseURL:          "http://127.0.0.1:9999",
		Logger:           func(string) {},
		DiscoverInterval: interval,
	})
	sock := filepath.Join(t.TempDir(), "hub.sock")
	served := make(chan error, 1)
	go func() { served <- s.Serve(sock) }()
	t.Cleanup(func() {
		s.Close()
		select {
		case <-served:
		case <-time.After(3 * time.Second):
		}
	})
	waitRegistered(t, "hub の受け付け開始", func() bool {
		_, err := os.Stat(sock)
		return err == nil && s.Addr() != "127.0.0.1:0" && s.Addr() != ""
	})
	return s, sock
}

// TestRegisterVersionStatus は版の申告が一致・不一致・不明のときの扱いを確かめる。
// 不一致でも拒否せず、確認結果をセッション情報に残す。
func TestRegisterVersionStatus(t *testing.T) {
	cases := []struct {
		name       string
		reqVersion int
		wantStatus string
	}{
		{"一致", ProtocolVersion, VersionMatch},
		{"不一致", ProtocolVersion + 5, VersionMismatch},
		{"申告なし", 0, VersionUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			console := testConsolePath(t, "r1")
			sock := filepath.Join(t.TempDir(), "hub.sock")
			s := newTestServer()
			ln, err := s.listenRegister(sock)
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()

			reg, err := Register(sock, Request{
				ID: "r1", Name: "repo", Repo: "/repo", Agent: "opencode",
				Session: "quagent-r1", Console: console, Version: tc.reqVersion,
			}, 2*time.Second)
			if err != nil {
				t.Fatalf("版 %d の登録が拒否された: %v", tc.reqVersion, err)
			}
			defer reg.Close()

			sess, ok := s.reg.get("r1")
			if !ok {
				t.Fatal("登録されていない")
			}
			if sess.RunVersion != tc.reqVersion {
				t.Errorf("RunVersion = %d, want %d", sess.RunVersion, tc.reqVersion)
			}
			if sess.VersionStatus != tc.wantStatus {
				t.Errorf("VersionStatus = %q, want %q", sess.VersionStatus, tc.wantStatus)
			}
			// run 側も hub の版の申告を受け取って確認する。
			if reg.HubVersion != ProtocolVersion {
				t.Errorf("HubVersion = %d, want %d", reg.HubVersion, ProtocolVersion)
			}
			if reg.HubVersionStatus != VersionMatch {
				t.Errorf("HubVersionStatus = %q, want %q", reg.HubVersionStatus, VersionMatch)
			}
		})
	}
}

// TestRegisterDuplicateInstanceJoinsSameSession は同じ Instance の別経路の接続が
// 二重登録にならず同じセッションに紐づき、片方だけ切れても残ることを確かめる。
func TestRegisterDuplicateInstanceJoinsSameSession(t *testing.T) {
	console := testConsolePath(t, "r1")
	sock := filepath.Join(t.TempDir(), "hub.sock")
	s := newTestServer()
	ln, err := s.listenRegister(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	req := Request{
		ID: "r1", Name: "repo", Repo: "/repo", Agent: "opencode",
		Session: "quagent-r1", Console: console,
		Version: ProtocolVersion, Instance: "run-instance-1",
	}
	reg1, err := Register(sock, req, 2*time.Second)
	if err != nil {
		t.Fatalf("1 件目の登録: %v", err)
	}
	reg2, err := Register(sock, req, 2*time.Second)
	if err != nil {
		t.Fatalf("同じ Instance の 2 件目の登録: %v", err)
	}
	list := s.reg.list()
	if len(list) != 1 {
		t.Fatalf("二重登録された: %d 件", len(list))
	}
	sess := list[0]
	if reg2.URL() != sess.URL("http://127.0.0.1:9999") {
		t.Errorf("2 件目の URL が同じセッションを指していない: %q", reg2.URL())
	}

	// 別の Instance の run は同じ ID でも拒否する。
	other := req
	other.Instance = "run-instance-2"
	if _, err := Register(sock, other, 2*time.Second); err == nil {
		t.Error("別 Instance の同じ ID が登録できてしまう")
	}

	// 片方の接続が切れても、もう片方が生きていればセッションは残る。
	if err := reg1.Close(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, ok := s.reg.get("r1"); !ok {
		t.Fatal("片方の切断でセッションまで消えた")
	}
	if err := reg2.Close(); err != nil {
		t.Fatal(err)
	}
	waitRegistered(t, "最後の切断後の解除", func() bool {
		_, ok := s.reg.get("r1")
		return !ok
	})
}

// TestRunServerReissueViaAttachedDial は run の待ち受けと dial 登録を同じ run に
// 紐づけ、dial 側の接続で URL を再発行できることを確かめる。
func TestRunServerReissueViaAttachedDial(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	work := filepath.Join(paths.RunsDir(), "run-dial")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(t.TempDir(), "hub.sock")
	s := newTestServer()
	ln, err := s.listenRegister(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	req := Request{
		ID: "run-dial", Name: "repo", Repo: "/repo", Agent: "opencode",
		Session: "quagent-run-dial", Console: filepath.Join(work, "console.sock"),
		Version: ProtocolVersion, Instance: NewInstanceID(),
	}
	rs, err := ListenRun(paths.RunSocket(work), req, nil)
	if err != nil {
		t.Fatalf("ListenRun: %v", err)
	}
	defer rs.Close()
	info, err := os.Stat(paths.RunSocket(work))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("run.sock の権限 = %04o, want 0600", perm)
	}

	reg, err := Register(sock, req, 2*time.Second)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	defer reg.Close()
	rs.Attach(reg)

	oldURL := reg.URL()
	newURL, err := rs.Reissue()
	if err != nil {
		t.Fatalf("Reissue: %v", err)
	}
	if newURL == oldURL {
		t.Fatal("再発行しても URL が変わっていない")
	}
	sess, ok := s.reg.get("run-dial")
	if !ok {
		t.Fatal("セッションが無い")
	}
	if newURL != sess.URL("http://127.0.0.1:9999") {
		t.Errorf("再発行された URL がセッションと一致しない: %q", newURL)
	}
}

// TestHubRediscoversRunSocketAfterRestart は hub の再起動を模し、run の state に
// 残った socket だけから hub が接続し直して登録を復元することを確かめる。
func TestHubRediscoversRunSocketAfterRestart(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	work := filepath.Join(paths.RunsDir(), "run-rediscover")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	req := Request{
		ID: "run-rediscover", Name: "repo", Repo: "/repo", Agent: "opencode",
		Session: "quagent-run-rediscover", Console: filepath.Join(work, "console.sock"),
		Version: ProtocolVersion, Instance: NewInstanceID(),
	}
	rs, err := ListenRun(paths.RunSocket(work), req, nil)
	if err != nil {
		t.Fatalf("ListenRun: %v", err)
	}
	defer rs.Close()

	// 1 つ目の hub が run の socket を再発見して登録する。
	hub1, _ := startTestHub(t, 50*time.Millisecond)
	waitRegistered(t, "hub1 への再発見登録", func() bool {
		_, ok := hub1.reg.get("run-rediscover")
		return ok
	})
	sess1, _ := hub1.reg.get("run-rediscover")
	if sess1.Name != "repo" || sess1.Agent != "opencode" ||
		sess1.Tmux != "quagent-run-rediscover" ||
		sess1.Console != filepath.Join(work, "console.sock") {
		t.Errorf("再発見したメタデータが違う: %+v", sess1)
	}
	if sess1.VersionStatus != VersionMatch || sess1.RunVersion != ProtocolVersion {
		t.Errorf("版の確認結果: %+v", sess1)
	}

	// hub を再起動する (1 つ目を閉じ、新しいプロセス相当を作る)。run 側はそのまま。
	hub1.Close()

	hub2, _ := startTestHub(t, 50*time.Millisecond)
	waitRegistered(t, "hub2 への再発見登録", func() bool {
		_, ok := hub2.reg.get("run-rediscover")
		return ok
	})
	sess2, _ := hub2.reg.get("run-rediscover")
	if sess2.VersionStatus != VersionMatch || sess2.RunVersion != ProtocolVersion {
		t.Errorf("再起動後の版の確認結果: %+v", sess2)
	}

	// 再発見した接続でも URL を再発行できる。
	oldURL := sess2.URL("http://127.0.0.1:9999")
	newURL, err := rs.Reissue()
	if err != nil {
		t.Fatalf("再発見後の Reissue: %v", err)
	}
	if newURL == oldURL {
		t.Fatal("再発見後に URL が変わっていない")
	}
	if got := sess2.URL("http://127.0.0.1:9999"); newURL != got {
		t.Errorf("再発見後の再発行 URL = %q, want %q", newURL, got)
	}
}

// TestHubDiscoveryAndDialDoNotDuplicate は従来の dial 登録と hub の再発見が
// 同時に動いても、同じ run が二重登録にならないことを確かめる。
func TestHubDiscoveryAndDialDoNotDuplicate(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	work := filepath.Join(paths.RunsDir(), "run-both")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	req := Request{
		ID: "run-both", Name: "repo", Repo: "/repo", Agent: "opencode",
		Session: "quagent-run-both", Console: filepath.Join(work, "console.sock"),
		Version: ProtocolVersion, Instance: NewInstanceID(),
	}
	rs, err := ListenRun(paths.RunSocket(work), req, nil)
	if err != nil {
		t.Fatalf("ListenRun: %v", err)
	}
	defer rs.Close()

	hub, sock := startTestHub(t, 50*time.Millisecond)
	reg, err := Register(sock, req, 2*time.Second)
	if err != nil {
		t.Fatalf("dial 登録: %v", err)
	}
	defer reg.Close()
	waitRegistered(t, "登録", func() bool {
		_, ok := hub.reg.get("run-both")
		return ok
	})
	// 走査の間隔を何度か跨いでも 1 件のまま。
	time.Sleep(200 * time.Millisecond)
	list := hub.reg.list()
	if len(list) != 1 {
		t.Fatalf("再発見と dial で二重登録された: %d 件", len(list))
	}
	if list[0].VersionStatus != VersionMatch || list[0].Instance != req.Instance {
		t.Errorf("登録内容: %+v", list[0])
	}
}

// startFakeRunSocket は run 側の古い/別版の実装を模し、run.sock で hub の
// 再発見接続を待ち受けて register を送る。返したチャネルで hub の応答を受け取る。
func startFakeRunSocket(t *testing.T, dir string, version int, instance string) <-chan registerReply {
	t.Helper()
	work := filepath.Join(paths.RunsDir(), dir)
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", paths.RunSocket(work))
	if err != nil {
		t.Fatalf("偽の run.sock: %v", err)
	}
	replied := make(chan registerReply, 1)
	var connsMu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			connsMu.Lock()
			conns = append(conns, c)
			connsMu.Unlock()
			go func(c net.Conn) {
				enc := json.NewEncoder(c)
				dec := json.NewDecoder(c)
				msg := registerMsg{
					Type: "register", ID: dir, Name: "repo", Repo: "/repo", Agent: "opencode",
					Session: "quagent-" + dir, Console: filepath.Join(work, "console.sock"),
					Version: version, Instance: instance,
				}
				if err := enc.Encode(msg); err != nil {
					return
				}
				var rep registerReply
				if err := dec.Decode(&rep); err == nil {
					replied <- rep
				}
			}(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		connsMu.Lock()
		defer connsMu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return replied
}

// TestHubRediscoversVersionStatus は再発見の接続でも版の申告を確認し、一致・
// 不一致・申告なしを拒否せずセッション情報に残すことを確かめる。
func TestHubRediscoversVersionStatus(t *testing.T) {
	cases := []struct {
		name       string
		version    int
		wantStatus string
	}{
		{"一致", ProtocolVersion, VersionMatch},
		{"不一致", ProtocolVersion + 3, VersionMismatch},
		{"申告なし", 0, VersionUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			dir := "run-ver-" + tc.wantStatus
			replied := startFakeRunSocket(t, dir, tc.version, "inst-"+tc.wantStatus)

			hub, _ := startTestHub(t, 30*time.Millisecond)
			waitRegistered(t, "再発見の登録", func() bool {
				_, ok := hub.reg.get(dir)
				return ok
			})
			sess, _ := hub.reg.get(dir)
			if sess.RunVersion != tc.version {
				t.Errorf("RunVersion = %d, want %d", sess.RunVersion, tc.version)
			}
			if sess.VersionStatus != tc.wantStatus {
				t.Errorf("VersionStatus = %q, want %q", sess.VersionStatus, tc.wantStatus)
			}
			select {
			case rep := <-replied:
				if rep.Type != "registered" {
					t.Errorf("応答の種類 = %q", rep.Type)
				}
				if rep.Version != ProtocolVersion {
					t.Errorf("hub が申告した版 = %d, want %d", rep.Version, ProtocolVersion)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("hub からの応答を待てなかった")
			}
		})
	}
}

// TestReconnectReverifiesVersion は同じ run の再接続でも、毎回申告された版で
// 確認結果を更新することを確かめる。
func TestReconnectReverifiesVersion(t *testing.T) {
	console := testConsolePath(t, "r1")
	sock := filepath.Join(t.TempDir(), "hub.sock")
	s := newTestServer()
	ln, err := s.listenRegister(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	req := Request{
		ID: "r1", Name: "repo", Repo: "/repo", Agent: "opencode",
		Session: "quagent-r1", Console: console,
		Version: ProtocolVersion, Instance: "inst-reverify",
	}
	reg1, err := Register(sock, req, 2*time.Second)
	if err != nil {
		t.Fatalf("1 件目の登録: %v", err)
	}
	defer reg1.Close()
	if sess, _ := s.reg.get("r1"); sess.VersionStatus != VersionMatch {
		t.Fatalf("初回の VersionStatus = %q", sess.VersionStatus)
	}

	req.Version = ProtocolVersion + 1
	reg2, err := Register(sock, req, 2*time.Second)
	if err != nil {
		t.Fatalf("再接続の登録: %v", err)
	}
	defer reg2.Close()
	sess, _ := s.reg.get("r1")
	if sess.VersionStatus != VersionMismatch || sess.RunVersion != ProtocolVersion+1 {
		t.Errorf("再接続後の版の確認結果: status=%q version=%d", sess.VersionStatus, sess.RunVersion)
	}
	if reg2.HubVersionStatus != VersionMatch {
		t.Errorf("run 側の HubVersionStatus = %q", reg2.HubVersionStatus)
	}
}

// TestRegisterToOldHub は版を申告しない古い hub へ新しい run が dial 登録する
// 互換経路を確かめる。run は不明として吸収し、登録自体は成功する。
func TestRegisterToOldHub(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "hub.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan registerMsg, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		var m registerMsg
		if err := json.NewDecoder(c).Decode(&m); err != nil {
			return
		}
		got <- m
		// 古い hub は version も instance も知らず、version を返さない。
		_ = json.NewEncoder(c).Encode(map[string]string{
			"type": "registered", "url": "http://127.0.0.1:9999/s/old",
		})
		// run が閉じるまで接続を保持する。
		var buf [1]byte
		_, _ = c.Read(buf[:])
	}()

	reg, err := Register(sock, Request{
		ID: "r-oldhub", Name: "repo", Repo: "/repo", Agent: "opencode",
		Session: "quagent-r-oldhub", Console: "/tmp/console.sock",
		Version: ProtocolVersion, Instance: "inst-oldhub",
	}, 2*time.Second)
	if err != nil {
		t.Fatalf("古い hub への登録が失敗した: %v", err)
	}
	defer reg.Close()
	if reg.URL() != "http://127.0.0.1:9999/s/old" {
		t.Errorf("URL = %q", reg.URL())
	}
	if reg.HubVersion != 0 || reg.HubVersionStatus != VersionUnknown {
		t.Errorf("古い hub の版の扱い: version=%d status=%q", reg.HubVersion, reg.HubVersionStatus)
	}
	select {
	case m := <-got:
		if m.Version != ProtocolVersion {
			t.Errorf("run が申告した版 = %d, want %d", m.Version, ProtocolVersion)
		}
		if m.Instance != "inst-oldhub" {
			t.Errorf("run が申告した Instance = %q", m.Instance)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("古い hub が register を受け取れなかった")
	}
}

// TestSessionInfoIncludesVersion は /api/session に相手の版と確認結果が出ることを
// 確かめる。
func TestSessionInfoIncludesVersion(t *testing.T) {
	s := newTestServer()
	sess, err := newSession("r1", "name", "/repo", "opencode", "quagent-r1", "/tmp/c.sock")
	if err != nil {
		t.Fatal(err)
	}
	sess.RunVersion = ProtocolVersion + 1
	sess.VersionStatus = VersionMismatch
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	tok, ok := sess.Exchange(sess.secret)
	if !ok {
		t.Fatal("シークレットを交換できない")
	}
	req := httptest.NewRequest(http.MethodGet, "/api/session", nil)
	req.AddCookie(&http.Cookie{Name: cookieName, Value: tok})
	rec := httptest.NewRecorder()
	s.handleSessionInfo(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/session = %d: %s", rec.Code, rec.Body.String())
	}
	var info map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if info["id"] != "r1" {
		t.Errorf("id = %q", info["id"])
	}
	if info["version_status"] != VersionMismatch {
		t.Errorf("version_status = %q, want %q", info["version_status"], VersionMismatch)
	}
	if info["run_version"] != "2" {
		t.Errorf("run_version = %q, want 2", info["run_version"])
	}
	if info["hub_version"] != "1" {
		t.Errorf("hub_version = %q, want 1", info["hub_version"])
	}
}

func TestValidRunSocketPath(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := paths.RunsDir()
	ok := paths.RunSocket(filepath.Join(root, "20260101-000000-1"))
	if !validRunSocketPath(ok) {
		t.Errorf("正しいパスを拒否した: %s", ok)
	}
	for _, p := range []string{
		"",
		"/tmp/run.sock",
		"/etc/passwd",
		filepath.Join(root, "x", "console.sock"),
		filepath.Join(root, "x", "y", "run.sock"),
		filepath.Join(root, "..", "run.sock"),
	} {
		if validRunSocketPath(p) {
			t.Errorf("不正なパスを通した: %q", p)
		}
	}
}

// TestDiscoverConnLogsDialFailureOnce は run.sock が残っているのに待ち受けが
// 無い場合、ダイヤル失敗が最初の 1 回だけログに残ることを確かめる。socket が
// 消えて走査されると記録が消え、再び現れたらもう一度ログに残る。
func TestDiscoverConnLogsDialFailureOnce(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var mu sync.Mutex
	var logs []string
	s := New(Config{
		Addr:    "127.0.0.1:0",
		BaseURL: "http://127.0.0.1:9999",
		Logger: func(line string) {
			mu.Lock()
			logs = append(logs, line)
			mu.Unlock()
		},
	})
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, l := range logs {
			if strings.Contains(l, "run の socket へ接続できない") {
				n++
			}
		}
		return n
	}

	work := filepath.Join(paths.RunsDir(), "run-dead")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := paths.RunSocket(work)
	deadSocket := func() {
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		// Close でファイルまで消えないようにしてから閉じ、待ち受けの無い
		// socket ファイルだけを残す (シグナル死した run の状態)。
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		_ = ln.Close()
	}
	deadSocket()

	s.discoverConn(sock)
	s.discoverConn(sock)
	if got := count(); got != 1 {
		t.Fatalf("ダイヤル失敗のログは 1 回だけのはずが %d 回", got)
	}

	if err := os.Remove(sock); err != nil {
		t.Fatal(err)
	}
	s.scanRuns()
	deadSocket()
	s.discoverConn(sock)
	if got := count(); got != 2 {
		t.Fatalf("socket の再出現後はもう 1 回ログに残るはずが合計 %d 回", got)
	}
}
