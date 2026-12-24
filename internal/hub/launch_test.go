package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/config"
)

// fakeLaunchProcess はテスト用の子プロセス起動関数。出力と終了をテスト側で制御する。
type fakeLaunchProcess struct {
	calls    atomic.Int32
	lastOpts launchOptions
	out      io.ReadCloser
	waitErr  error
	waitCh   chan struct{} // nil でなければ wait はこのチャネルが閉じるまで待つ
}

func (f *fakeLaunchProcess) start(launchID string, opts launchOptions) (io.ReadCloser, func() error, error) {
	f.calls.Add(1)
	f.lastOpts = opts
	out := f.out
	if out == nil {
		out = io.NopCloser(strings.NewReader(""))
	}
	wait := func() error {
		if f.waitCh != nil {
			<-f.waitCh
		}
		return f.waitErr
	}
	return out, wait, nil
}

func newLaunchTestServer(t *testing.T, fake *fakeLaunchProcess, allowed []string) *Server {
	t.Helper()
	s := newPasskeyTestServer(t)
	s.cfg.RemoteRepos = &config.RemoteReposPolicy{AllowedHosts: allowed}
	if fake != nil {
		s.cfg.LaunchProcess = fake.start
	}
	return s
}

func operatorClient(t *testing.T, ts *httptest.Server) *http.Client {
	t.Helper()
	c := newJarClient(t)
	resp, body := loginWithPassword(t, c, ts.URL, testOperatorUsername, testOperatorPassword)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, body)
	}
	return c
}

func postLaunch(t *testing.T, c *http.Client, base, body string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	return postJSON(t, c, base+"/api/launch", []byte(body), headers)
}

