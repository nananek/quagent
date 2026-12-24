package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// maskTarget は子プロセスから隠すパス。Dir は無ければ 0700 で作ってから
// 空の tmpfs を被せる (将来そこに作られるファイルも読ませないため)。
type maskTarget struct {
	Path string
	Dir  bool
}

// MaskSensitivePaths は指定ディレクトリ (home) 配下の paths を不可視化する。
// ディレクトリは空の tmpfs でマウントし、通常ファイルは /dev/null をバインドマウントする。
func MaskSensitivePaths(home string, paths []string) error {
	if home == "" {
		return nil
	}
	targets := make([]maskTarget, 0, len(paths))
	for _, rel := range paths {
		if rel == "" {
			continue
		}
		targets = append(targets, maskTarget{Path: filepath.Join(home, rel)})
	}
	return maskTargets(targets, false)
}

// SensitiveMaskTargets はエージェントの子プロセスから隠すパスを、既定の設定
// ディレクトリと XDG_* / OPENCODE_* の上書き先の両方から組み立てる。
func SensitiveMaskTargets(home string, env []string) []maskTarget {
	var out []maskTarget
	add := func(path string, dir bool) {
		if path == "" {
			return
		}
		if !filepath.IsAbs(path) {
			if abs, err := filepath.Abs(path); err == nil {
				path = abs
			}
		}
		out = append(out, maskTarget{Path: filepath.Clean(path), Dir: dir})
	}
	for _, rel := range sensitiveAgentConfigDirs {
		add(filepath.Join(home, rel), true)
	}
	add(filepath.Join(home, ".claude.json"), false)

	e := envMap(env)
	xdgDir := func(name, fallbackRel string) string {
		if v := e[name]; v != "" {
			if !filepath.IsAbs(v) {
				return filepath.Join(home, strings.TrimPrefix(v, "/"))
			}
			return v
		}
		return filepath.Join(home, fallbackRel)
	}
	add(filepath.Join(xdgDir("XDG_CONFIG_HOME", ".config"), "opencode"), true)
	add(filepath.Join(xdgDir("XDG_STATE_HOME", ".local/state"), "opencode"), true)
	add(filepath.Join(xdgDir("XDG_DATA_HOME", ".local/share"), "opencode"), true)
	add(filepath.Join(xdgDir("XDG_CACHE_HOME", ".cache"), "opencode"), true)
	if v := e["OPENCODE_CONFIG_DIR"]; v != "" {
		add(v, true)
	}
	if v := e["OPENCODE_CONFIG"]; v != "" {
		add(v, false)
	}
	if v := e["OPENCODE_DB"]; v != "" {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			add(v+suffix, false)
		}
	}
	return dedupeMaskTargets(out)
}

func dedupeMaskTargets(targets []maskTarget) []maskTarget {
	seen := map[string]bool{}
	var out []maskTarget
	for _, t := range targets {
		if t.Path == "" || t.Path == "/" || seen[t.Path] {
			continue
		}
		seen[t.Path] = true
		out = append(out, t)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if len(out[i].Path) != len(out[j].Path) {
			return len(out[i].Path) < len(out[j].Path)
		}
		return out[i].Path < out[j].Path
	})
	// 既にディレクトリごと隠すパスの下にあるものは個別に被せる必要がない。
	var filtered []maskTarget
	for _, t := range out {
		covered := false
		for _, f := range filtered {
			if !f.Dir {
				continue
			}
			if strings.HasPrefix(t.Path, f.Path+string(filepath.Separator)) {
				covered = true
				break
			}
		}
		if !covered {
			filtered = append(filtered, t)
		}
	}
	return filtered
}

func envMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			m[k] = v
		}
	}
	return m
}

