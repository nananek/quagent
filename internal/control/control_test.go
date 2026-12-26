package control

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/exttool"
	"github.com/nananek/quagent/internal/headerpolicy"
	"github.com/nananek/quagent/internal/netns"
	"github.com/nananek/quagent/internal/pr"
)

// TestDescribeMessagesDoNotExposeTimeouts は、/cli の承認結果の文言に
// 設定可能な時間の値や固定の分数を含めないことを確かめる。
func TestDescribeMessagesDoNotExposeTimeouts(t *testing.T) {
	msgs := []string{
		describeNet(access.Result{Status: access.Denied}).Message,
		describeNet(access.Result{Status: access.TimedOut}).Message,
		describeRelaxation(access.Result{Status: access.Denied}).Message,
		describeRelaxation(access.Result{Status: access.TimedOut}).Message,
	}
	for _, msg := range msgs {
		for _, forbidden := range []string{"10 minutes", "10m0s", "2m0s", "30s", "10 分"} {
			if strings.Contains(msg, forbidden) {
				t.Errorf("文言に時間の値 %q が含まれている: %q", forbidden, msg)
			}
		}
	}
	if denied := describeNet(access.Result{Status: access.Denied}).Message; !strings.Contains(denied, "cooldown") {
		t.Errorf("拒否文言にクールダウンの案内が無い: %q", denied)
	}
	if timedOut := describeNet(access.Result{Status: access.TimedOut}).Message; !strings.Contains(timedOut, "did not respond in time") {
		t.Errorf("タイムアウト文言が変わっている: %q", timedOut)
	}
}

type fakeApplier struct{}

func (fakeApplier) SetGrants([]netns.Grant) error                         { return nil }
func (fakeApplier) SetRelaxations(map[string]headerpolicy.HostRule) error { return nil }

type fakePublisher struct {
	got pr.Request
	res pr.Result
	err error
}

func (f *fakePublisher) Publish(req pr.Request) (pr.Result, error) {
	f.got = req
	return f.res, f.err
}

