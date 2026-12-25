package guestcli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/control"
	"github.com/nananek/quagent/internal/exttool"
	"github.com/nananek/quagent/internal/pr"
)

func setupCLI(t *testing.T, handler http.Handler) Options {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("test-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return Options{BaseURL: srv.URL, TokenPath: tokenPath}
}

func TestHelpPrintsSkill(t *testing.T) {
	var out bytes.Buffer
	o := Options{Stdout: &out, Stderr: &bytes.Buffer{}}
	if err := Run([]string{"help"}, o); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"quagent net request", "quagent net release", "quagent header request", "quagent pr create", "status=question", "応答なし", "通常の opencode セッション", "remote login", "~/.quagent/remote-token", "MCP ツール"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("skill に %q が無い", want)
		}
	}
	out.Reset()
	if err := Run(nil, o); err != nil {
		t.Fatal(err)
	}
	if out.String() != Skill {
		t.Error("引数なしでスキルが出ない")
	}
}

func TestNetRequestWaitsPending(t *testing.T) {
	waitCalls := 0
	var reqBody control.NetRequest
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case control.Prefix + "/net/request":
			if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
				t.Error(err)
			}
			_ = json.NewEncoder(w).Encode(control.Decision{
				Result:  access.Result{RequestID: 7, Status: access.Pending, Domains: []string{"pypi.org"}},
				Message: "wait",
			})
		case control.Prefix + "/net/wait":
			waitCalls++
			_ = json.NewEncoder(w).Encode(control.Decision{
				Result:  access.Result{RequestID: 7, Status: access.Approved, Kind: access.Once, Domains: []string{"pypi.org"}},
				Message: "approved once",
			})
		default:
			http.NotFound(w, r)
		}
	})
	o := setupCLI(t, h)
	var out bytes.Buffer
	o.Stdout = &out
	o.Stderr = &bytes.Buffer{}
	if err := Run([]string{"net", "request", "--reason", "deps", "pypi.org"}, o); err != nil {
		t.Fatal(err)
	}
	if waitCalls != 1 {
		t.Fatalf("waitCalls=%d", waitCalls)
	}
	if len(reqBody.Domains) != 1 || reqBody.Domains[0] != "pypi.org" || reqBody.Reason != "deps" {
		t.Fatalf("request body = %+v", reqBody)
	}
	for _, want := range []string{"status: approved", "kind: once", "approved once"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output %q に %q が無い", out.String(), want)
		}
	}
}

func TestNetJSONListRelease(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case control.Prefix + "/net/list":
			_ = json.NewEncoder(w).Encode(control.NetListResult{Grants: []control.Grant{{Domain: "pypi.org", ExpiresAt: "2026-01-01T00:00:00Z"}}})
		case control.Prefix + "/net/release":
			var in control.ReleaseNetRequest
			_ = json.NewDecoder(r.Body).Decode(&in)
			if len(in.Domains) != 1 || in.Domains[0] != "pypi.org" {
				t.Errorf("release body = %+v", in)
			}
			_ = json.NewEncoder(w).Encode(control.NetReleaseResult{Released: in.Domains})
		default:
			http.NotFound(w, r)
		}
	})
	o := setupCLI(t, h)
	var out bytes.Buffer
	o.Stdout = &out
	if err := Run([]string{"net", "list", "--json"}, o); err != nil {
		t.Fatal(err)
	}
	var list control.NetListResult
	if err := json.Unmarshal(out.Bytes(), &list); err != nil || len(list.Grants) != 1 || list.Grants[0].Domain != "pypi.org" {
		t.Fatalf("list json = %q, %v", out.String(), err)
	}
	out.Reset()
	if err := Run([]string{"net", "release", "pypi.org"}, o); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "pypi.org") {
		t.Fatalf("release output = %q", out.String())
	}
}

func TestHeaderRequestAndRelease(t *testing.T) {
	var got control.HeaderRequest
	released := ""
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case control.Prefix + "/header/request":
			_ = json.NewDecoder(r.Body).Decode(&got)
			_ = json.NewEncoder(w).Encode(control.Decision{
				Result:  access.Result{RequestID: 1, Status: access.Approved, Host: got.Host},
				Message: "ok",
			})
		case control.Prefix + "/header/release":
			var in control.HeaderReleaseRequest
			_ = json.NewDecoder(r.Body).Decode(&in)
			released = in.Host
			_ = json.NewEncoder(w).Encode(map[string]string{"released": in.Host})
		case control.Prefix + "/header/list":
			_ = json.NewEncoder(w).Encode(control.HeaderListResult{Relaxations: []control.HeaderInfo{{Host: "api.example.com", AllowedMethods: []string{"POST"}}}})
		default:
			http.NotFound(w, r)
		}
	})
	o := setupCLI(t, h)
	var out bytes.Buffer
	o.Stdout = &out
	if err := Run([]string{"header", "request", "--headers", "Authorization, X-Foo", "--methods", "GET,POST", "--body", "--reason", "api call", "--json", "api.example.com"}, o); err != nil {
		t.Fatal(err)
	}
	if got.Host != "api.example.com" || got.Reason != "api call" || !got.AllowBody ||
		strings.Join(got.Headers, ",") != "Authorization,X-Foo" || strings.Join(got.Methods, ",") != "GET,POST" {
		t.Fatalf("header request = %+v", got)
	}
	out.Reset()
	if err := Run([]string{"header", "release", "api.example.com"}, o); err != nil {
		t.Fatal(err)
	}
	if released != "api.example.com" {
		t.Fatalf("released = %q", released)
	}
	out.Reset()
	if err := Run([]string{"header", "list"}, o); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "api.example.com") || !strings.Contains(out.String(), "methods=POST") {
		t.Fatalf("list output = %q", out.String())
	}
}

