package hub

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/image"
)

// このファイルは JSON リクエスト本文の読み取り方の現状を固定する。
// サイズ上限・未知フィールド拒否・末尾データ拒否への統一前の挙動を記録し、
// 改修時にどのハンドラの受理範囲が変わるかを差分で見えるようにする。

func assertCharacterizationBody(t *testing.T, got []byte, want string) {
	t.Helper()
	if string(got) != want {
		t.Errorf("応答本文 = %q, want %q", got, want)
	}
}

// TestJSONBodyCharacterizationLaunch は handleLaunch の本文の受理範囲を固定する。
// 現状は上限、未知フィールド拒否、末尾データ拒否のすべてがある。
func TestJSONBodyCharacterizationLaunch(t *testing.T) {
	fake := &fakeLaunchProcess{}
	s := newLaunchTestServer(t, fake, []string{"github.com"})
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	oc := operatorClient(t, ts)

	const valid = `{"urls":["https://github.com/org/repo.git"]}`
	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantBody   string
	}{
		{"normal-minimal", valid, http.StatusAccepted, ""},
		{"unknown-field", `{"urls":["https://github.com/org/repo.git"],"bogus":1}`, http.StatusBadRequest, "リクエストを読めない\n"},
		{"trailing-data", valid + ` {}`, http.StatusBadRequest, "リクエストを読めない\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := fake.calls.Load()
			resp, body := postLaunch(t, oc, ts.URL, tc.body, nil)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("POST /api/launch = %d, want %d: %s", resp.StatusCode, tc.wantStatus, body)
			}
			if tc.wantStatus != http.StatusAccepted {
				assertCharacterizationBody(t, body, tc.wantBody)
				if got := fake.calls.Load(); got != before {
					t.Errorf("拒否したのに起動関数が呼ばれた: %d -> %d", before, got)
				}
				return
			}
			var lr launchResponse
			if err := json.Unmarshal(body, &lr); err != nil {
				t.Fatalf("応答を読めない: %v (%s)", err, body)
			}
			if !strings.HasPrefix(lr.ID, launchIDPrefix) || lr.State != StartupStateStarting ||
				lr.StartupURL != "/api/startup/"+lr.ID {
				t.Errorf("応答 = %+v", lr)
			}
			if got := fake.calls.Load(); got != before+1 {
				t.Errorf("起動関数の呼び出し回数 = %d, want %d", got, before+1)
			}
		})
	}
}

// TestJSONBodyCharacterizationApprovalDecision は handleApprovalDecision の本文の
// 受理範囲を固定する。未知フィールドも末尾データも拒否する。
func TestJSONBodyCharacterizationApprovalDecision(t *testing.T) {
	shortenMCPTimeout(t, time.Minute)
	s := newOperatorTestServer(t, testOperatorAuth(t))
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	rc := loginOperator(t, ts)

	newPending := func(t *testing.T) string {
		t.Helper()
		p := s.approvals.beginMCPApproval("launch", "token-a", "起動の依頼", nil)
		return p.ID()
	}

	cases := []struct {
		name       string
		body       func(id string) string
		needID     bool
		wantStatus int
		wantBody   string
	}{
		{
			name:       "normal-minimal",
			body:       func(id string) string { return `{"id":"` + id + `","status":"approved"}` },
			needID:     true,
			wantStatus: http.StatusOK,
			wantBody:   "{\"ok\":true}\n",
		},
		{
			name:       "unknown-field",
			body:       func(string) string { return `{"id":"missing-approval","status":"approved","bogus":1}` },
			wantStatus: http.StatusBadRequest,
			wantBody:   "リクエストを読めない\n",
		},
		{
			// 末尾データは拒否され、判断は受理されない。
			name:       "trailing-data",
			body:       func(id string) string { return `{"id":"` + id + `","status":"approved"} {}` },
			needID:     true,
			wantStatus: http.StatusBadRequest,
			wantBody:   "リクエストを読めない\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := "missing-approval"
			if tc.needID {
				id = newPending(t)
			}
			resp, body := postJSON(t, rc, ts.URL+"/api/approvals/decide", []byte(tc.body(id)), nil)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("POST /api/approvals/decide = %d, want %d: %s", resp.StatusCode, tc.wantStatus, body)
			}
			assertCharacterizationBody(t, body, tc.wantBody)
		})
	}
}

