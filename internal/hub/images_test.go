package hub

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nananek/quagent/internal/image"
	"github.com/nananek/quagent/internal/paths"
)

// newImagesTestServer はイメージの置き場 (XDG_DATA_HOME) と利用者レシピの
// 置き場 (XDG_CONFIG_HOME) を一時ディレクトリにしたテスト用 hub を作る。
func newImagesTestServer(t *testing.T) *Server {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	return newOperatorTestServer(t, testOperatorAuth(t))
}

// writeTestImage は焼いたイメージのふりをしたファイルを置く。
func writeTestImage(t *testing.T, name string, size int) string {
	t.Helper()
	dir := paths.ImagesDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// loginOperator はパスワードでログインしたクライアントを返す。
func loginOperator(t *testing.T, ts *httptest.Server) *http.Client {
	t.Helper()
	rc := newJarClient(t)
	if resp, body := loginWithPassword(t, rc, ts.URL, testOperatorUsername, testOperatorPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, body)
	}
	return rc
}

// getImages は GET /api/images の応答を読む。
func getImages(t *testing.T, c *http.Client, base string) imagesView {
	t.Helper()
	status, body := getBodyStatus(t, c, base+"/api/images")
	if status != http.StatusOK {
		t.Fatalf("GET /api/images = %d: %s", status, body)
	}
	var view imagesView
	if err := json.Unmarshal([]byte(body), &view); err != nil {
		t.Fatalf("一覧の JSON を読めない: %v: %s", err, body)
	}
	return view
}

