package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDockerBwrapArgsMasksSecretsAndRuntimeSockets(t *testing.T) {
	home := t.TempDir()
	runtimeDir := filepath.Join(home, "run")
	mk := func(path string, dir bool) {
		t.Helper()
		if dir {
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatal(err)
			}
			return
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{".local/state/opencode", ".local/share/opencode", ".config/opencode", ".cache/opencode", ".claude", ".gemini", ".codex", ".config/quagent", ".ssh"} {
		mk(filepath.Join(home, rel), true)
	}
	mk(filepath.Join(home, ".claude.json"), false)
	mk(filepath.Join(runtimeDir, "bus"), false)
	mk(filepath.Join(runtimeDir, "docker.sock"), false)
	mk(filepath.Join(runtimeDir, "docker-real.sock"), false)
	mk(filepath.Join(runtimeDir, "systemd/notify"), false)
	mk(filepath.Join(runtimeDir, "systemd/private"), false)
	mk(filepath.Join(runtimeDir, "systemd/io.systemd.Manager"), false)
	mk(filepath.Join(runtimeDir, "gnupg"), true)

	env := []string{"HOME=" + home, "XDG_RUNTIME_DIR=" + runtimeDir}
	args, err := dockerBwrapArgs(home, runtimeDir, env, []string{"/srv/agent/bin/dockerd", "--host=unix:///x"})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, "\n")
	if args[0] != "--dev-bind" || args[1] != "/" || args[2] != "/" {
		t.Fatalf("args do not start with --dev-bind / /: %v", args[:3])
	}
	if slices.Contains(args, "--unshare-user") {
		t.Error("must not unshare user namespace")
	}
	for _, want := range []string{
		"--unshare-pid",
		"--proc",
		"/proc",
		"--tmpfs\n" + filepath.Join(home, ".local/state/opencode"),
		"--tmpfs\n" + filepath.Join(home, ".local/share/opencode"),
		"--tmpfs\n" + filepath.Join(home, ".config/opencode"),
		"--tmpfs\n" + filepath.Join(home, ".cache/opencode"),
		"--tmpfs\n" + filepath.Join(home, ".ssh"),
		"--ro-bind\n/dev/null\n" + filepath.Join(home, ".claude.json"),
		"--ro-bind\n/dev/null\n" + filepath.Join(runtimeDir, "bus"),
		"--ro-bind\n/dev/null\n" + filepath.Join(runtimeDir, "systemd/private"),
		"--ro-bind\n/dev/null\n" + filepath.Join(runtimeDir, "systemd/io.systemd.Manager"),
		"--tmpfs\n" + filepath.Join(runtimeDir, "gnupg"),
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in args:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, filepath.Join(runtimeDir, "systemd/notify")) {
		t.Error("systemd notify socket must remain visible to dockerd")
	}
	if strings.Contains(joined, "docker-real.sock") {
		t.Error("backend docker socket must not be masked from dockerd")
	}
	// --proc /proc は --dev-bind / / より後ろに置く。
	if strings.Index(joined, "--proc\n/proc") < strings.Index(joined, "--dev-bind\n/\n/") {
		t.Error("--proc /proc must come after --dev-bind / /")
	}
	if !slices.Equal(args[len(args)-2:], []string{"/srv/agent/bin/dockerd", "--host=unix:///x"}) {
		t.Errorf("target command not appended at end: %v", args[len(args)-4:])
	}
}

func TestSubboxRuntimeMaskTargetsMasksBackendSocket(t *testing.T) {
	targets := subboxRuntimeMaskTargets("/run/user/1000")
	var got []string
	for _, t := range targets {
		got = append(got, t.Path)
	}
	if !slices.Contains(got, "/run/user/1000/docker-real.sock") {
		t.Errorf("backend docker socket is not masked: %v", got)
	}
	if slices.Contains(got, "/run/user/1000/docker.sock") {
		t.Errorf("frontend docker socket should remain usable: %v", got)
	}
}