// TestJSONBodyCharacterizationImageBuild は handleImageBuild の本文の受理範囲を
// 固定する。未知フィールドも末尾データも拒否する。
func TestJSONBodyCharacterizationImageBuild(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantBody   string
	}{
		{"normal-minimal", `{"recipe":"arch"}`, http.StatusAccepted, ""},
		{"unknown-field", `{"recipe":"arch","bogus":1}`, http.StatusBadRequest, "リクエストを読めない\n"},
		{"trailing-data", `{"recipe":"arch"} {}`, http.StatusBadRequest, "リクエストを読めない\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newImagesTestServer(t)
			release := make(chan struct{})
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
			})
			s.cfg.ImageBuild = func(r image.Recipe, _ image.BuildOpts, _ io.Writer) (image.Image, error) {
				<-release
				return image.Image{Recipe: r.Name}, nil
			}
			ts := httptest.NewServer(s.routes())
			defer ts.Close()
			rc := loginOperator(t, ts)

			resp, body := postJSON(t, rc, ts.URL+"/api/images/build", []byte(tc.body), nil)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("POST /api/images/build = %d, want %d: %s", resp.StatusCode, tc.wantStatus, body)
			}
			if tc.wantStatus != http.StatusAccepted {
				assertCharacterizationBody(t, body, tc.wantBody)
				if s.imageBuildRunning() {
					t.Error("拒否したのに焼き込みが実行中になった")
				}
				return
			}
			var info imageBuildInfo
			if err := json.Unmarshal(body, &info); err != nil {
				t.Fatalf("応答を読めない: %v (%s)", err, body)
			}
			if !info.Running || info.State != imageBuildRunning || info.Recipe != "arch" || info.Log != "" {
				t.Errorf("応答 = %+v", info)
			}
			close(release)
			waitRegistered(t, "焼き込みの完了", func() bool {
				return !s.imageBuildRunning()
			})
		})
	}
}

// TestJSONBodyCharacterizationImageRemove は handleImageRemove の本文の受理範囲を
// 固定する。未知フィールドも末尾データも拒否する。
func TestJSONBodyCharacterizationImageRemove(t *testing.T) {
	const oldName = "base-arch-20260101-120000.qcow2"
	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantBody   string
	}{
		{"normal-minimal", `{"name":"` + oldName + `"}`, http.StatusOK, "{\"ok\":true}\n"},
		{"unknown-field", `{"name":"` + oldName + `","bogus":1}`, http.StatusBadRequest, "リクエストを読めない\n"},
		{"trailing-data", `{"name":"` + oldName + `"} {}`, http.StatusBadRequest, "リクエストを読めない\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newImagesTestServer(t)
			writeTestImage(t, oldName, 1024)
			writeTestImage(t, "base-arch-20260201-120000.qcow2", 2048)
			ts := httptest.NewServer(s.routes())
			defer ts.Close()
			rc := loginOperator(t, ts)

			resp, body := postJSON(t, rc, ts.URL+"/api/images/remove", []byte(tc.body), nil)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("POST /api/images/remove = %d, want %d: %s", resp.StatusCode, tc.wantStatus, body)
			}
			assertCharacterizationBody(t, body, tc.wantBody)
		})
	}
}