func TestPRCreateFlags(t *testing.T) {
	var got control.PRRequest
	question := false
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != control.Prefix+"/pr/create" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		if question {
			_ = json.NewEncoder(w).Encode(pr.Result{Status: pr.StatusQuestion, Question: "根拠は?"})
			return
		}
		_ = json.NewEncoder(w).Encode(pr.Result{URL: "https://example.com/pr/1", Branch: got.Branch, Base: "main", Signed: 1, Created: true, Draft: got.Draft != nil && *got.Draft})
	})
	o := setupCLI(t, h)
	bodyFile := filepath.Join(t.TempDir(), "body.md")
	if err := os.WriteFile(bodyFile, []byte("body text\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	o.Stdout = &out
	if err := Run([]string{"pr", "create", "--repo", "api", "--branch", "feat/x", "--title", "title", "--body-file", bodyFile, "--from-branch", "existing-pr", "--draft", "--note", "回答です"}, o); err != nil {
		t.Fatal(err)
	}
	if got.Repo != "api" || got.Branch != "feat/x" || got.Title != "title" || got.Body != "body text\n" || got.FromBranch != "existing-pr" || got.Note != "回答です" || got.Draft == nil || !*got.Draft {
		t.Fatalf("pr request = %+v", got)
	}
	if !strings.Contains(out.String(), "https://example.com/pr/1") {
		t.Fatalf("output = %q", out.String())
	}
	question = true
	out.Reset()
	if err := Run([]string{"pr", "create", "--branch", "feat/x", "--title", "title", "--body", "b", "--note", "回答です"}, o); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "status: question") || !strings.Contains(out.String(), "question: 根拠は?") {
		t.Fatalf("question output = %q", out.String())
	}
	if got.Note != "回答です" {
		t.Fatalf("question note = %q", got.Note)
	}
	question = false
	got = control.PRRequest{}
	if err := Run([]string{"pr", "create", "--branch", "feat/x", "--title", "title", "--body", "b", "--ready"}, o); err != nil {
		t.Fatal(err)
	}
	if got.Draft == nil || *got.Draft {
		t.Fatalf("--ready draft = %v", got.Draft)
	}
	if got.FromBranch != "" {
		t.Fatalf("upstream が無いときの from_branch = %q", got.FromBranch)
	}
	if err := Run([]string{"pr", "create", "--branch", "feat/x", "--title", "t", "--draft", "--ready"}, o); err == nil {
		t.Fatal("--draft with --ready should fail")
	}
}