// TestLaunchUnauthorized は未認証と Origin 不一致では起動しないことを確かめる。
func TestLaunchUnauthorized(t *testing.T) {
	fake := &fakeLaunchProcess{}
	s := newLaunchTestServer(t, fake, []string{"github.com"})
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	// 未認証は 401。
	resp, _ := postLaunch(t, newJarClient(t), ts.URL, `{"urls":["https://github.com/org/repo.git"]}`, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("未認証 = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()

	// 運用者でも Origin が基点と一致しなければ拒否する。
	oc := operatorClient(t, ts)
	resp, _ = postLaunch(t, oc, ts.URL, `{"urls":["https://github.com/org/repo.git"]}`,
		map[string]string{"Origin": "http://evil.example.com"})
	if resp.StatusCode == http.StatusAccepted {
		t.Errorf("Origin 不一致が受理された: %d", resp.StatusCode)
	}
	resp.Body.Close()
	if got := fake.calls.Load(); got != 0 {
		t.Errorf("起動関数が %d 回呼ばれた", got)
	}
}

// TestLaunchValidation は許可ホスト外と資格情報入り URL を起動前に弾くことを確かめる。
func TestLaunchValidation(t *testing.T) {
	fake := &fakeLaunchProcess{}
	s := newLaunchTestServer(t, fake, []string{"github.com"})
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	oc := operatorClient(t, ts)

	cases := map[string]string{
		"許可ホスト外":            `{"urls":["https://gitlab.com/org/repo.git"]}`,
		"接頭辞の誤認":            `{"urls":["https://github.com.evil.com/org/repo.git"]}`,
		"資格情報入り":            `{"urls":["https://user:pass@github.com/org/repo.git"]}`,
		"sshパスワード入り":        `{"urls":["ssh://git:secret@github.com/org/repo.git"]}`,
		"空":                 `{"urls":[]}`,
		"件数超過":              `{"urls":["https://github.com/a/1","https://github.com/a/2","https://github.com/a/3","https://github.com/a/4","https://github.com/a/5","https://github.com/a/6","https://github.com/a/7","https://github.com/a/8","https://github.com/a/9"]}`,
		"ダッシュ始まり":           `{"urls":["-https://github.com/org/repo.git"]}`,
		"未知のフィールド":          `{"urls":["https://github.com/org/repo.git"],"bogus":1}`,
		"agent の remote 廃止": `{"urls":["https://github.com/org/repo.git"],"agent":"remote"}`,
		"none で remote なし":  `{"urls":["https://github.com/org/repo.git"],"agent":"none"}`,
	}
	for name, body := range cases {
		resp, b := postLaunch(t, oc, ts.URL, body, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400: %s", name, resp.StatusCode, b)
		}
		resp.Body.Close()
	}
	if got := fake.calls.Load(); got != 0 {
		t.Errorf("起動関数が %d 回呼ばれた", got)
	}

	// allowed_hosts が空なら許可ホスト内の形でも拒否する。
	fake2 := &fakeLaunchProcess{}
	s2 := newLaunchTestServer(t, fake2, nil)
	ts2 := httptest.NewServer(s2.routes())
	defer ts2.Close()
	oc2 := operatorClient(t, ts2)
	resp, _ := postLaunch(t, oc2, ts2.URL, `{"urls":["https://github.com/org/repo.git"]}`, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("allowed_hosts 空 = %d, want 400", resp.StatusCode)
	}
	resp.Body.Close()
	if got := fake2.calls.Load(); got != 0 {
		t.Errorf("起動関数が %d 回呼ばれた", got)
	}
}

// TestLaunchSuccessAndRegistration は正常系で起動ログが付き、登録と紐付いて
// running になり、子の終了後も失敗化しないことを確かめる。
func TestLaunchSuccessAndRegistration(t *testing.T) {
	pr, pw := io.Pipe()
	fake := &fakeLaunchProcess{out: pr, waitCh: make(chan struct{})}
	s := newLaunchTestServer(t, fake, []string{"github.com"})
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	oc := operatorClient(t, ts)

	resp, body := postLaunch(t, oc, ts.URL, `{"urls":["https://github.com/org/repo.git"],"agent":"opencode"}`, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("launch = %d: %s", resp.StatusCode, body)
	}
	resp.Body.Close()
	var lr launchResponse
	if err := json.Unmarshal(body, &lr); err != nil || lr.ID == "" {
		t.Fatalf("応答が不正: %v: %s", err, body)
	}
	if !strings.HasPrefix(lr.ID, "launch-") || lr.State != StartupStateStarting {
		t.Errorf("応答: %+v", lr)
	}

	// 子の出力を起動ログへ流す。
	if _, err := pw.Write([]byte("起動中です\n")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		info := s.startupInfo(lr.ID)
		if strings.Contains(info.Log, "起動中です") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("起動ログに子の出力が載らない: %+v", info)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// セッションを登録し、launch と紐付ける (handleRegister が行う処理)。
	sess := mustTestSession(t, "r-launch", "repo", "/repo/org", "opencode")
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	s.noteLaunchRegistration(lr.ID, sess.ID)
	s.FinishStartupLog(sess.ID)

	for _, id := range []string{lr.ID, sess.ID} {
		info := s.startupInfo(id)
		if info.State != StartupStateRunning {
			t.Errorf("startupInfo(%q).State = %q, want running", id, info.State)
		}
		if !info.SessionExists || info.SessionURL != "/sessions/"+sess.ID {
			t.Errorf("startupInfo(%q) のセッション情報: %+v", id, info)
		}
		if !strings.Contains(info.Log, "起動中です") {
			t.Errorf("startupInfo(%q) にログが無い: %+v", id, info)
		}
	}

	// 登録後に子が終わっても失敗化しない。
	_ = pw.Close()
	close(fake.waitCh)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if s.startupInfo(sess.ID).State != StartupStateRunning {
			t.Fatalf("登録後の子終了で状態が変わった: %+v", s.startupInfo(sess.ID))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestLaunchChildDiesBeforeRegistration は子が登録前に死んだら失敗として
// ログが残ることを確かめる。
func TestLaunchChildDiesBeforeRegistration(t *testing.T) {
	fake := &fakeLaunchProcess{
		out:     io.NopCloser(strings.NewReader("だめでした\n")),
		waitErr: errors.New("exit status 3"),
	}
	s := newLaunchTestServer(t, fake, []string{"github.com"})
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	oc := operatorClient(t, ts)

	resp, body := postLaunch(t, oc, ts.URL, `{"urls":["https://github.com/org/repo.git"]}`, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("launch = %d: %s", resp.StatusCode, body)
	}
	resp.Body.Close()
	var lr launchResponse
	if err := json.Unmarshal(body, &lr); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		info := s.startupInfo(lr.ID)
		if info.State == StartupStateFailed {
			if !strings.Contains(info.Log, "だめでした") {
				t.Errorf("失敗時にログが残っていない: %+v", info)
			}
			if info.Error == "" {
				t.Errorf("失敗理由が空: %+v", info)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("failed にならない: %+v", info)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestLaunchOldRunUnaffected は launch ID の無い古い run の扱いが従来どおりで、
// 未知の launch ID の紐付けが何も壊さないことを確かめる。
func TestLaunchOldRunUnaffected(t *testing.T) {
	s := newLaunchTestServer(t, &fakeLaunchProcess{}, []string{"github.com"})
	sess := mustTestSession(t, "r-old", "repo", "/repo/old", "opencode")
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	s.noteLaunchRegistration("", sess.ID)
	s.noteLaunchRegistration("launch-unknown", sess.ID)
	info := s.startupInfo(sess.ID)
	if info.State != StartupStateUnavailable {
		t.Errorf("古い run の State = %q, want unavailable", info.State)
	}
	if !info.SessionExists {
		t.Errorf("古い run のセッションが見えない: %+v", info)
	}
}

// TestLaunchPassesOptions は拡張した起動選択肢が子プロセス起動関数へ渡り、
// 不正な値は 400 で弾かれること、フォーム材料の API が許可ホストと既定 URL を
// 返すことを確かめる。
func TestLaunchPassesOptions(t *testing.T) {
	fake := &fakeLaunchProcess{}
	s := newLaunchTestServer(t, fake, []string{"github.com"})
	s.cfg.RemoteRepos.URLs = []string{"https://github.com/nananek/quagent"}
	s.cfg.ExternalTools = []config.ExternalTool{{Name: "github", Enabled: true}, {Name: "docs", Enabled: false}}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	c := operatorClient(t, ts)

	resp, body := postLaunch(t, c, ts.URL, `{"urls":["https://github.com/nananek/quagent"],"agent":"claude","image":"arch","theme":"light","cpus":8,"mem_mib":16384,"tools":"all","allow":["example.com"],"local_head":true,"pr_approval_off":true}`, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("起動 = %d: %s", resp.StatusCode, body)
	}
	got := fake.lastOpts
	if got.CPUs != 8 || got.MemMiB != 16384 || got.Tools != "all" || !got.LocalHead || !got.PRApprovalOff || len(got.Allow) != 1 || got.Allow[0] != "example.com" || got.Agent != "claude" || got.Image != "arch" || got.Theme != "light" {
		t.Fatalf("選択肢が渡っていない: %+v", got)
	}
	if got.Remote {
		t.Fatalf("remote を指定していないのに有効になっている: %+v", got)
	}

	// agent=none は remote login と組み合わせれば起動でき、両方が子へ渡る。
	resp, body = postLaunch(t, c, ts.URL, `{"urls":["https://github.com/nananek/quagent"],"agent":"none","remote":true}`, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("none + remote の起動 = %d: %s", resp.StatusCode, body)
	}
	if got = fake.lastOpts; got.Agent != "none" || !got.Remote {
		t.Fatalf("none + remote が渡っていない: %+v", got)
	}

	// 中継と remote login の両方オンも起動できる。
	resp, body = postLaunch(t, c, ts.URL, `{"urls":["https://github.com/nananek/quagent"],"agent":"claude","remote":true}`, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("claude + remote の起動 = %d: %s", resp.StatusCode, body)
	}
	if got = fake.lastOpts; got.Agent != "claude" || !got.Remote {
		t.Fatalf("claude + remote が渡っていない: %+v", got)
	}

	for _, bad := range []string{
		`{"urls":["https://github.com/a/b"],"cpus":100}`,
		`{"urls":["https://github.com/a/b"],"mem_mib":100}`,
		`{"urls":["https://github.com/a/b"],"tools":"bad name!"}`,
		`{"urls":["https://github.com/a/b"],"allow":["https://example.com"]}`,
		`{"urls":["https://github.com/a/b"],"image":"bad name!"}`,
		`{"urls":["https://github.com/a/b"],"theme":"rainbow"}`,
	} {
		resp, body := postLaunch(t, c, ts.URL, bad, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("不正な選択肢 %s = %d: %s", bad, resp.StatusCode, body)
		}
	}

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/launch/options", nil)
	resp2, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("options = %d", resp2.StatusCode)
	}
	var opts struct {
		AllowedHosts []string `json:"allowed_hosts"`
		DefaultURLs  []string `json:"default_urls"`
		Tools        []struct {
			Name    string `json:"name"`
			Enabled bool   `json:"enabled"`
		} `json:"tools"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&opts); err != nil {
		t.Fatal(err)
	}
	if len(opts.AllowedHosts) != 1 || opts.AllowedHosts[0] != "github.com" ||
		len(opts.DefaultURLs) != 1 || opts.DefaultURLs[0] != "https://github.com/nananek/quagent" {
		t.Fatalf("options の中身が違う: %+v", opts)
	}
	if len(opts.Tools) != 2 || opts.Tools[0].Name != "github" || !opts.Tools[0].Enabled ||
		opts.Tools[1].Name != "docs" || opts.Tools[1].Enabled {
		t.Fatalf("options のツールが違う: %+v", opts.Tools)
	}
}

// TestLaunchValidationToolSelection は Web の起動 API でも with_tools /
// without_tools を MCP と同じ規則で弾くことを確かめる。
func TestLaunchValidationToolSelection(t *testing.T) {
	fake := &fakeLaunchProcess{}
	s := newLaunchTestServer(t, fake, []string{"github.com"})
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	oc := operatorClient(t, ts)

	many := make([]string, 33)
	for i := range many {
		many[i] = "tool"
	}
	manyBody, _ := json.Marshal(map[string]any{
		"urls": []string{"https://github.com/org/repo.git"}, "with_tools": many,
	})

	cases := map[string]string{
		"tools と with_tools の同時指定":    `{"urls":["https://github.com/org/repo.git"],"tools":"all","with_tools":["docs"]}`,
		"tools と without_tools の同時指定": `{"urls":["https://github.com/org/repo.git"],"tools":"all","without_tools":["docs"]}`,
		"with_tools の名前が不正":           `{"urls":["https://github.com/org/repo.git"],"with_tools":["bad name"]}`,
		"without_tools の名前が不正":        `{"urls":["https://github.com/org/repo.git"],"without_tools":["bad name"]}`,
		"with_tools の件数超過":            string(manyBody),
	}
	for name, body := range cases {
		resp, b := postLaunch(t, oc, ts.URL, body, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400: %s", name, resp.StatusCode, b)
		}
		resp.Body.Close()
	}
	if got := fake.calls.Load(); got != 0 {
		t.Errorf("起動関数が %d 回呼ばれた", got)
	}

	// 正常な with_tools は受理され、起動側へ渡る。
	resp, b := postLaunch(t, oc, ts.URL, `{"urls":["https://github.com/org/repo.git"],"with_tools":["docs"]}`, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Errorf("正常な with_tools = %d, want 202: %s", resp.StatusCode, b)
	}
	resp.Body.Close()
	if got := fake.calls.Load(); got != 1 {
		t.Errorf("起動関数が %d 回呼ばれた, want 1", got)
	}
	if len(fake.lastOpts.WithTools) != 1 || fake.lastOpts.WithTools[0] != "docs" {
		t.Errorf("with_tools が起動側へ渡っていない: %v", fake.lastOpts.WithTools)
	}
}

// TestLaunchValidationBranch は Web の起動 API でも branch を MCP と同じ
// 規則で弾くことを確かめる。
func TestLaunchValidationBranch(t *testing.T) {
	fake := &fakeLaunchProcess{}
	s := newLaunchTestServer(t, fake, []string{"github.com"})
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	oc := operatorClient(t, ts)

	cases := map[string]string{
		"ダッシュ始まり":  `{"urls":["https://github.com/org/repo.git"],"branch":"-x"}`,
		"ドット2つ":    `{"urls":["https://github.com/org/repo.git"],"branch":"a..b"}`,
		"空白入り":     `{"urls":["https://github.com/org/repo.git"],"branch":"bad branch"}`,
		"スラッシュ2つ":  `{"urls":["https://github.com/org/repo.git"],"branch":"a//b"}`,
		"lock 終わり": `{"urls":["https://github.com/org/repo.git"],"branch":"x.lock"}`,
		"ドット始まり":   `{"urls":["https://github.com/org/repo.git"],"branch":".x"}`,
	}
	for name, body := range cases {
		resp, b := postLaunch(t, oc, ts.URL, body, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400: %s", name, resp.StatusCode, b)
		}
		resp.Body.Close()
	}
	if got := fake.calls.Load(); got != 0 {
		t.Errorf("起動関数が %d 回呼ばれた", got)
	}

	resp, b := postLaunch(t, oc, ts.URL, `{"urls":["https://github.com/org/repo.git"],"branch":"feat/x"}`, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Errorf("正常な branch = %d, want 202: %s", resp.StatusCode, b)
	}
	resp.Body.Close()
	if got := fake.calls.Load(); got != 1 {
		t.Errorf("起動関数が %d 回呼ばれた, want 1", got)
	}
	if fake.lastOpts.Branch != "feat/x" {
		t.Errorf("branch が起動側へ渡っていない: %q", fake.lastOpts.Branch)
	}
}

// TestLaunchProcessArgsTheme は Hub から起動した run にブラウザの配色を
// --term-theme で渡し、TUI 起動の既定 (auto) には付けないことを確かめる。
func TestLaunchProcessArgsTheme(t *testing.T) {
	args := launchProcessArgs(launchOptions{
		URLs: []string{"https://github.com/org/repo"}, Agent: "opencode", Theme: "light",
	})
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--term-theme light") {
		t.Errorf("--term-theme が無い: %v", args)
	}
	if args[len(args)-1] != "--hub" {
		t.Errorf("末尾が --hub でない: %v", args)
	}
	without := launchProcessArgs(launchOptions{URLs: []string{"https://github.com/org/repo"}})
	if strings.Contains(strings.Join(without, " "), "--term-theme") {
		t.Errorf("未指定なのに --term-theme が付く: %v", without)
	}
}

// TestLaunchCapacityLimit は登録待ちの上限に達しているとき 429 と決められた
// 文言を返し、子プロセスを起動しないことを確かめる。
func TestLaunchCapacityLimit(t *testing.T) {
	fake := &fakeLaunchProcess{}
	s := newLaunchTestServer(t, fake, []string{"github.com"})
	for i := 0; i < maxPendingLaunches; i++ {
		if !s.reserveLaunch(fmt.Sprintf("launch-pending-%d", i)) {
			t.Fatalf("上限前の予約 %d 件目が通らない", i+1)
		}
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	oc := operatorClient(t, ts)

	resp, body := postLaunch(t, oc, ts.URL, `{"urls":["https://github.com/org/repo.git"]}`, nil)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("上限超過の起動 = %d, want 429: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "同時に起動できる件数の上限に達している") {
		t.Errorf("上限超過の文言 = %q, want 同時に起動できる件数の上限に達している", body)
	}
	if got := fake.calls.Load(); got != 0 {
		t.Errorf("上限超過なのに起動が呼ばれた: %d 回", got)
	}
}

// TestLaunchSpawnFailure は子プロセスを起動できないとき 502 と決められた
// 文言を返すことを確かめる。
func TestLaunchSpawnFailure(t *testing.T) {
	fake := &fakeLaunchProcess{}
	s := newLaunchTestServer(t, fake, []string{"github.com"})
	s.cfg.LaunchProcess = func(string, launchOptions) (io.ReadCloser, func() error, error) {
		return nil, nil, errors.New("boom")
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	oc := operatorClient(t, ts)

	resp, body := postLaunch(t, oc, ts.URL, `{"urls":["https://github.com/org/repo.git"]}`, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("起動失敗 = %d, want 502: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "子プロセスを起動できない") {
		t.Errorf("起動失敗の文言 = %q, want 子プロセスを起動できない", body)
	}
}