func newTestHandler(t *testing.T) (http.Handler, *access.Manager, *fakePublisher) {
	t.Helper()
	m, err := access.NewManager(fakeApplier{}, filepathJoinTemp(t, "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	pub := &fakePublisher{res: pr.Result{URL: "https://example.com/pr/1", Branch: "feat/x", Base: "main", Signed: 2, Created: true}}
	return Handler(m, pub, func(string) {}, nil), m, pub
}

func filepathJoinTemp(t *testing.T, name string) string {
	t.Helper()
	return t.TempDir() + "/" + name
}

func doJSON(t *testing.T, h http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	} else {
		r = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestNetworkEndpoints(t *testing.T) {
	h, m, _ := newTestHandler(t)
	if err := m.Preallow([]string{"pypi.org"}); err != nil {
		t.Fatal(err)
	}

	rec := doJSON(t, h, http.MethodPost, Prefix+"/net/request", NetRequest{Domains: []string{"pypi.org"}, Reason: "deps"})
	if rec.Code != http.StatusOK {
		t.Fatalf("request status=%d body=%s", rec.Code, rec.Body.String())
	}
	var dec Decision
	if err := json.Unmarshal(rec.Body.Bytes(), &dec); err != nil {
		t.Fatal(err)
	}
	if dec.Status != access.Approved || !dec.Auto || dec.Message == "" {
		t.Fatalf("decision = %+v", dec)
	}

	rec = doJSON(t, h, http.MethodGet, Prefix+"/net/list", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "pypi.org") {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = doJSON(t, h, http.MethodPost, Prefix+"/net/release", ReleaseNetRequest{Domains: []string{"pypi.org"}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "pypi.org") {
		t.Fatalf("release status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = doJSON(t, h, http.MethodPost, Prefix+"/net/request", NetRequest{Domains: []string{"bad..domain"}, Reason: "x"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "不正") {
		t.Fatalf("invalid domain status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestHeaderEndpointsValidation(t *testing.T) {
	h, _, _ := newTestHandler(t)
	rec := doJSON(t, h, http.MethodPost, Prefix+"/header/request", HeaderRequest{Host: "bad host", Reason: "x"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid host status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, h, http.MethodGet, Prefix+"/header/list", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "relaxations") {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, h, http.MethodPost, Prefix+"/header/release", HeaderReleaseRequest{Host: "example.com"})
	if rec.Code != http.StatusOK {
		t.Fatalf("release status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestPRCreate(t *testing.T) {
	h, _, pub := newTestHandler(t)
	draft := true
	rec := doJSON(t, h, http.MethodPost, Prefix+"/pr/create", PRRequest{
		Repo: "api", Branch: "feat/x", Title: "add", Body: "body", Base: "main", FromBranch: "existing-pr", Draft: &draft, Note: "回答です",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if pub.got.Repo != "api" || pub.got.Branch != "feat/x" || pub.got.Title != "add" || pub.got.Base != "main" || pub.got.FromBranch != "existing-pr" || pub.got.Note != "回答です" || pub.got.Draft == nil || !*pub.got.Draft {
		t.Fatalf("publisher got %+v", pub.got)
	}
	if !strings.Contains(rec.Body.String(), "https://example.com/pr/1") {
		t.Fatalf("body=%s", rec.Body.String())
	}

	// 質問はエラーではなく結果として返り、質問文が JSON に載る。
	pub.res = pr.Result{Status: pr.StatusQuestion, Question: "根拠は?"}
	rec = doJSON(t, h, http.MethodPost, Prefix+"/pr/create", PRRequest{Branch: "feat/x", Title: "t", Body: "b", Note: "回答"})
	if rec.Code != http.StatusOK {
		t.Fatalf("question status=%d body=%s", rec.Code, rec.Body.String())
	}
	var qres pr.Result
	if err := json.Unmarshal(rec.Body.Bytes(), &qres); err != nil {
		t.Fatal(err)
	}
	if qres.Status != pr.StatusQuestion || qres.Question != "根拠は?" {
		t.Fatalf("question result = %+v", qres)
	}
	if pub.got.Note != "回答" {
		t.Fatalf("question note = %q", pub.got.Note)
	}
}

func TestClientAgainstServer(t *testing.T) {
	h, m, _ := newTestHandler(t)
	if err := m.Preallow([]string{"go.dev"}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	cl := NewClient(srv.URL, "tok")
	dec, err := cl.NetRequest(NetRequest{Domains: []string{"go.dev"}, Reason: "deps"})
	if err != nil {
		t.Fatal(err)
	}
	if dec.Status != access.Approved {
		t.Fatalf("decision = %+v", dec)
	}
	list, err := cl.NetList()
	if err != nil || len(list.Grants) != 1 || list.Grants[0].Domain != "go.dev" {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if _, err := cl.NetRelease([]string{"go.dev"}); err != nil {
		t.Fatal(err)
	}
	res, err := cl.PRCreate(PRRequest{Branch: "feat/x", Title: "t", Body: "b"})
	if err != nil || res.URL == "" {
		t.Fatalf("pr = %+v, %v", res, err)
	}
	bad := NewClient(srv.URL, "wrong")
	if _, err := bad.NetList(); err == nil {
		t.Fatal("wrong token should fail")
	}
}

func TestToolEndpoints(t *testing.T) {
	m, err := access.NewManager(fakeApplier{}, filepathJoinTemp(t, "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	registry := exttool.NewRegistry(false, nil)
	if err := registry.Replace(&exttool.Set{Tools: []exttool.Tool{{
		Name:        "srv__echo",
		Description: "echo",
		Call: func(ctx context.Context, args json.RawMessage) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(args)}}}, nil
		},
	}}}); err != nil {
		t.Fatal(err)
	}
	h := Handler(m, &fakePublisher{}, func(string) {}, registry)

	rec := doJSON(t, h, http.MethodGet, Prefix+"/tool/list", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "srv__echo") {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, h, http.MethodPost, Prefix+"/tool/call",
		ToolCallRequest{Name: "srv__echo", Arguments: json.RawMessage(`{"text":"hi"}`)})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "hi") {
		t.Fatalf("call status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, h, http.MethodPost, Prefix+"/tool/call",
		ToolCallRequest{Name: "srv__missing"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown status=%d body=%s", rec.Code, rec.Body.String())
	}
}