func runGitTest(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func TestPRCreateFromBranchAutoUpstream(t *testing.T) {
	var got control.PRRequest
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(pr.Result{URL: "https://example.com/pr/1", Branch: got.Branch, Base: "main"})
	})
	setupRepo := func(t *testing.T, workDir, repoDir string) string {
		t.Helper()
		dir := workDir
		if repoDir != "" {
			dir = filepath.Join(workDir, repoDir)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitTest(t, dir, "init", "-q")
		return dir
	}

	t.Run("repo 指定で upstream を自動使用", func(t *testing.T) {
		work := t.TempDir()
		dir := setupRepo(t, work, "api")
		runGitTest(t, dir, "config", "branch.feat/x.remote", "origin")
		runGitTest(t, dir, "config", "branch.feat/x.merge", "refs/heads/existing-pr")
		o := setupCLI(t, h)
		o.workDir = work
		got = control.PRRequest{}
		if err := Run([]string{"pr", "create", "--repo", "api", "--branch", "feat/x", "--title", "t", "--body", "b"}, o); err != nil {
			t.Fatal(err)
		}
		if got.FromBranch != "existing-pr" {
			t.Fatalf("from_branch = %q, want existing-pr", got.FromBranch)
		}
	})

	t.Run("repo 無しで upstream を自動使用", func(t *testing.T) {
		work := t.TempDir()
		dir := setupRepo(t, work, "")
		runGitTest(t, dir, "config", "branch.feat/x.remote", "origin")
		runGitTest(t, dir, "config", "branch.feat/x.merge", "refs/heads/existing-pr")
		o := setupCLI(t, h)
		o.workDir = work
		got = control.PRRequest{}
		if err := Run([]string{"pr", "create", "--branch", "feat/x", "--title", "t", "--body", "b"}, o); err != nil {
			t.Fatal(err)
		}
		if got.FromBranch != "existing-pr" {
			t.Fatalf("from_branch = %q, want existing-pr", got.FromBranch)
		}
	})

	t.Run("upstream の形が違えば空のまま", func(t *testing.T) {
		for _, tc := range []struct {
			name, remote, merge string
		}{
			{"remote が origin でない", "upstream", "refs/heads/existing-pr"},
			{"merge が refs/heads でない", "origin", "refs/tags/existing-pr"},
			{"remote が無い", "", "refs/heads/existing-pr"},
			{"merge の名前が不正", "origin", "refs/heads/bad..name"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				work := t.TempDir()
				dir := setupRepo(t, work, "")
				if tc.remote != "" {
					runGitTest(t, dir, "config", "branch.feat/x.remote", tc.remote)
				}
				runGitTest(t, dir, "config", "branch.feat/x.merge", tc.merge)
				o := setupCLI(t, h)
				o.workDir = work
				got = control.PRRequest{}
				if err := Run([]string{"pr", "create", "--branch", "feat/x", "--title", "t", "--body", "b"}, o); err != nil {
					t.Fatal(err)
				}
				if got.FromBranch != "" {
					t.Fatalf("from_branch = %q, want empty", got.FromBranch)
				}
			})
		}
	})

	t.Run("明示指定は upstream より優先", func(t *testing.T) {
		work := t.TempDir()
		dir := setupRepo(t, work, "")
		runGitTest(t, dir, "config", "branch.feat/x.remote", "origin")
		runGitTest(t, dir, "config", "branch.feat/x.merge", "refs/heads/auto")
		o := setupCLI(t, h)
		o.workDir = work
		got = control.PRRequest{}
		if err := Run([]string{"pr", "create", "--branch", "feat/x", "--title", "t", "--body", "b", "--from-branch", "manual"}, o); err != nil {
			t.Fatal(err)
		}
		if got.FromBranch != "manual" {
			t.Fatalf("from_branch = %q, want manual", got.FromBranch)
		}
	})
}

func TestMissingToken(t *testing.T) {
	o := Options{BaseURL: "http://127.0.0.1:1", TokenPath: filepath.Join(t.TempDir(), "missing"), Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	if err := Run([]string{"net", "list"}, o); err == nil || !strings.Contains(err.Error(), "トークン") {
		t.Fatalf("err = %v", err)
	}
}

func TestUnknownCommand(t *testing.T) {
	o := Options{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	if err := Run([]string{"bogus"}, o); err == nil {
		t.Fatal("unknown subcommand should fail")
	}
}

func TestToolListAndCall(t *testing.T) {
	var gotCall control.ToolCallRequest
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case control.Prefix + "/tool/list":
			_ = json.NewEncoder(w).Encode(control.ToolListResult{Tools: []exttool.Info{
				{Name: "srv__echo", Description: "echo back\nsecond line", InputSchema: json.RawMessage(`{"type":"object"}`)},
			}})
		case control.Prefix + "/tool/call":
			_ = json.NewDecoder(r.Body).Decode(&gotCall)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"content": []map[string]any{{"type": "text", "text": "hello"}},
			})
		default:
			http.NotFound(w, r)
		}
	})
	o := setupCLI(t, h)
	var out bytes.Buffer
	o.Stdout = &out
	o.Stderr = &bytes.Buffer{}
	if err := Run([]string{"tool", "list"}, o); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "srv__echo\techo back") || strings.Contains(out.String(), "second line") {
		t.Fatalf("list output = %q", out.String())
	}
	out.Reset()
	if err := Run([]string{"tool", "call", "--args", `{"text":"hi"}`, "srv__echo"}, o); err != nil {
		t.Fatal(err)
	}
	if gotCall.Name != "srv__echo" || string(gotCall.Arguments) != `{"text":"hi"}` {
		t.Fatalf("call request = %+v", gotCall)
	}
	if !strings.Contains(out.String(), "hello") {
		t.Fatalf("call output = %q", out.String())
	}
	if err := Run([]string{"tool", "call", "--args", `not json`, "srv__echo"}, o); err == nil {
		t.Fatal("不正な引数 JSON が通った")
	}
}

func TestToolCallErrorResult(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": []map[string]any{{"type": "text", "text": "upstream failed"}},
			"isError": true,
		})
	})
	o := setupCLI(t, h)
	var out bytes.Buffer
	o.Stdout = &out
	o.Stderr = &bytes.Buffer{}
	err := Run([]string{"tool", "call", "srv__echo"}, o)
	if err == nil || !strings.Contains(out.String(), "upstream failed") {
		t.Fatalf("err=%v out=%q", err, out.String())
	}
}