func maskTargets(targets []maskTarget, createDirs bool) error {
	if len(targets) == 0 {
		return nil
	}
	// マウント名前空間が親と共有 (MS_SHARED) されている場合、
	// 非特権でのマウント伝播が拒否されるため、マウント名前空間をプライベート化する。
	_ = syscall.Mount("none", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, "")

	for _, t := range targets {
		target := t.Path
		if target == "" {
			continue
		}
		st, err := os.Stat(target)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if !createDirs || !t.Dir {
					continue
				}
				if err := os.MkdirAll(target, 0o700); err != nil {
					return fmt.Errorf("マスク先を作れない (%s): %w", target, err)
				}
				st, err = os.Stat(target)
				if err != nil {
					return fmt.Errorf("パスの確認に失敗 (%s): %w", target, err)
				}
			} else {
				return fmt.Errorf("パスの確認に失敗 (%s): %w", target, err)
			}
		}
		if st.IsDir() {
			if err := syscall.Mount("tmpfs", target, "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, ""); err != nil {
				return fmt.Errorf("tmpfs のマウントに失敗 (%s): %w", target, err)
			}
		} else {
			if err := syscall.Mount("/dev/null", target, "", syscall.MS_BIND|syscall.MS_RDONLY, ""); err != nil {
				return fmt.Errorf("ファイルのマスキングに失敗 (%s): %w", target, err)
			}
		}
	}
	return nil
}

// subboxRuntimeMaskTargets は子プロセスから隠す実行時ソケット類。systemd user
// manager や gpg-agent に頼まれると subbox の外 (同じ UID) で任意コマンドを
// 起動できてしまうため、Docker の API 窓口 (プロキシ経由) 以外を塞ぐ。
// Docker daemon の実 socket (docker-real.sock) もプロキシを迂回できないよう隠す。
func subboxRuntimeMaskTargets(runtimeDir string) []maskTarget {
	if runtimeDir == "" {
		return nil
	}
	var out []maskTarget
	for _, name := range []string{"bus", "docker-real.sock"} {
		out = append(out, maskTarget{Path: filepath.Join(runtimeDir, name)})
	}
	for _, name := range []string{"systemd", "gnupg", "varlink", "p11-kit", "dockerd-rootless", "docker", "runc"} {
		out = append(out, maskTarget{Path: filepath.Join(runtimeDir, name), Dir: true})
	}
	out = append(out,
		maskTarget{Path: "/run/dbus/system_bus_socket"},
		maskTarget{Path: "/run/systemd/private"},
	)
	return out
}

