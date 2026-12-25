package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestMaskSensitivePaths_Empty(t *testing.T) {
	if err := MaskSensitivePaths("", []string{".claude"}); err != nil {
		t.Fatalf("expected nil for empty home, got: %v", err)
	}
	if err := MaskSensitivePaths("/some/path", nil); err != nil {
		t.Fatalf("expected nil for nil paths, got: %v", err)
	}
	if err := MaskSensitivePaths("/some/path", []string{""}); err != nil {
		t.Fatalf("expected nil for empty element, got: %v", err)
	}
}

func TestMaskSensitivePaths_NonExistent(t *testing.T) {
	dir := t.TempDir()
	if err := MaskSensitivePaths(dir, []string{"nonexistent_dir", "nonexistent_file"}); err != nil {
		t.Fatalf("expected no error for non-existent paths, got: %v", err)
	}
}

func TestRunSubbox_Empty(t *testing.T) {
	if err := RunSubbox(nil); err == nil {
		t.Errorf("expected error for nil argv")
	}
	if err := RunSubbox([]string{"--"}); err == nil {
		t.Errorf("expected error for argv with only '--'")
	}
}

func TestRunSubboxWith_InvalidPolicy(t *testing.T) {
	dir := t.TempDir()
	badJSON := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badJSON, []byte("{invalid json"), 0644); err != nil {
		t.Fatal(err)
	}

	err := RunSubboxWith([]string{"true"}, badJSON)
	if err == nil {
		t.Fatalf("expected error for invalid policy json")
	}
}

func TestRunSubboxWith_CommandNotFound(t *testing.T) {
	dir := t.TempDir()
	disabledJSON := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(disabledJSON, []byte(`{"enabled":false}`), 0644); err != nil {
		t.Fatal(err)
	}

	err := RunSubboxWith([]string{"nonexistent_command_123456789"}, disabledJSON)
	if err == nil {
		t.Fatalf("expected error for non-existent command")
	}
}

func TestSensitiveMaskTargets_IncludesXDGAndOpenCodeDB(t *testing.T) {
	home := "/srv/agent-home"
	env := []string{
		"HOME=" + home,
		"XDG_STATE_HOME=/custom/state",
		"XDG_DATA_HOME=/custom/data",
		"XDG_CONFIG_HOME=/custom/config",
		"XDG_CACHE_HOME=/custom/cache",
		"OPENCODE_DB=/custom/db/secret.db",
		"OPENCODE_CONFIG=/custom/opencode.json",
		"OPENCODE_CONFIG_DIR=/custom/cfgdir",
	}
	targets := SensitiveMaskTargets(home, env)
	want := []string{
		"/custom/state/opencode",
		"/custom/data/opencode",
		"/custom/config/opencode",
		"/custom/cache/opencode",
		"/custom/db/secret.db",
		"/custom/db/secret.db-wal",
		"/custom/db/secret.db-shm",
		"/custom/opencode.json",
		"/custom/cfgdir",
		home + "/.local/state/opencode",
		home + "/.local/share/opencode",
		home + "/.config/opencode",
		home + "/.cache/opencode",
		home + "/.config/quagent",
		home + "/.quagent/remote-token",
		home + "/.claude",
		home + "/.gemini",
		home + "/.codex",
		home + "/.claude.json",
	}
	seen := map[string]bool{}
	for _, tgt := range targets {
		seen[tgt.Path] = true
	}
	for _, p := range want {
		if !seen[p] {
			t.Errorf("mask target %q is missing (got %+v)", p, targets)
		}
	}
	for _, tgt := range targets {
		if strings.Contains(tgt.Path, ".ssh") {
			t.Errorf(".ssh must not be masked: %+v", targets)
		}
	}
}

func TestSensitiveMaskTargets_DedupesNested(t *testing.T) {
	home := "/srv/agent-home"
	env := []string{
		"HOME=" + home,
		"OPENCODE_DB=" + home + "/.local/state/opencode/opencode.db",
	}
	targets := SensitiveMaskTargets(home, env)
	for _, tgt := range targets {
		if strings.HasSuffix(tgt.Path, "opencode.db") {
			t.Errorf("DB under already masked directory should be dropped: %+v", targets)
		}
	}
}

