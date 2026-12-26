package hub

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/paths"
	"github.com/nananek/quagent/internal/vmfiles"
)

type fakeFilesServer struct {
	mu   sync.Mutex
	reqs []vmfiles.Request
}

func (f *fakeFilesServer) record(req vmfiles.Request) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
}

func (f *fakeFilesServer) last() vmfiles.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reqs) == 0 {
		return vmfiles.Request{}
	}
	return f.reqs[len(f.reqs)-1]
}

func (f *fakeFilesServer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func startFakeFilesSocket(t *testing.T, sock string) *fakeFilesServer {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	st := &fakeFilesServer{}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(3 * time.Second))
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil {
					return
				}
				var req vmfiles.Request
				if err := json.Unmarshal(line, &req); err != nil {
					_ = json.NewEncoder(c).Encode(vmfiles.Response{Error: err.Error()})
					return
				}
				st.record(req)
				_ = json.NewEncoder(c).Encode(fakeFilesResponse(req))
			}(c)
		}
	}()
	return st
}

func testNumberEquals(v any, want int64) bool {
	return fmt.Sprint(v) == strconv.FormatInt(want, 10)
}

func fakeFilesResponse(req vmfiles.Request) vmfiles.Response {
	switch req.Op {
	case "read_file":
		switch req.Path {
		case "/work/hello.txt":
			data := []byte("0123456789")
			if req.Offset > int64(len(data)) {
				return vmfiles.Response{Content: "", EOF: true, Size: int64(len(data))}
			}
			limit := req.Limit
			if limit <= 0 {
				limit = vmfiles.DefaultReadBytes
			}
			end := req.Offset + limit
			if end > int64(len(data)) {
				end = int64(len(data))
			}
			return vmfiles.Response{
				Content: string(data[req.Offset:end]),
				EOF:     end >= int64(len(data)),
				Size:    int64(len(data)),
			}
		case "/work/missing.txt":
			return vmfiles.Response{Error: "ファイルが見つからない: /work/missing.txt"}
		}
	case "list_dir":
		if req.Path == "/work" {
			return vmfiles.Response{Entries: []vmfiles.Entry{
				{Name: "a.txt", Type: "file", Size: 3},
				{Name: "dir", Type: "directory", Size: 4096},
				{Name: "link", Type: "symlink", Size: 5},
			}}
		}
	case "pull_file":
		if req.Path == "/work/bin.dat" {
			raw := []byte{0x00, 0x01, 0x02, 0xff}
			return vmfiles.Response{
				Size:     int64(len(raw)),
				Encoding: "base64",
				Data:     base64.StdEncoding.EncodeToString(raw),
			}
		}
	}
	return vmfiles.Response{Error: "unexpected request: " + req.Op + " " + req.Path}
}