// subboxEnv は子プロセスの環境変数を allowlist から新しく作る。秘密の環境変数や
// OPENCODE_* 系は継承させない。
func subboxEnv(env []string, home, runtimeDir string) []string {
	e := envMap(env)
	allowedExact := map[string]bool{
		"PATH": true, "TERM": true, "COLORTERM": true, "TERMINFO": true, "TERMINFO_DIRS": true,
		"LANG": true, "TZ": true,
		"DOCKER_HOST": true,

		"GOPROXY": true, "GOPATH": true, "GOCACHE": true, "GOMODCACHE": true,
		"PIP_INDEX_URL": true, "PIP_TRUSTED_HOST": true, "PIP_NO_INPUT": true, "PIP_PROGRESS_BAR": true,
		"NPM_CONFIG_REGISTRY":      true,
		"CARGO_TERM_PROGRESS_WHEN": true,

		"NODE_EXTRA_CA_CERTS": true, "SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
		"CURL_CA_BUNDLE": true, "REQUESTS_CA_BUNDLE": true, "GIT_SSL_CAINFO": true,

		"GIT_EDITOR": true, "GIT_PAGER": true, "GIT_SEQUENCE_EDITOR": true, "GIT_TERMINAL_PROMPT": true,
	}
	out := make([]string, 0, len(e)+8)
	has := map[string]bool{}
	add := func(k, v string) {
		if k == "" {
			return
		}
		if has[k] {
			return
		}
		has[k] = true
		out = append(out, k+"="+v)
	}
	for k, v := range e {
		if allowedExact[k] || strings.HasPrefix(k, "LC_") {
			add(k, v)
		}
	}
	if home != "" {
		add("HOME", home)
	}
	if e["USER"] != "" {
		add("USER", e["USER"])
	}
	if e["LOGNAME"] != "" {
		add("LOGNAME", e["LOGNAME"])
	}
	add("SHELL", "/bin/bash")
	if runtimeDir != "" {
		add("XDG_RUNTIME_DIR", runtimeDir)
	}
	add("TMPDIR", "/tmp")
	// XDG の設定/状態/キャッシュは subbox 専用の書き込み可能な場所に逃がす。
	// opencode の実ディレクトリを指す上書きはここで断つ。
	xdgBase := filepath.Join("/tmp", fmt.Sprintf("quagent-subbox-%d", os.Getuid()))
	add("XDG_CONFIG_HOME", filepath.Join(xdgBase, "config"))
	add("XDG_DATA_HOME", filepath.Join(xdgBase, "data"))
	add("XDG_STATE_HOME", filepath.Join(xdgBase, "state"))
	add("XDG_CACHE_HOME", filepath.Join(xdgBase, "cache"))
	add("QUAGENT_SUBBOX_ACTIVE", "1")
	if !has["PATH"] {
		add("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	}
	if !has["LANG"] {
		add("LANG", "C.UTF-8")
	}
	if !has["TERM"] {
		add("TERM", "xterm-256color")
	}
	if !has["HOME"] {
		add("HOME", "/tmp")
	}
	sort.Strings(out)
	return out
}

// subboxLandlockPaths は subbox で読み書きを許すパスを返す。読み取りは
// システムと必要なホーム配下だけ、書き込みは作業領域とキャッシュだけにする。
func subboxLandlockPaths(home, runtimeDir string) (readPaths, writePaths []string) {
	readPaths = []string{
		"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32",
		"/etc", "/opt", "/var", "/run", "/proc", "/sys", "/dev",
		"/work", "/tmp", "/var/tmp", "/dev/shm",
	}
	writePaths = []string{
		"/work", "/tmp", "/var/tmp", "/dev/shm", "/dev",
	}
	if runtimeDir != "" {
		writePaths = append(writePaths, runtimeDir)
	}
	if home != "" {
		readPaths = append(readPaths,
			filepath.Join(home, ".quagent"),
			filepath.Join(home, ".ssh"),
			filepath.Join(home, ".gitconfig"),
			filepath.Join(home, ".npmrc"),
			filepath.Join(home, ".docker"),
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, "bin"),
			filepath.Join(home, ".cargo"),
			filepath.Join(home, ".config", "git"),
			filepath.Join(home, ".bashrc"),
			filepath.Join(home, ".bash_profile"),
			filepath.Join(home, ".profile"),
			filepath.Join(home, ".bash_logout"),
		)
		writePaths = append(writePaths,
			filepath.Join(home, ".cache"),
			filepath.Join(home, ".cargo"),
			filepath.Join(home, ".npm"),
			filepath.Join(home, "go"),
			filepath.Join(home, ".docker"),
		)
	}
	return readPaths, writePaths
}

func closeInheritedFDs() error {
	const closeRangeCloexec = 4
	if _, _, errno := unix.Syscall(unix.SYS_CLOSE_RANGE, 3, ^uintptr(0), closeRangeCloexec); errno == 0 {
		return nil
	} else if errno != unix.ENOSYS {
		return fmt.Errorf("継承 FD を閉じられない: %w", errno)
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return err
	}
	for _, e := range entries {
		var fd int
		if _, err := fmt.Sscanf(e.Name(), "%d", &fd); err == nil && fd > 2 {
			_ = unix.Close(fd)
		}
	}
	return nil
}

// RunSubbox はサブプロセスのファイルシステム不可視化を行いコマンドを起動する。
// ConfigPath の方針を参照する。
func RunSubbox(argv []string) error {
	return RunSubboxWith(argv, ConfigPath)
}

// RunSubboxWith は方針のパスを指定できる RunSubbox (テスト用)。
func RunSubboxWith(argv []string, path string) error {
	if len(argv) > 0 && argv[0] == "--" {
		argv = argv[1:]
	}
	if len(argv) == 0 {
		return errors.New("起動するコマンドが無い")
	}
	p, err := Load(path)
	if err != nil {
		return err
	}
	if p == nil || !p.On() {
		target := argv[0]
		if !strings.ContainsRune(target, '/') {
			if target, err = exec.LookPath(argv[0]); err != nil {
				return err
			}
		}
		return syscall.Exec(target, argv, os.Environ())
	}

	// 1. 名前空間内にまだ入っていない場合: ユーザー・マウント・PID 名前空間を
	//    新設して再実行する。PID 名前空間を分けることで、子から /proc/<親> を
	//    経由した脱出や environ / メモリ参照をできなくする。
	if os.Getenv("QUAGENT_SUBBOX_NS") != "1" {
		self, err := os.Executable()
		if err != nil {
			return fmt.Errorf("自分のパスを取得できない: %w", err)
		}
		home, _ := os.UserHomeDir()
		runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
		if runtimeDir == "" {
			runtimeDir = fmt.Sprintf("/run/user/%d", os.Getuid())
		}
		subboxArgs := append([]string{LauncherCommandSubbox, "--"}, argv...)
		cmd := exec.Command(self, subboxArgs...)
		cmd.Env = append(os.Environ(),
			"QUAGENT_SUBBOX_NS=1",
			"QUAGENT_SUBBOX_NEW_NS=1",
			"QUAGENT_SUBBOX_HOME="+home,
			"QUAGENT_SUBBOX_RUNTIME_DIR="+runtimeDir,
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
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				os.Exit(ee.ExitCode())
			}
			return err
		}
		return nil
	}

	// 2. 名前空間内: /proc を作り直し、機密パスを隠し、Landlock と seccomp を
	//    かけてから環境変数を差し替えて exec する。Landlock / seccomp は
	//    スレッド単位なので、exec までこのスレッドに固定する。
	runtime.LockOSThread()
	origEnv := os.Environ()
	home := os.Getenv("QUAGENT_SUBBOX_HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	runtimeDir := os.Getenv("QUAGENT_SUBBOX_RUNTIME_DIR")
	if runtimeDir == "" {
		runtimeDir = os.Getenv("XDG_RUNTIME_DIR")
	}
	_ = syscall.Mount("none", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, "")
	if os.Getenv("QUAGENT_SUBBOX_NEW_NS") == "1" {
		if err := unix.Mount("proc", "/proc", "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
			return fmt.Errorf("proc をマウントし直せない: %w", err)
		}
	}
	if p.MaskAgentConfigOn() {
		if err := maskTargets(SensitiveMaskTargets(home, origEnv), true); err != nil {
			return fmt.Errorf("機密パスの不可視化に失敗: %w", err)
		}
		if err := maskTargets(subboxRuntimeMaskTargets(runtimeDir), false); err != nil {
			return fmt.Errorf("実行時ソケットの不可視化に失敗: %w", err)
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("no_new_privs を立てられない: %w", err)
	}
	readPaths, writePaths := subboxLandlockPaths(home, runtimeDir)
	if err := applyLandlockReadWrite(readPaths, writePaths); err != nil {
		return fmt.Errorf("sandbox: %w", err)
	}
	deny, err := p.SubboxDenyNumbers()
	if err != nil {
		return err
	}
	if err := applySeccomp(deny, p.DenyVsockOn()); err != nil {
		return fmt.Errorf("sandbox: %w", err)
	}
	if err := closeInheritedFDs(); err != nil {
		return err
	}
	// エージェント本体の umask 077 を引き継がず、シェルで作るファイルは従来どおりにする。
	unix.Umask(0o022)

	target := argv[0]
	if !strings.ContainsRune(target, '/') {
		if target, err = exec.LookPath(argv[0]); err != nil {
			return err
		}
	}
	return syscall.Exec(target, argv, subboxEnv(origEnv, home, runtimeDir))
}
