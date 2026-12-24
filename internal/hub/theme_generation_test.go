package hub

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nananek/quagent/internal/theme"
)

// TestGeneratedThemeAssetsMatchPalette は生成器を一時ディレクトリへ再実行し、
// リポジトリ内の生成資産とバイト単位で一致することを確認する。生成忘れと手編集の
// 検出用 (ずれたら go generate ./internal/hub を実行する)。
func TestGeneratedThemeAssetsMatchPalette(t *testing.T) {
	dir := t.TempDir()
	if err := theme.WriteAssets(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{theme.GeneratedCSSName, theme.GeneratedJSName} {
		generated, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		committed, err := assetsFS.ReadFile("assets/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if string(generated) != string(committed) {
			t.Errorf("assets/%s が生成器の出力と一致しない (go generate ./internal/hub を再実行すること)", name)
		}
	}
}

// TestGeneratedThemeAssetsServed は生成資産が既存の /assets/ 配信経路で
// 正しい Content-Type と本文で届くことを確認する。
func TestGeneratedThemeAssetsServed(t *testing.T) {
	s := newTestServer()
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	for _, tc := range []struct {
		path, ctype, asset string
	}{
		{"/assets/theme.css", "text/css", "assets/theme.css"},
		{"/assets/theme-data.js", "javascript", "assets/theme-data.js"},
	} {
		resp, err := http.Get(ts.URL + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s -> %d", tc.path, resp.StatusCode)
			continue
		}
		if got := resp.Header.Get("Content-Type"); !strings.Contains(got, tc.ctype) {
			t.Errorf("%s Content-Type = %q, want %s", tc.path, got, tc.ctype)
		}
		if string(body) != readAsset(t, tc.asset) {
			t.Errorf("%s の本文が同梱資産 %s と一致しない", tc.path, tc.asset)
		}
	}
}
