package hub

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nananek/quagent/internal/paths"
	"github.com/nananek/quagent/internal/remote"
)

// TestRemoteHistoryEndpoint は remote login のセッション (agent=none) の
// 画面に端末への導線が無く、SSH コマンド履歴が API から HTML 表示用に
// 返ることを確かめる。
func TestRemoteHistoryEndpoint(t *testing.T) {
	s := newTestServer()
	work := filepath.Join(paths.RunsDir(), "hist-run")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(work)
	log := "1735689600\tls -la\n1735689605\tgit status\n"
	if err := os.WriteFile(filepath.Join(work, remote.HistoryFileName), []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	sess, err := newSession("hist-run", "hist", "/repo/h", "none", "quagent-hist-run", filepath.Join(work, "console.sock"))
	if err != nil {
		t.Fatal(err)
	}
	sess.Remote = true
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	opTok, err := s.newLoginToken()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	code, body, _ := getWithCookie(t, http.MethodGet, ts.URL+"/sessions/hist-run", opTok)
	if code != http.StatusOK {
		t.Fatalf("remote の操作画面 = %d: %s", code, body)
	}
	for _, want := range []string{`id="remote-history"`, `id="remote-history-status"`} {
		if !strings.Contains(body, want) {
			t.Errorf("操作画面に %q が無い: %s", want, body)
		}
	}
	for _, ng := range []string{"端末を開く", "状態画面 (端末)", `href="/session/hist-run"`} {
		if strings.Contains(body, ng) {
			t.Errorf("remote の操作画面に端末への導線 %q が残っている: %s", ng, body)
		}
	}

	if code, _, _ := getWithCookie(t, http.MethodGet, ts.URL+"/api/sessions/hist-run/history", ""); code != http.StatusUnauthorized {
		t.Errorf("未認証の履歴 API = %d, want 401", code)
	}
	code, body, _ = getWithCookie(t, http.MethodGet, ts.URL+"/api/sessions/hist-run/history", opTok)
	if code != http.StatusOK {
		t.Fatalf("履歴 API = %d: %s", code, body)
	}
	m := decodeJSONMap(t, body)
	entries, ok := m["entries"].([]any)
	if !ok || len(entries) != 2 {
		t.Fatalf("履歴が2件返っていない: %v", m)
	}
	first, _ := entries[0].(map[string]any)
	if first["command"] != "ls -la" || first["at"] == "" {
		t.Errorf("1件目の履歴が不正: %v", first)
	}
	second, _ := entries[1].(map[string]any)
	if second["command"] != "git status" {
		t.Errorf("2件目の履歴が不正: %v", second)
	}
}
