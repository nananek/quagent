package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nananek/quagent/internal/paths"
)

// TestSessionLogsEndpoint は通常セッション (remote でない) でも、作業ディレクトリの
// host.log と run.log の末尾が API から返り、画面にログダイアログへの導線が
// あることを確かめる。
func TestSessionLogsEndpoint(t *testing.T) {
	s := newTestServer()
	work := filepath.Join(paths.RunsDir(), "log-run")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(work)
	if err := os.WriteFile(filepath.Join(work, "host.log"), []byte("10:00:01 audit: \"GET\" \"/healthz\" -> 200 (0 bytes, 1ms)\n10:00:02 audit: \"POST\" \"/egress\" -> 403 (0 bytes, 1ms)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "run.log"), []byte("hub のセッション画面: https://example.invalid/sessions/log-run\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sess, err := newSession("log-run", "log", "/repo/l", "opencode", "quagent-log-run", filepath.Join(work, "console.sock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	opTok, err := s.newLoginToken()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	code, body, _ := getWithCookie(t, http.MethodGet, ts.URL+"/sessions/log-run", opTok)
	if code != http.StatusOK {
		t.Fatalf("操作画面 = %d: %s", code, body)
	}
	for _, want := range []string{`id="session-log-open"`, `id="session-log-dialog"`, `id="session-log-host"`} {
		if !strings.Contains(body, want) {
			t.Errorf("操作画面に %q が無い", want)
		}
	}

	if code, _, _ := getWithCookie(t, http.MethodGet, ts.URL+"/api/sessions/log-run/logs", ""); code != http.StatusUnauthorized {
		t.Errorf("未認証のログ API = %d, want 401", code)
	}
	code, body, _ = getWithCookie(t, http.MethodGet, ts.URL+"/api/sessions/log-run/logs", opTok)
	if code != http.StatusOK {
		t.Fatalf("ログ API = %d: %s", code, body)
	}
	var logs struct {
		HostLog []string `json:"host_log"`
		RunLog  []string `json:"run_log"`
	}
	if err := json.Unmarshal([]byte(body), &logs); err != nil {
		t.Fatal(err)
	}
	if len(logs.HostLog) != 2 || !strings.Contains(logs.HostLog[0], "/healthz") || !strings.Contains(logs.HostLog[1], "/egress") {
		t.Errorf("host_log の中身が違う: %v", logs.HostLog)
	}
	if len(logs.RunLog) != 1 || !strings.Contains(logs.RunLog[0], "セッション画面") {
		t.Errorf("run_log の中身が違う: %v", logs.RunLog)
	}
}