// TestImagesPageAuthorization は /images が運用者認証を必須にし、未認証と
// ワンタイム URL の端末セッションを拒否することを確かめる。
func TestImagesPageAuthorization(t *testing.T) {
	s := newPasskeyTestServer(t)
	sess := mustTestSession(t, "r1", "repo-one", "/repo/a", "opencode")
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	// 1. 未認証はログイン画面を 401 で返す。
	status, page := getBodyStatus(t, newJarClient(t), ts.URL+"/images")
	if status != http.StatusUnauthorized {
		t.Errorf("未認証の /images = %d, want 401", status)
	}
	if !strings.Contains(page, `id="passkey-login"`) {
		t.Errorf("未認証の /images がログイン画面ではない: %s", page)
	}

	// 2. ワンタイム URL を交換した端末セッションは運用者ではない。
	lc := newJarClient(t)
	resp, err := lc.Get(ts.URL + "/s/" + sess.secret)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	status, page = getBodyStatus(t, lc, ts.URL+"/images")
	if status != http.StatusUnauthorized {
		t.Errorf("端末セッションの /images = %d, want 401", status)
	}
	if strings.Contains(page, `data-screen="images"`) {
		t.Error("端末セッションにイメージ管理画面が返っている")
	}

	// 3. 運用者には管理画面を 200 で返す。
	rc := loginOperator(t, ts)
	status, page = getBodyStatus(t, rc, ts.URL+"/images")
	if status != http.StatusOK {
		t.Fatalf("運用者の /images = %d: %s", status, page)
	}
	for _, want := range []string{
		`data-screen="images"`,
		`<section id="images-panel"`,
		`<h2 id="images-title">イメージ</h2>`,
		`<dialog id="image-remove-dialog"`,
		`/assets/images.js`,
		`href="/images" class="active" aria-current="page"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("運用者の /images に %s が無い", want)
		}
	}

	// 4. GET 以外は 405。
	resp, _ = postJSON(t, rc, ts.URL+"/images", nil, nil)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /images = %d, want 405", resp.StatusCode)
	}
	resp.Body.Close()
}

// TestImagesAPIListAndRemove は一覧に焼いたイメージが出て、古いイメージは
// 削除でき、最新のイメージは削除できないことを確かめる。
func TestImagesAPIListAndRemove(t *testing.T) {
	s := newImagesTestServer(t)
	oldPath := writeTestImage(t, "base-arch-20260101-120000.qcow2", 1024)
	newPath := writeTestImage(t, "base-arch-20260201-120000.qcow2", 2048)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	// 未認証は一覧 API を使えない。
	status, _ := getBodyStatus(t, newJarClient(t), ts.URL+"/api/images")
	if status != http.StatusUnauthorized {
		t.Errorf("未認証の GET /api/images = %d, want 401", status)
	}

	rc := loginOperator(t, ts)
	view := getImages(t, rc, ts.URL)
	var arch *recipeInfo
	for i := range view.Recipes {
		if view.Recipes[i].Name == "arch" {
			arch = &view.Recipes[i]
		}
	}
	if arch == nil {
		t.Fatalf("レシピ arch が一覧に無い: %+v", view.Recipes)
	}
	if len(arch.Images) != 2 {
		t.Fatalf("イメージが %d 件, want 2: %+v", len(arch.Images), arch.Images)
	}
	// 新しい順で、先頭が最新。
	if arch.Images[0].Name != filepath.Base(newPath) || !arch.Images[0].Latest {
		t.Errorf("先頭が最新ではない: %+v", arch.Images[0])
	}
	if arch.Images[1].Name != filepath.Base(oldPath) || arch.Images[1].Latest {
		t.Errorf("2 件目が古い方ではない: %+v", arch.Images[1])
	}
	if arch.Images[0].InUse || arch.Images[1].InUse {
		t.Errorf("使用中のはずがない: %+v", arch.Images)
	}

	remove := func(name string, headers map[string]string) (int, string) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"name": name})
		resp, b := postJSON(t, rc, ts.URL+"/api/images/remove", body, headers)
		defer resp.Body.Close()
		return resp.StatusCode, string(b)
	}

	// Origin が基点と一致しなければ拒否する。
	if status, body := remove(filepath.Base(oldPath), map[string]string{"Origin": "http://evil.example.com"}); status != http.StatusForbidden {
		t.Errorf("Origin 不一致の削除 = %d, want 403: %s", status, body)
	}

	// 最新のイメージは削除できない。
	if status, body := remove(filepath.Base(newPath), nil); status != http.StatusBadRequest {
		t.Errorf("最新の削除 = %d, want 400: %s", status, body)
	}
	if _, err := os.Stat(newPath); err != nil {
		t.Errorf("最新のイメージが消えている: %v", err)
	}

	// 無いイメージは 404。
	if status, body := remove("base-arch-20260301-120000.qcow2", nil); status != http.StatusNotFound {
		t.Errorf("無いイメージの削除 = %d, want 404: %s", status, body)
	}

	// 使用中 (hub が起動した run が使っている) イメージは削除できない。
	s.launches.states["launch-test"] = &launchState{imagePath: oldPath}
	if status, body := remove(filepath.Base(oldPath), nil); status != http.StatusConflict {
		t.Errorf("使用中の削除 = %d, want 409: %s", status, body)
	}
	delete(s.launches.states, "launch-test")

	// 古いイメージは削除できる。
	if status, body := remove(filepath.Base(oldPath), nil); status != http.StatusOK {
		t.Fatalf("古いイメージの削除 = %d, want 200: %s", status, body)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Errorf("古いイメージが残っている: %v", err)
	}
}

// TestImagesBuild は焼き込みの開始・進捗・二重起動の拒否と、実行中の削除の
// 拒否を確かめる。焼き込みの実体は差し替える。
func TestImagesBuild(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	release := make(chan struct{})
	build := func(r image.Recipe, o image.BuildOpts, progress io.Writer) (image.Image, error) {
		fmt.Fprint(progress, "焼いています\n")
		<-release
		return image.Image{Recipe: r.Name, Path: filepath.Join(paths.ImagesDir(), "base-"+r.Name+"-20260301-120000.qcow2")}, nil
	}
	s := New(Config{
		Addr: "127.0.0.1:0", BaseURL: testOrigin,
		Operator: testOperatorAuth(t), Logger: func(string) {},
		ImageBuild: build,
	})
	oldPath := writeTestImage(t, "base-arch-20260101-120000.qcow2", 1024)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	rc := loginOperator(t, ts)

	post := func(path string, payload any) (int, string) {
		t.Helper()
		body, _ := json.Marshal(payload)
		resp, b := postJSON(t, rc, ts.URL+path, body, nil)
		defer resp.Body.Close()
		return resp.StatusCode, string(b)
	}

	// 無いレシピは 400。
	if status, body := post("/api/images/build", map[string]any{"recipe": "no-such"}); status != http.StatusBadRequest {
		t.Errorf("無いレシピの更新 = %d, want 400: %s", status, body)
	}

	// 開始すると 202 で、進捗が一覧に出る。
	if status, body := post("/api/images/build", map[string]any{"recipe": "arch"}); status != http.StatusAccepted {
		t.Fatalf("更新の開始 = %d, want 202: %s", status, body)
	}
	waitRegistered(t, "焼き込みの進捗", func() bool {
		view := getImages(t, rc, ts.URL)
		return view.Build.Running && strings.Contains(view.Build.Log, "焼いています")
	})

	// 実行中の二重起動は 409。
	if status, body := post("/api/images/build", map[string]any{"recipe": "arch"}); status != http.StatusConflict {
		t.Errorf("二重起動 = %d, want 409: %s", status, body)
	}

	// 実行中は削除もできない。
	if status, body := post("/api/images/remove", map[string]any{"name": filepath.Base(oldPath)}); status != http.StatusConflict {
		t.Errorf("実行中の削除 = %d, want 409: %s", status, body)
	}

	// 終わると succeeded になる。
	close(release)
	waitRegistered(t, "焼き込みの完了", func() bool {
		view := getImages(t, rc, ts.URL)
		return view.Build.State == imageBuildSucceeded && !view.Build.Running
	})
}

// TestImagesNavLinks は共通ヘッダのナビゲーションでイメージへのリンクが
// 承認待ちと設定の間にあることを確かめる。
func TestImagesNavLinks(t *testing.T) {
	for _, name := range []string{
		"assets/index.html",
		"assets/sessions.html",
		"assets/session_detail.html",
		"assets/settings.html",
		"assets/approvals.html",
		"assets/startup.html",
		"assets/images.html",
	} {
		html := readAsset(t, name)
		ia := strings.Index(html, `href="/approvals"`)
		ii := strings.Index(html, `href="/images"`)
		is := strings.Index(html, `href="/settings"`)
		if ii < 0 {
			t.Errorf("%s にイメージへのリンクが無い", name)
			continue
		}
		if !(ia >= 0 && ia < ii && ii < is) {
			t.Errorf("%s のナビの順序が違う (承認待ち < イメージ < 設定): approvals=%d images=%d settings=%d", name, ia, ii, is)
		}
		if !strings.Contains(html, ">イメージ</a>") {
			t.Errorf("%s にイメージリンクの文言が無い", name)
		}
	}
	images := readAsset(t, "assets/images.html")
	if !strings.Contains(images, `href="/images" class="active" aria-current="page"`) {
		t.Error("images.html のイメージリンクが現在位置を示していない")
	}
}
