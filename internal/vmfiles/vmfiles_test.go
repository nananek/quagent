package vmfiles

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestHandler(t *testing.T) (*Handler, string, string) {
	t.Helper()
	work := t.TempDir()
	tmp := t.TempDir()
	h := &Handler{roots: []rootSpec{
		{prefix: "/work", dir: work},
		{prefix: "/tmp", dir: tmp},
	}}
	return h, work, tmp
}

func TestValidatePath(t *testing.T) {
	for _, p := range []string{"/work", "/work/a/b.txt", "/tmp/x", "/tmp"} {
		if err := ValidatePath(p); err != nil {
			t.Errorf("ValidatePath(%q) = %v, want nil", p, err)
		}
	}
	for _, p := range []string{"", "work/a", "/etc/passwd", "/work2/a", "/work/../etc/passwd", "/tmp/../etc/passwd", "/work/\x00a"} {
		if err := ValidatePath(p); err == nil {
			t.Errorf("ValidatePath(%q) = nil, want error", p)
		}
	}
}

func TestReadFilePagingAndLimits(t *testing.T) {
	h, work, _ := newTestHandler(t)
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp := h.Handle(Request{Op: "read_file", Path: "/work/a.txt", Offset: 2, Limit: 3})
	if resp.Error != "" || resp.Content != "234" || resp.Size != 10 || resp.EOF {
		t.Fatalf("offset=2 limit=3: %+v", resp)
	}
	resp = h.Handle(Request{Op: "read_file", Path: "/work/a.txt", Offset: 8, Limit: 5})
	if resp.Error != "" || resp.Content != "89" || resp.Size != 10 || !resp.EOF {
		t.Fatalf("offset=8 limit=5: %+v", resp)
	}
	resp = h.Handle(Request{Op: "read_file", Path: "/work/a.txt", Offset: 20})
	if resp.Error != "" || resp.Content != "" || resp.Size != 10 || !resp.EOF {
		t.Fatalf("offset beyond EOF: %+v", resp)
	}
	resp = h.Handle(Request{Op: "read_file", Path: "/work/a.txt", Offset: -1})
	if resp.Error == "" {
		t.Fatal("negative offset must be an error")
	}

	// limit の上限を超える指定は MaxReadBytes に丸める。
	big := bytes.Repeat([]byte("x"), MaxReadBytes+100)
	if err := os.WriteFile(filepath.Join(work, "big.txt"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	resp = h.Handle(Request{Op: "read_file", Path: "/work/big.txt", Limit: MaxReadBytes * 4})
	if resp.Error != "" || len(resp.Content) != MaxReadBytes || resp.EOF {
		t.Fatalf("clamped read: err=%q len=%d eof=%v", resp.Error, len(resp.Content), resp.EOF)
	}
}

func TestReadFileRejectsEscapes(t *testing.T) {
	h, work, _ := newTestHandler(t)
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(work, "abs-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../etc/passwd", filepath.Join(work, "rel-link")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/work/abs-link", "/work/rel-link", "/work/../secret", "/etc/passwd"} {
		resp := h.Handle(Request{Op: "read_file", Path: p})
		if resp.Error == "" {
			t.Errorf("read_file(%q) succeeded: %+v", p, resp)
		}
	}
	// ルート内を指す symlink は読める。
	if err := os.WriteFile(filepath.Join(work, "real"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(work, "inside-link")); err != nil {
		t.Fatal(err)
	}
	resp := h.Handle(Request{Op: "read_file", Path: "/work/inside-link"})
	if resp.Error != "" || resp.Content != "ok" {
		t.Errorf("inside symlink: %+v", resp)
	}
}

func TestListDirTypesAndTruncation(t *testing.T) {
	h, work, _ := newTestHandler(t)
	if err := os.Mkdir(filepath.Join(work, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "file.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("file.txt", filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	resp := h.Handle(Request{Op: "list_dir", Path: "/work"})
	if resp.Error != "" {
		t.Fatal(resp.Error)
	}
	if len(resp.Entries) != 3 {
		t.Fatalf("entries = %+v", resp.Entries)
	}
	wantTypes := map[string]string{"sub": "directory", "file.txt": "file", "link": "symlink"}
	for _, e := range resp.Entries {
		if wantTypes[e.Name] != e.Type {
			t.Errorf("entry %+v, want type %q", e, wantTypes[e.Name])
		}
	}
	if resp.Truncated {
		t.Error("unexpected truncated")
	}
	resp = h.Handle(Request{Op: "list_dir", Path: "/work/file.txt"})
	if resp.Error == "" {
		t.Error("list_dir on file must be an error")
	}

	dir := filepath.Join(work, "many")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < MaxListEntries+5; i++ {
		name := filepath.Join(dir, "f"+strings.Repeat("0", 4)+string(rune('0'+(i/1000)%10))+
			string(rune('0'+(i/100)%10))+string(rune('0'+(i/10)%10))+string(rune('0'+i%10)))
		if err := os.WriteFile(name, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	resp = h.Handle(Request{Op: "list_dir", Path: "/work/many"})
	if resp.Error != "" || len(resp.Entries) != MaxListEntries || !resp.Truncated {
		t.Fatalf("truncation: err=%q len=%d truncated=%v", resp.Error, len(resp.Entries), resp.Truncated)
	}
}

func TestPullFileBase64AndLimit(t *testing.T) {
	h, work, _ := newTestHandler(t)
	data := []byte{0x00, 0x01, 0x02, 0xff, 'a', 'b'}
	if err := os.WriteFile(filepath.Join(work, "bin.dat"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	resp := h.Handle(Request{Op: "pull_file", Path: "/work/bin.dat"})
	if resp.Error != "" || resp.Encoding != "base64" || resp.Size != int64(len(data)) {
		t.Fatalf("pull_file: %+v", resp)
	}
	decoded, err := base64.StdEncoding.DecodeString(resp.Data)
	if err != nil || !bytes.Equal(decoded, data) {
		t.Fatalf("decoded = %v (%v), want %v", decoded, err, data)
	}

	f, err := os.Create(filepath.Join(work, "huge.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(MaxPullBytes + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	resp = h.Handle(Request{Op: "pull_file", Path: "/work/huge.bin"})
	if resp.Error == "" {
		t.Fatal("oversized pull_file must be an error")
	}
}

func TestRunGuestRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	in := strings.NewReader(`{"op":"read_file","path":"/etc/passwd"}` + "\n")
	if err := RunGuest(in, &buf); err != nil {
		t.Fatal(err)
	}
	var resp Response
	if err := json.Unmarshal(buf.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Error == "" {
		t.Fatal("path outside /work and /tmp must be rejected")
	}
}

func TestAgentStatus(t *testing.T) {
	proc := t.TempDir()
	mkProc := func(pid, comm, state string) {
		t.Helper()
		dir := filepath.Join(proc, pid)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(pid+" ("+comm+") "+state+" 1 2 3\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mkProc("10", "claude", "S")
	mkProc("11", "codex", "Z")
	mkProc("12", "agy", "X")
	h := &Handler{procDir: proc}

	for _, tc := range []struct {
		agent string
		want  bool
	}{
		{"claude", true},
		{"codex", false}, // ゾンビは生きていない
		{"agy", false},   // 死んだプロセス
		{"opencode", false},
	} {
		resp := h.Handle(Request{Op: OpAgentStatus, Agent: tc.agent})
		if resp.Error != "" {
			t.Fatalf("agent_status(%s) error: %s", tc.agent, resp.Error)
		}
		if resp.Running != tc.want {
			t.Errorf("agent_status(%s) running = %v, want %v", tc.agent, resp.Running, tc.want)
		}
	}

	// comm が一致しても stat を読めない (途中で消えた) プロセスは生きていない。
	mkProc("13", "opencode", "S")
	if err := os.Remove(filepath.Join(proc, "13", "stat")); err != nil {
		t.Fatal(err)
	}
	if resp := h.Handle(Request{Op: OpAgentStatus, Agent: "opencode"}); resp.Error != "" || resp.Running {
		t.Errorf("stat 無し = %+v, want not running", resp)
	}

	for _, bad := range []string{"", "../claude", "quagent-guest", "none"} {
		if resp := h.Handle(Request{Op: OpAgentStatus, Agent: bad}); resp.Error == "" {
			t.Errorf("agent_status(%q) がエラーにならない: %+v", bad, resp)
		}
	}

	// /proc が読めなければエラー。
	missing := &Handler{procDir: filepath.Join(t.TempDir(), "missing")}
	if resp := missing.Handle(Request{Op: OpAgentStatus, Agent: "claude"}); resp.Error == "" {
		t.Errorf("/proc 無しがエラーにならない: %+v", resp)
	}
}
