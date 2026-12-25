package dockerproxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestValidateRequestRejectsPrivileged(t *testing.T) {
	cases := []struct {
		name string
		path string
		body string
		want string
	}{
		{
			name: "privileged",
			path: "/v1.47/containers/create",
			body: `{"Image":"alpine","HostConfig":{"Privileged":true}}`,
			want: "privileged",
		},
		{
			name: "cap-add",
			path: "/v1.47/containers/create",
			body: `{"Image":"alpine","HostConfig":{"CapAdd":["SYS_ADMIN"]}}`,
			want: "cap_add",
		},
		{
			name: "unconfined",
			path: "/v1.47/containers/create",
			body: `{"Image":"alpine","HostConfig":{"SecurityOpt":["seccomp=unconfined"]}}`,
			want: "unconfined",
		},
		{
			name: "devices",
			path: "/v1.47/containers/create",
			body: `{"Image":"alpine","HostConfig":{"Devices":[{"PathOnHost":"/dev/sda"}]}}`,
			want: "devices",
		},
		{
			name: "pid host",
			path: "/v1.47/containers/create",
			body: `{"Image":"alpine","HostConfig":{"PidMode":"host"}}`,
			want: "pidmode",
		},
		{
			name: "bind root",
			path: "/v1.47/containers/create",
			body: `{"Image":"alpine","HostConfig":{"Binds":["/:/host"]}}`,
			want: "ルートディレクトリ",
		},
		{
			name: "bind run",
			path: "/v1.47/containers/create",
			body: `{"Image":"alpine","HostConfig":{"Binds":["/run/user/1000/docker-real.sock:/sock"]}}`,
			want: "/run",
		},
		{
			name: "bind var run symlink",
			path: "/v1.47/containers/create",
			body: `{"Image":"alpine","HostConfig":{"Binds":["/var/run/docker-real.sock:/sock"]}}`,
			want: "/run",
		},
		{
			name: "mount var run symlink",
			path: "/v1.47/containers/create",
			body: `{"Image":"alpine","HostConfig":{"Mounts":[{"Type":"bind","Source":"/var/run/docker-real.sock","Target":"/sock"}]}}`,
			want: "/run",
		},
		{
			name: "mount root",
			path: "/v1.47/containers/create",
			body: `{"Image":"alpine","HostConfig":{"Mounts":[{"Type":"bind","Source":"/","Target":"/host"}]}}`,
			want: "ルートディレクトリ",
		},
		{
			name: "volume bind",
			path: "/v1.47/volumes/create",
			body: `{"Name":"v","Driver":"local","DriverOpts":{"o":"bind","device":"/run/user/1000/docker-real.sock"}}`,
			want: "/run",
		},
		{
			name: "volume var run symlink",
			path: "/v1.47/volumes/create",
			body: `{"Name":"v","Driver":"local","DriverOpts":{"o":"bind","device":"/var/run/docker-real.sock"}}`,
			want: "/run",
		},
		{
			name: "exec privileged",
			path: "/v1.47/containers/abc/exec",
			body: `{"Cmd":["sh"],"Privileged":true}`,
			want: "privileged",
		},
		{
			name: "plugin api",
			path: "/v1.47/plugins/pull",
			body: `{}`,
			want: "許可されていない",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			err := ValidateRequest(req)
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want)) {
				t.Fatalf("ValidateRequest() error = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestValidateRequestAllowsNormalContainer(t *testing.T) {
	body := `{
		"Image":"golang:latest",
		"Cmd":["go","test","./..."],
		"HostConfig":{
			"Binds":["/work:/work"],
			"Mounts":[{"Type":"bind","Source":"/work","Target":"/work"}],
			"NetworkMode":"host",
			"Privileged":false,
			"CapDrop":["ALL"],
			"SecurityOpt":["no-new-privileges"]
		}
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1.47/containers/create?name=test", strings.NewReader(body))
	if err := ValidateRequest(req); err != nil {
		t.Fatalf("ValidateRequest() error = %v", err)
	}
	got, _ := io.ReadAll(req.Body)
	if string(got) != body {
		t.Errorf("body was not restored: %q", got)
	}
}

func TestProxyForwardsAllowedAndBlocksDenied(t *testing.T) {
	backend := filepath.Join(t.TempDir(), "docker.sock")
	l, err := net.Listen("unix", backend)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		body, _ := io.ReadAll(r.Body)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"path": r.URL.Path, "method": r.Method, "body": string(body),
		})
	})}
	go srv.Serve(l)
	defer srv.Close()

	front := httptest.NewServer(NewHandler(backend))
	defer front.Close()

	// 許可される通常リクエストは backend に届く。
	req, _ := http.NewRequest(http.MethodPost, front.URL+"/v1.47/containers/create",
		bytes.NewBufferString(`{"Image":"alpine","HostConfig":{"Binds":["/work:/work"]}}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if calls.Load() != 1 {
		t.Fatalf("backend calls = %d, want 1", calls.Load())
	}

	// privileged は backend に届かず 403。
	req, _ = http.NewRequest(http.MethodPost, front.URL+"/v1.47/containers/create",
		bytes.NewBufferString(`{"Image":"alpine","HostConfig":{"Privileged":true}}`))
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("privileged status = %d, want 403", resp.StatusCode)
	}
	if calls.Load() != 1 {
		t.Fatalf("privileged request reached backend (calls = %d)", calls.Load())
	}

	// GET /version も通る。
	resp2, err := http.Get(front.URL + "/v1.47/version")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || calls.Load() != 2 {
		t.Fatalf("version status = %d calls = %d", resp2.StatusCode, calls.Load())
	}
}

// TestValidateRequestRejectsSymlinkBypass は、/run 等へのシンボリックリンクを
// 経由した bind/mount を拒否することを確かめる。
func TestValidateRequestRejectsSymlinkBypass(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(root, "runlink")
	if err := os.Symlink("/run", link); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(link, "user", "1000", "docker-real.sock")
	body := `{"Image":"alpine","HostConfig":{"Binds":["` + target + `:/sock"]}}`
	req := httptest.NewRequest(http.MethodPost, "/v1.47/containers/create", strings.NewReader(body))
	if err := ValidateRequest(req); err == nil || !strings.Contains(err.Error(), "/run") {
		t.Fatalf("ValidateRequest() error = %v, want /run rejection for symlink path", err)
	}
}
