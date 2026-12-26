package hub

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/paths"
)

func newTestServer() *Server {
	return New(Config{Addr: "127.0.0.1:0", BaseURL: "http://127.0.0.1:9999", Logger: func(string) {}})
}

// testConsolePath は run の作業ディレクトリ配下に console.sock のパスを作る。
func testConsolePath(t *testing.T, name string) string {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := filepath.Join(paths.RunsDir(), name, "console.sock")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRegisterRoundTrip(t *testing.T) {
	console := testConsolePath(t, "r1")
	themeFile := filepath.Join(filepath.Dir(console), "theme")
	sock := filepath.Join(t.TempDir(), "hub.sock")
	s := newTestServer()
	ln, err := s.listenRegister(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	reg, err := Register(sock, Request{
		ID: "r1", Name: "repo", Repo: "/repo", Agent: "opencode",
		Session: "quagent-r1", Console: console, ThemeFile: themeFile,
	}, 2*time.Second)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess, ok := s.reg.get("r1")
	if !ok {
		t.Fatal("登録されていない")
	}
	if !strings.HasPrefix(reg.URL(), "http://127.0.0.1:9999/s/") {
		t.Errorf("URL: %q", reg.URL())
	}
	if reg.URL() != sess.URL("http://127.0.0.1:9999") {
		t.Errorf("URL が一致しない: %q", reg.URL())
	}
	if sess.Tmux != "quagent-r1" || sess.Console != console || sess.ThemeFile != themeFile {
		t.Errorf("メタデータ: %+v", sess)
	}
	// hub がテーマファイルへブラウザの配色を書ける。
	if err := sess.SetTheme("dark"); err != nil {
		t.Fatalf("SetTheme: %v", err)
	}
	if b, err := os.ReadFile(themeFile); err != nil || strings.TrimSpace(string(b)) != "dark" {
		t.Errorf("theme = %q (%v), want dark", b, err)
	}

	// 接続を切ると登録が解除される。
	if err := reg.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := s.reg.get("r1"); !ok {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("切断後も登録が残っている")
}

// TestRegisterRemoteLogin は remote login の申告がセッションへ伝わることと、
// 旧 run の agent=remote を agent=none + remote login として吸収することを確かめる。
func TestRegisterRemoteLogin(t *testing.T) {
	console := testConsolePath(t, "r1")
	sock := filepath.Join(t.TempDir(), "hub.sock")
	s := newTestServer()
	ln, err := s.listenRegister(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	reg, err := Register(sock, Request{
		ID: "r1", Name: "repo", Repo: "/repo", Agent: "none", Remote: true,
		Session: "quagent-r1", Console: console,
	}, 2*time.Second)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	defer reg.Close()
	sess, ok := s.reg.get("r1")
	if !ok {
		t.Fatal("登録されていない")
	}
	if sess.Agent != "none" || !sess.Remote {
		t.Errorf("agent=%q remote=%v, want none + remote login", sess.Agent, sess.Remote)
	}
	if got := sessionDetailInfo(sess)["remote_login"]; got != "true" {
		t.Errorf("remote_login = %q, want true", got)
	}

	// 旧 run (agent=remote、remote の申告なし) は none + remote login に読み替える。
	reg2, err := Register(sock, Request{
		ID: "r2", Name: "repo", Repo: "/repo", Agent: "remote",
		Session: "quagent-r2", Console: console,
	}, 2*time.Second)
	if err != nil {
		t.Fatalf("Register (旧 run): %v", err)
	}
	defer reg2.Close()
	sess2, ok := s.reg.get("r2")
	if !ok {
		t.Fatal("旧 run が登録されていない")
	}
	if sess2.Agent != "none" || !sess2.Remote {
		t.Errorf("旧 run: agent=%q remote=%v, want none + remote login", sess2.Agent, sess2.Remote)
	}
}

// TestRegisterDuplicateIDRejected は同じ ID の 2 件目を拒否し、1 件目が切れた
// あとには登録できることを確かめる。
func TestRegisterDuplicateIDRejected(t *testing.T) {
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
	}
	reg1, err := Register(sock, req, 2*time.Second)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if _, err := Register(sock, req, 2*time.Second); err == nil {
		t.Fatal("同じ ID の 2 件目を登録できてしまう")
	}
	if _, ok := s.reg.get("r1"); !ok {
		t.Error("拒否したときに 1 件目まで消えている")
	}

	if err := reg1.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := s.reg.get("r1"); !ok {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	reg2, err := Register(sock, req, 2*time.Second)
	if err != nil {
		t.Fatalf("1 件目を切ったあとの登録: %v", err)
	}
	defer reg2.Close()
}

// TestRegisterReissue は登録中の接続で URL を再発行できることを確かめる。
func TestRegisterReissue(t *testing.T) {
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
		Session: "quagent-r1", Console: console,
	}, 2*time.Second)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	defer reg.Close()

	oldURL := reg.URL()
	oldSecret := oldURL[strings.LastIndex(oldURL, "/s/")+len("/s/"):]

	newURL, err := reg.Reissue()
	if err != nil {
		t.Fatalf("Reissue: %v", err)
	}
	if newURL == oldURL {
		t.Fatal("再発行しても URL が変わっていない")
	}
	if reg.URL() != newURL {
		t.Errorf("Registration.URL() = %q, want %q", reg.URL(), newURL)
	}
	if s.reg.bySecret(oldSecret) != nil {
		t.Error("古いシークレットでセッションを引けてしまう")
	}
	newSecret := newURL[strings.LastIndex(newURL, "/s/")+len("/s/"):]
	sess, ok := s.reg.get("r1")
	if !ok {
		t.Fatal("セッションが登録されていない")
	}
	if got := s.reg.bySecret(newSecret); got != sess {
		t.Error("新しいシークレットで同じセッションを引けない")
	}

	// 再発行しても登録は生きている (接続を切ると解除される)。
	if err := reg.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := s.reg.get("r1"); !ok {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("切断後も登録が残っている")
}

func TestRegisterRejectsInvalid(t *testing.T) {
	console := testConsolePath(t, "r")
	sock := filepath.Join(t.TempDir(), "hub.sock")
	s := newTestServer()
	ln, err := s.listenRegister(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	cases := map[string]Request{
		"ID が空":         {ID: "", Session: "quagent-x", Console: console},
		"セッションが空":       {ID: "x", Session: "", Console: console},
		"セッション名が不正":     {ID: "x", Session: "evil; rm -rf /", Console: console},
		"console が別パス":  {ID: "x", Session: "quagent-x", Console: "/tmp/other.sock"},
		"console が外を指す": {ID: "x", Session: "quagent-x", Console: "/etc/passwd"},
		"console が空":    {ID: "x", Session: "quagent-x", Console: ""},
	}
	for name, req := range cases {
		if _, err := Register(sock, req, time.Second); err == nil {
			t.Errorf("%s: 登録できてしまう", name)
		}
	}
}

func TestRegisterLimit(t *testing.T) {
	console := testConsolePath(t, "limit")
	sock := filepath.Join(t.TempDir(), "hub.sock")
	s := newTestServer()
	s.reg = newRegistry(1) // テスト用に上限を 1 にする
	ln, err := s.listenRegister(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	first, err := Register(sock, Request{ID: "a", Session: "quagent-a", Console: console}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if _, err := Register(sock, Request{ID: "b", Session: "quagent-b", Console: console}, time.Second); err == nil {
		t.Error("上限を超えて登録できてしまう")
	}
}

func TestValidConsolePath(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := paths.RunsDir()
	ok := filepath.Join(root, "20260101-000000-1", "console.sock")
	if !validConsolePath(ok) {
		t.Errorf("正しいパスを拒否した: %s", ok)
	}
	for _, p := range []string{
		"",
		"/tmp/console.sock",
		"/etc/passwd",
		root,
		filepath.Join(root, "..", "console.sock"),
		filepath.Join(root, "x", "other.sock"),
	} {
		if validConsolePath(p) {
			t.Errorf("不正なパスを通した: %q", p)
		}
	}
}

func TestValidThemeFile(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := paths.RunsDir()
	// 未指定は許す (run が配色を判定できていれば不要)。
	if !validThemeFile("") {
		t.Error("空のパスを拒否した")
	}
	ok := filepath.Join(root, "20260101-000000-1", "theme")
	if !validThemeFile(ok) {
		t.Errorf("正しいパスを拒否した: %s", ok)
	}
	for _, p := range []string{
		"/tmp/theme",
		"/etc/passwd",
		root,
		filepath.Join(root, "..", "theme"),
		filepath.Join(root, "x", "other"),
		filepath.Join(root, "x", "console.sock"),
	} {
		if validThemeFile(p) {
			t.Errorf("不正なパスを通した: %q", p)
		}
	}
}

func TestValidSessionName(t *testing.T) {
	for _, ok := range []string{"quagent-20260101-000000-1", "quagent-x"} {
		if !validSessionName(ok) {
			t.Errorf("正しい名前を拒否した: %s", ok)
		}
	}
	for _, ng := range []string{"", "quagent-", "other-x", "quagent-a; rm -rf /", "quagent-a b"} {
		if validSessionName(ng) {
			t.Errorf("不正な名前を通した: %q", ng)
		}
	}
}

func TestCleanMeta(t *testing.T) {
	if got := cleanMeta("a\x1b[2Jb\nc", 100); got != "a[2Jb c" {
		t.Errorf("control chars: %q", got)
	}
	if got := cleanMeta("abcdef", 3); got != "abc…" {
		t.Errorf("truncate: %q", got)
	}
}

// TestRegisterFilesSocket は files.sock のパスが登録時に検証され、セッションへ
// 伝わることと、run の作業ディレクトリ外のパスを拒否することを確かめる。
func TestRegisterFilesSocket(t *testing.T) {
	console := testConsolePath(t, "r1")
	filesSock := filepath.Join(filepath.Dir(console), paths.FilesSocketName)
	sock := filepath.Join(t.TempDir(), "hub.sock")
	s := newTestServer()
	ln, err := s.listenRegister(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	reg, err := Register(sock, Request{
		ID: "r1", Name: "repo", Repo: "/repo", Agent: "opencode",
		Session: "quagent-r1", Console: console, Files: filesSock,
	}, 2*time.Second)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	defer reg.Close()
	sess, ok := s.reg.get("r1")
	if !ok {
		t.Fatal("登録されていない")
	}
	if sess.Files != filesSock {
		t.Errorf("Files = %q, want %q", sess.Files, filesSock)
	}

	// run の作業ディレクトリ外を指す files.sock は拒否される。
	for _, bad := range []string{"/tmp/files.sock", filepath.Join(filepath.Dir(console), "other.sock")} {
		if _, err := Register(sock, Request{
			ID: "r2", Name: "repo", Repo: "/repo", Agent: "opencode",
			Session: "quagent-r2", Console: console, Files: bad,
		}, 2*time.Second); err == nil {
			t.Errorf("Files=%q の登録が拒否されない", bad)
		}
	}
	if _, ok := s.reg.get("r2"); ok {
		t.Error("拒否した登録がセッションに残っている")
	}
}