// TestJSONBodyCharacterizationMCPTokenIssue は MCP トークン発行の本文の受理範囲を
// 固定する。未知フィールドも末尾データも拒否する。
func TestJSONBodyCharacterizationMCPTokenIssue(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantBody   string
	}{
		{"normal-minimal", `{"name":"開発用 PC"}`, http.StatusOK, ""},
		{"unknown-field", `{"name":"開発用 PC","bogus":1}`, http.StatusBadRequest, "リクエストを読めない\n"},
		{"trailing-data", `{"name":"開発用 PC"} {}`, http.StatusBadRequest, "リクエストを読めない\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newPasskeyTestServer(t)
			ts := httptest.NewServer(s.routes())
			defer ts.Close()
			rc := loginOperator(t, ts)

			resp, body := postJSON(t, rc, ts.URL+"/api/mcp-tokens", []byte(tc.body), nil)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("POST /api/mcp-tokens = %d, want %d: %s", resp.StatusCode, tc.wantStatus, body)
			}
			if tc.wantStatus != http.StatusOK {
				assertCharacterizationBody(t, body, tc.wantBody)
				return
			}
			var issued struct {
				Token     string `json:"token"`
				ID        string `json:"id"`
				Name      string `json:"name"`
				Prefix    string `json:"prefix"`
				CreatedAt string `json:"created_at"`
			}
			if err := json.Unmarshal(body, &issued); err != nil {
				t.Fatalf("応答を読めない: %v (%s)", err, body)
			}
			if !strings.HasPrefix(issued.Token, mcpTokenPrefix) || issued.ID == "" ||
				issued.Name != "開発用 PC" || issued.Prefix == "" || issued.CreatedAt == "" {
				t.Errorf("発行の応答 = %+v", issued)
			}
		})
	}
}

// TestJSONBodyCharacterizationMCPTokenRevoke は MCP トークン失効の本文の受理範囲を
// 固定する。未知フィールドも末尾データも拒否する。
func TestJSONBodyCharacterizationMCPTokenRevoke(t *testing.T) {
	cases := []struct {
		name       string
		body       func(id string) string
		wantStatus int
		wantBody   string
	}{
		{"normal-minimal", func(id string) string { return `{"id":"` + id + `"}` }, http.StatusOK, "{\"ok\":true}\n"},
		{"unknown-field", func(id string) string { return `{"id":"` + id + `","bogus":1}` }, http.StatusBadRequest, "リクエストを読めない\n"},
		{"trailing-data", func(id string) string { return `{"id":"` + id + `"} {}` }, http.StatusBadRequest, "リクエストを読めない\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newPasskeyTestServer(t)
			ts := httptest.NewServer(s.routes())
			defer ts.Close()
			rc := loginOperator(t, ts)

			store, err := s.loadMCPTokenStore()
			if err != nil {
				t.Fatal(err)
			}
			_, info, err := store.issue("開発用 PC")
			if err != nil {
				t.Fatal(err)
			}

			resp, body := postJSON(t, rc, ts.URL+"/api/mcp-tokens/revoke", []byte(tc.body(info.ID)), nil)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("POST /api/mcp-tokens/revoke = %d, want %d: %s", resp.StatusCode, tc.wantStatus, body)
			}
			assertCharacterizationBody(t, body, tc.wantBody)
		})
	}
}

func passkeyCharacterizationID(t *testing.T, ts *httptest.Server, rc *http.Client) string {
	t.Helper()
	auth := newTestAuthenticator(t)
	registerTestPasskey(t, ts.URL, rc, auth)
	return b64url(auth.credID)
}

// TestJSONBodyCharacterizationPasskeyDelete は handlePasskeyDelete の本文の受理範囲を
// 固定する。未知フィールドも末尾データも拒否する。
func TestJSONBodyCharacterizationPasskeyDelete(t *testing.T) {
	cases := []struct {
		name       string
		body       func(id string) string
		wantStatus int
		wantBody   string
	}{
		{"normal-minimal", func(id string) string { return `{"id":"` + id + `"}` }, http.StatusOK, "{\"ok\":true}\n"},
		{"unknown-field", func(id string) string { return `{"id":"` + id + `","bogus":1}` }, http.StatusBadRequest, "リクエストを読めない\n"},
		{"trailing-data", func(id string) string { return `{"id":"` + id + `"} {}` }, http.StatusBadRequest, "リクエストを読めない\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newPasskeyTestServer(t)
			ts := httptest.NewServer(s.routes())
			defer ts.Close()
			rc := loginOperator(t, ts)
			id := passkeyCharacterizationID(t, ts, rc)

			resp, body := postJSON(t, rc, ts.URL+"/api/passkeys/delete", []byte(tc.body(id)), nil)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("POST /api/passkeys/delete = %d, want %d: %s", resp.StatusCode, tc.wantStatus, body)
			}
			assertCharacterizationBody(t, body, tc.wantBody)
		})
	}
}

