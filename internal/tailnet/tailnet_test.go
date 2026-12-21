package tailnet

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBaseURLFromDNSName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"quagent-hub.tailnet.ts.net.", "https://quagent-hub.tailnet.ts.net"},
		{"  quagent-hub.tailnet.ts.net  ", "https://quagent-hub.tailnet.ts.net"},
		{"quagent-hub.example", "https://quagent-hub.example"},
	}
	for _, c := range cases {
		got, err := BaseURLFromDNSName(c.in)
		if err != nil || got != c.want {
			t.Errorf("BaseURLFromDNSName(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"", "   ", ".", "bad/name", "bad name", "bad:443", "user@host"} {
		if got, err := BaseURLFromDNSName(bad); err == nil {
			t.Errorf("BaseURLFromDNSName(%q) = %q, want error", bad, got)
		}
	}
}

func TestResolveBaseURL(t *testing.T) {
	// 明示指定は tsnet の DNS 名より優先し、末尾のスラッシュを除く。
	got, err := ResolveBaseURL(" https://hub.example.com/ ", true, "quagent-hub.tailnet.ts.net.")
	if err != nil || got != "https://hub.example.com" {
		t.Errorf("explicit base = %q, %v", got, err)
	}
	// 未指定なら DNS 名から https:// を導出する。
	got, err = ResolveBaseURL("", true, "quagent-hub.tailnet.ts.net.")
	if err != nil || got != "https://quagent-hub.tailnet.ts.net" {
		t.Errorf("derived base = %q, %v", got, err)
	}
	// tsnet 無効で未指定なら呼び出し側に任せる (空のまま)。
	got, err = ResolveBaseURL("", false, "")
	if err != nil || got != "" {
		t.Errorf("non-tsnet base = %q, %v", got, err)
	}
	// tsnet 有効なのに DNS 名が無ければエラー。
	if got, err := ResolveBaseURL("", true, ""); err == nil {
		t.Errorf("empty DNS name = %q, want error", got)
	}
}

func TestEnsureStateDir(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "tsnet")
	if err := EnsureStateDir(dir); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("state dir mode = %v, want dir 0700", info.Mode())
	}
	// 既存ディレクトリの緩い権限は 0700 に引き締める。
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := EnsureStateDir(dir); err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("state dir mode after tighten = %o, want 700", info.Mode().Perm())
	}

	// ファイルをディレクトリとして使おうとしたら失敗する。
	file := filepath.Join(base, "notdir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsureStateDir(file); err == nil {
		t.Fatal("file path should fail")
	}
}

func TestCloseKeepsStateDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tsnet")
	if err := EnsureStateDir(dir); err != nil {
		t.Fatal(err)
	}
	s := &Server{dir: dir}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("state dir should remain after Close: %v", err)
	}
}

func TestNewTSNetServerConfig(t *testing.T) {
	var logs []string
	ts := newTSNetServer(Config{
		Hostname: " test-hub ",
		Dir:      "/tmp/tsnet-state",
		Logger:   func(s string) { logs = append(logs, s) },
	})
	if ts.Hostname != "test-hub" {
		t.Errorf("Hostname = %q", ts.Hostname)
	}
	if ts.Dir != "/tmp/tsnet-state" {
		t.Errorf("Dir = %q", ts.Dir)
	}
	if ts.AuthKey != "" {
		t.Error("AuthKey must not be set")
	}
	if ts.Ephemeral {
		t.Error("Ephemeral must be false")
	}
	if ts.UserLogf == nil {
		t.Fatal("UserLogf must be set so the login URL is visible")
	}
	ts.UserLogf("To start this tsnet server, go to: %s", "https://login.example/abc")
	if len(logs) != 1 || !strings.Contains(logs[0], "https://login.example/abc") {
		t.Fatalf("login URL was not forwarded to the logger: %v", logs)
	}

	// ホスト名を省略したら既定値になる。
	if got := newTSNetServer(Config{}).Hostname; got != DefaultHostname {
		t.Errorf("default hostname = %q, want %q", got, DefaultHostname)
	}
}