func TestMCPFileTools(t *testing.T) {
	s, token := mcpTestServer(t)
	sock := paths.FilesSocket(filepath.Join(paths.RunsDir(), "r1"))
	fake := startFakeFilesSocket(t, sock)
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	sess.Files = sock
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	noFiles := mustTestSession(t, "r2", "beta", "/repo/b", "opencode")
	if err := s.reg.add(noFiles); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	out := mcpStructured(t, callMCPTool(t, session, "read_file", map[string]any{
		"session_id": "r1", "path": "/work/hello.txt",
	}))
	if out["content"] != "0123456789" || out["eof"] != true || !testNumberEquals(out["size"], 10) {
		t.Fatalf("read_file default = %v", out)
	}
	if got := fake.last().Limit; got != vmfiles.DefaultReadBytes {
		t.Errorf("default limit sent = %d, want %d", got, vmfiles.DefaultReadBytes)
	}

	out = mcpStructured(t, callMCPTool(t, session, "read_file", map[string]any{
		"session_id": "r1", "path": "/work/hello.txt", "offset": 2, "limit": 3,
	}))
	if out["content"] != "234" || out["eof"] != false || !testNumberEquals(out["size"], 10) {
		t.Fatalf("read_file page = %v", out)
	}
	last := fake.last()
	if last.Offset != 2 || last.Limit != 3 {
		t.Errorf("page request = %+v", last)
	}

	// limit は上限に丸める。
	mcpStructured(t, callMCPTool(t, session, "read_file", map[string]any{
		"session_id": "r1", "path": "/work/hello.txt", "limit": 1000000,
	}))
	if got := fake.last().Limit; got != vmfiles.MaxReadBytes {
		t.Errorf("clamped limit sent = %d, want %d", got, vmfiles.MaxReadBytes)
	}

	list := mcpStructured(t, callMCPTool(t, session, "list_dir", map[string]any{
		"session_id": "r1", "path": "/work",
	}))
	entries, ok := list["entries"].([]any)
	if !ok || len(entries) != 3 {
		t.Fatalf("list_dir = %v", list)
	}
	first, _ := entries[0].(map[string]any)
	lastEntry, _ := entries[2].(map[string]any)
	if first["name"] != "a.txt" || first["type"] != "file" || !testNumberEquals(first["size"], 3) {
		t.Errorf("first entry = %v", first)
	}
	if lastEntry["name"] != "link" || lastEntry["type"] != "symlink" {
		t.Errorf("symlink entry = %v", lastEntry)
	}

	pulled := mcpStructured(t, callMCPTool(t, session, "pull_file", map[string]any{
		"session_id": "r1", "path": "/work/bin.dat",
	}))
	if pulled["encoding"] != "base64" || !testNumberEquals(pulled["size"], 4) {
		t.Fatalf("pull_file = %v", pulled)
	}
	want := base64.StdEncoding.EncodeToString([]byte{0x00, 0x01, 0x02, 0xff})
	for _, key := range []string{"content_base64", "data_base64", "data", "content"} {
		if pulled[key] != want {
			t.Errorf("pull_file %s = %v, want %s", key, pulled[key], want)
		}
	}

	// 入力の検証と、VM 側・セッション側のエラー。
	before := fake.count()
	for _, tc := range []struct {
		name string
		tool string
		args map[string]any
	}{
		{"read が root 外", "read_file", map[string]any{"session_id": "r1", "path": "/etc/passwd"}},
		{"read が .. で脱出", "read_file", map[string]any{"session_id": "r1", "path": "/work/../etc/passwd"}},
		{"read が相対パス", "read_file", map[string]any{"session_id": "r1", "path": "work/a"}},
		{"read の offset 負", "read_file", map[string]any{"session_id": "r1", "path": "/work/hello.txt", "offset": -1}},
		{"read の limit 負", "read_file", map[string]any{"session_id": "r1", "path": "/work/hello.txt", "limit": -1}},
		{"list が root 外", "list_dir", map[string]any{"session_id": "r1", "path": "/etc"}},
		{"pull が root 外", "pull_file", map[string]any{"session_id": "r1", "path": "/tmp/../etc/passwd"}},
		{"未知のセッション", "read_file", map[string]any{"session_id": "nope", "path": "/work/hello.txt"}},
		{"ファイル操作無し", "read_file", map[string]any{"session_id": "r2", "path": "/work/hello.txt"}},
		{"VM 側のエラー", "read_file", map[string]any{"session_id": "r1", "path": "/work/missing.txt"}},
	} {
		res := callMCPTool(t, session, tc.tool, tc.args)
		if !res.IsError {
			t.Errorf("%s (%s) がエラーにならない: %#v", tc.name, tc.tool, res.StructuredContent)
		}
	}
	// 不正なパスやファイル操作不可のセッションでは unix socket へ問い合わせない。
	if got := fake.count() - before; got != 1 {
		t.Errorf("unexpected socket requests = %d, want 1 (VM 側エラーだけ)", got)
	}
}

func TestMCPFileToolsRejectNoFiles(t *testing.T) {
	s, token := mcpTestServer(t)
	sess := mustTestSession(t, "r1", "alpha", "/repo/a", "opencode")
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)
	for _, tool := range []string{"read_file", "list_dir", "pull_file"} {
		res := callMCPTool(t, session, tool, map[string]any{"session_id": "r1", "path": "/work/a"})
		if !res.IsError {
			t.Errorf("%s without files socket must be an error", tool)
		}
	}
}