// TestJSONBodyCharacterizationPasskeyRename は handlePasskeyRename の本文の受理範囲を
// 固定する。未知フィールドも末尾データも拒否する。
func TestJSONBodyCharacterizationPasskeyRename(t *testing.T) {
	cases := []struct {
		name       string
		body       func(id string) string
		wantStatus int
		wantBody   string
	}{
		{"normal-minimal", func(id string) string { return `{"id":"` + id + `","name":"仕事の PC"}` }, http.StatusOK, "{\"ok\":true}\n"},
		{"unknown-field", func(id string) string { return `{"id":"` + id + `","name":"仕事の PC","bogus":1}` }, http.StatusBadRequest, "リクエストを読めない\n"},
		{"trailing-data", func(id string) string { return `{"id":"` + id + `","name":"仕事の PC"} {}` }, http.StatusBadRequest, "リクエストを読めない\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newPasskeyTestServer(t)
			ts := httptest.NewServer(s.routes())
			defer ts.Close()
			rc := loginOperator(t, ts)
			id := passkeyCharacterizationID(t, ts, rc)

			resp, body := postJSON(t, rc, ts.URL+"/api/passkeys/rename", []byte(tc.body(id)), nil)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("POST /api/passkeys/rename = %d, want %d: %s", resp.StatusCode, tc.wantStatus, body)
			}
			assertCharacterizationBody(t, body, tc.wantBody)
		})
	}
}

// TestJSONBodyCharacterizationPasswordLogin は handlePasswordLogin の本文の受理範囲を
// 固定する。未知フィールドも末尾データも拒否され、デコード失敗は 401 になる。
func TestJSONBodyCharacterizationPasswordLogin(t *testing.T) {
	valid := `{"username":"` + testOperatorUsername + `","password":"` + testOperatorPassword + `"}`
	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantBody   string
		wantCookie bool
	}{
		{"normal-minimal", valid, http.StatusOK, "{\"ok\":true}\n", true},
		{"wrong-credentials", `{"username":"` + testOperatorUsername + `","password":"wrong-password"}`, http.StatusUnauthorized, "ユーザー名またはパスワードが違います\n", false},
		{"unknown-field-with-valid-credentials", `{"username":"` + testOperatorUsername + `","password":"` + testOperatorPassword + `","bogus":1}`, http.StatusUnauthorized, "ユーザー名またはパスワードが違います\n", false},
		{"trailing-data-with-valid-credentials", valid + ` {}`, http.StatusUnauthorized, "ユーザー名またはパスワードが違います\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newOperatorTestServer(t, testOperatorAuth(t))
			ts := httptest.NewServer(s.routes())
			defer ts.Close()
			c := newJarClient(t)

			resp, body := postJSON(t, c, ts.URL+passwordLoginPath, []byte(tc.body), nil)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("POST %s = %d, want %d: %s", passwordLoginPath, resp.StatusCode, tc.wantStatus, body)
			}
			assertCharacterizationBody(t, body, tc.wantBody)
			hasCookie := false
			for _, ck := range resp.Cookies() {
				if ck.Name == cookieName && ck.Value != "" {
					hasCookie = true
				}
			}
			if hasCookie != tc.wantCookie {
				t.Errorf("Cookie 発行 = %v, want %v", hasCookie, tc.wantCookie)
			}
		})
	}
}