func TestSubboxEnv_AllowlistAndNoSecrets(t *testing.T) {
	env := []string{
		"HOME=/srv/agent-home",
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"OPENCODE_PASSWORD=secret",
		"OPENCODE_CONFIG_CONTENT=secret",
		"ANTHROPIC_API_KEY=secret",
		"XDG_STATE_HOME=/evil/state",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus",
		"GOPROXY=http://127.0.0.1:51337/go,direct",
		"NODE_EXTRA_CA_CERTS=/etc/ssl/test.crt",
		"XDG_RUNTIME_DIR=/run/user/1000",
		"USER=agent",
		"LANG=en_US.UTF-8",
	}
	got := envMap(subboxEnv(env, "/srv/agent-home", "/run/user/1000"))
	for _, secret := range []string{"OPENCODE_PASSWORD", "OPENCODE_CONFIG_CONTENT", "ANTHROPIC_API_KEY", "DBUS_SESSION_BUS_ADDRESS"} {
		if _, ok := got[secret]; ok {
			t.Errorf("secret env %s must not be inherited", secret)
		}
	}
	for k, want := range map[string]string{
		"PATH":                  "/usr/local/bin:/usr/bin:/bin",
		"GOPROXY":               "http://127.0.0.1:51337/go,direct",
		"NODE_EXTRA_CA_CERTS":   "/etc/ssl/test.crt",
		"SHELL":                 "/bin/bash",
		"XDG_RUNTIME_DIR":       "/run/user/1000",
		"HOME":                  "/srv/agent-home",
		"QUAGENT_SUBBOX_ACTIVE": "1",
	} {
		if got[k] != want {
			t.Errorf("%s = %q, want %q", k, got[k], want)
		}
	}
	if got["XDG_STATE_HOME"] == "/evil/state" {
		t.Errorf("XDG_STATE_HOME override must not be inherited into subbox env")
	}
	if !strings.Contains(got["XDG_STATE_HOME"], "quagent-subbox") {
		t.Errorf("XDG_STATE_HOME should point to a subbox-private directory: %q", got["XDG_STATE_HOME"])
	}
}

func TestSubboxLandlockPaths_DoesNotAllowBroadHome(t *testing.T) {
	home := "/srv/agent-home"
	read, write := subboxLandlockPaths(home, "/run/user/1000")
	for _, p := range append(append([]string{}, read...), write...) {
		if p == home {
			t.Errorf("home itself must not be in the allowlist: %+v", p)
		}
		for _, secret := range []string{".local/state/opencode", ".local/share/opencode", ".config/opencode", ".claude"} {
			if strings.HasPrefix(p, filepath.Join(home, secret)) {
				t.Errorf("sensitive path %q must not be writable/readable via allowlist", p)
			}
		}
	}
}

const exitSkipMountUnsupported = 77

func TestSubboxHelperProcess(t *testing.T) {
	if os.Getenv("QUAGENT_TEST_SUBBOX_HELPER") != "1" {
		return
	}
	// Subprocess called inside new user namespace
	home := os.Getenv("TEST_HOME")
	if home != "" {
		if err := MaskSensitivePaths(home, []string{".gemini", ".claude.json"}); err != nil {
			fmt.Fprintf(os.Stderr, "MaskSensitivePaths failed: %v\n", err)
			// CI 環境（Docker コンテナ内等）で非特権マウントが制限されている場合
			if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EINVAL) {
				os.Exit(exitSkipMountUnsupported)
			}
			os.Exit(2)
		}
		entries, err := os.ReadDir(filepath.Join(home, ".gemini"))
		if err != nil {
			fmt.Fprintf(os.Stderr, "ReadDir failed: %v\n", err)
			os.Exit(5)
		}
		if len(entries) != 0 {
			fmt.Fprintf(os.Stderr, "expected empty entries in masked dir, got %d items\n", len(entries))
			os.Exit(3)
		}
		st, err := os.Stat(filepath.Join(home, ".claude.json"))
		if err != nil || st.Size() != 0 {
			fmt.Fprintf(os.Stderr, "expected empty claude.json, got size %d (err: %v)\n", st.Size(), err)
			os.Exit(4)
		}
	}
	os.Exit(0)
}

func TestRunSubbox_ForkNamespace(t *testing.T) {
	// Test spawning inside CLONE_NEWUSER and CLONE_NEWNS
	dir := t.TempDir()
	geminiDir := filepath.Join(dir, ".gemini")
	if err := os.MkdirAll(geminiDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(geminiDir, "token.txt"), []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	claudeFile := filepath.Join(dir, ".claude.json")
	if err := os.WriteFile(claudeFile, []byte("token"), 0600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestSubboxHelperProcess$")
	cmd.Env = append(os.Environ(), "QUAGENT_TEST_SUBBOX_HELPER=1", "TEST_HOME="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{
			{ContainerID: 0, HostID: os.Getuid(), Size: 1},
		},
		GidMappings: []syscall.SysProcIDMap{
			{ContainerID: 0, HostID: os.Getgid(), Size: 1},
		},
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if ee.ExitCode() == exitSkipMountUnsupported {
				t.Skipf("skipping: unprivileged mount is not permitted in this environment (CI/container): %s", strings.TrimSpace(string(out)))
			}
		}
		// ホストで CLONE_NEWUSER 自体が制限されている環境（Ubuntu 24.04 AppArmor 等）
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			t.Skipf("skipping: unprivileged user namespace is not permitted: %v", err)
		}
		t.Fatalf("subbox helper execution failed: %v, output: %s", err, string(out))
	}
}

func TestSensitiveAgentConfigPaths_ExcludesSSH(t *testing.T) {
	for _, p := range SensitiveAgentConfigPaths {
		if p == ".ssh" {
			t.Errorf("SensitiveAgentConfigPaths に .ssh を含めてはならない (コミット署名用の捨て鍵 quagent-mark にアクセスできなくなる)")
		}
	}
}

func TestSubboxNamespaceHelper(t *testing.T) {
	if os.Getenv("QUAGENT_TEST_SUBBOX_NS_HELPER") != "1" {
		t.Skip("サブプロセス専用")
	}
	policy := os.Getenv("TEST_SUBBOX_POLICY")
	script := os.Getenv("TEST_SUBBOX_SCRIPT")
	if err := RunSubboxWith([]string{"--", "/bin/sh", "-c", script}, policy); err != nil {
		fmt.Fprintln(os.Stderr, "RunSubboxWith:", err)
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			os.Exit(exitSkipMountUnsupported)
		}
		os.Exit(2)
	}
	os.Exit(0)
}

func TestSubboxMasksSecretsAndEnvironment(t *testing.T) {
	home := t.TempDir()
	runtimeDir := filepath.Join(home, "run")
	writeFile := func(path, data string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(filepath.Join(home, ".local/state/opencode/service.json"), `{"password":"secret"}`, 0o600)
	writeFile(filepath.Join(home, ".local/share/opencode/opencode.db"), "secret-db", 0o600)
	writeFile(filepath.Join(home, ".config/opencode/service.json"), "secret-config", 0o600)
	writeFile(filepath.Join(home, ".claude/token"), "secret-claude", 0o600)
	writeFile(filepath.Join(home, ".ssh/quagent-mark"), "allowed-signing-key", 0o600)
	writeFile(filepath.Join(home, "xdg-state/opencode/service.json"), "secret-xdg", 0o600)
	writeFile(filepath.Join(home, "custom/opencode.db"), "secret-custom-db", 0o600)
	writeFile(filepath.Join(runtimeDir, "bus"), "secret-bus", 0o660)

	dir := t.TempDir()
	policyFile := filepath.Join(dir, "policy.json")
	b, _ := Default().JSON()
	if err := os.WriteFile(policyFile, b, 0o644); err != nil {
		t.Fatal(err)
	}
	// 親側の PID は新しい PID 名前空間からは見えない。
	script := `
set -e
if [ -s "$HOME/.local/state/opencode/service.json" ]; then echo leaked-state; exit 10; fi
if [ -s "$HOME/.local/share/opencode/opencode.db" ]; then echo leaked-db; exit 11; fi
if [ -s "$HOME/.config/opencode/service.json" ]; then echo leaked-config; exit 12; fi
if [ -s "$HOME/.claude/token" ]; then echo leaked-claude; exit 13; fi
if [ -s "$HOME/xdg-state/opencode/service.json" ]; then echo leaked-xdg; exit 14; fi
if [ -s "$HOME/custom/opencode.db" ]; then echo leaked-db-env; exit 15; fi
if [ -n "${OPENCODE_PASSWORD+x}" ]; then echo leaked-env; exit 16; fi
if [ -s "$HOME/run/bus" ]; then echo leaked-bus; exit 17; fi
if [ ! -r "$HOME/.ssh/quagent-mark" ]; then echo missing-key; exit 18; fi
if [ "$(cat "$HOME/.ssh/quagent-mark")" != "allowed-signing-key" ]; then echo bad-key; exit 19; fi
if [ -e "/proc/PARENT_PID_PLACEHOLDER" ]; then echo leaked-proc; exit 20; fi
echo subbox-ok
`
	script = strings.ReplaceAll(script, "PARENT_PID_PLACEHOLDER", fmt.Sprint(os.Getpid()))
	cmd := exec.Command(os.Args[0], "-test.run=^TestSubboxNamespaceHelper$")
	cmd.Env = append(os.Environ(),
		"QUAGENT_TEST_SUBBOX_NS_HELPER=1",
		"QUAGENT_SUBBOX_NS=1",
		"QUAGENT_SUBBOX_NEW_NS=1",
		"QUAGENT_SUBBOX_HOME="+home,
		"QUAGENT_SUBBOX_RUNTIME_DIR="+runtimeDir,
		"TEST_SUBBOX_POLICY="+policyFile,
		"TEST_SUBBOX_SCRIPT="+script,
		"HOME="+home,
		"XDG_RUNTIME_DIR="+runtimeDir,
		"XDG_STATE_HOME="+filepath.Join(home, "xdg-state"),
		"OPENCODE_DB="+filepath.Join(home, "custom/opencode.db"),
		"OPENCODE_PASSWORD=super-secret",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS | syscall.CLONE_NEWPID,
		UidMappings: []syscall.SysProcIDMap{
			{ContainerID: 0, HostID: os.Getuid(), Size: 1},
		},
		GidMappings: []syscall.SysProcIDMap{
			{ContainerID: 0, HostID: os.Getgid(), Size: 1},
		},
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == exitSkipMountUnsupported {
			t.Skipf("unprivileged namespaces or proc mount not permitted in this environment: %s", strings.TrimSpace(string(out)))
		}
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			t.Skipf("unprivileged namespaces not permitted: %v", err)
		}
		t.Fatalf("subbox helper failed: %v: %s", err, out)
	}
	if !strings.Contains(string(out), "subbox-ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
