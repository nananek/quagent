package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// DockerBwrapCommand は rootlesskit の子で dockerd を bwrap の内側に
// 閉じ込める隠しサブコマンド名。
const DockerBwrapCommand = "__dockerd_bwrap"

// BwrapPath は bubblewrap のパス。テストで差し替えられる。
var BwrapPath = "/usr/bin/bwrap"

// RunDockerBwrap は rootlesskit の子 (userns 内の root) から呼ばれ、
// mount / PID 名前空間と機密パスのマスクを作ってから dockerd を起動する。
func RunDockerBwrap(argv []string) error {
	if len(argv) > 0 && argv[0] == "--" {
		argv = argv[1:]
	}
	if len(argv) == 0 {
		return errors.New("起動するコマンドが無い")
	}
	home := os.Getenv("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		return errors.New("XDG_RUNTIME_DIR が無い")
	}
	args, err := dockerBwrapArgs(home, runtimeDir, os.Environ(), argv)
	if err != nil {
		return err
	}
	return syscall.Exec(BwrapPath, append([]string{BwrapPath}, args...), os.Environ())
}

func dockerBwrapArgs(home, runtimeDir string, env []string, target []string) ([]string, error) {
	if len(target) == 0 {
		return nil, errors.New("起動するコマンドが無い")
	}
	var targets []maskTarget
	targets = append(targets, SensitiveMaskTargets(home, env)...)
	if home != "" {
		targets = append(targets, maskTarget{Path: filepath.Join(home, ".ssh"), Dir: true})
	}
	targets = append(targets, dockerBwrapRuntimeMaskTargets(runtimeDir)...)
	targets = dedupeMaskTargets(targets)

	// --dev-bind / / を先に通し、その上にマスクを被せる。--proc /proc は
	// 必ずその後で行う (先に置くと --dev-bind / / に上書きされる)。
	args := []string{"--dev-bind", "/", "/"}
	for _, t := range targets {
		if t.Path == "" {
			continue
		}
		st, err := os.Lstat(t.Path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if t.Dir {
					args = append(args, "--tmpfs", t.Path)
				}
				continue
			}
			if errors.Is(err, os.ErrPermission) {
				continue
			}
			return nil, fmt.Errorf("bwrap mask 対象を確認できない (%s): %w", t.Path, err)
		}
		if st.IsDir() {
			args = append(args, "--tmpfs", t.Path)
		} else {
			args = append(args, "--ro-bind", "/dev/null", t.Path)
		}
	}
	args = append(args,
		"--unshare-pid",
		"--unshare-ipc",
		"--die-with-parent",
		"--proc", "/proc",
		"--",
	)
	args = append(args, target...)
	return args, nil
}

func dockerBwrapRuntimeMaskTargets(runtimeDir string) []maskTarget {
	if runtimeDir == "" {
		return nil
	}
	out := []maskTarget{
		{Path: filepath.Join(runtimeDir, "bus")},
		{Path: filepath.Join(runtimeDir, "gnupg"), Dir: true},
		{Path: filepath.Join(runtimeDir, "varlink"), Dir: true},
		{Path: filepath.Join(runtimeDir, "p11-kit"), Dir: true},
		{Path: "/run/dbus/system_bus_socket"},
		{Path: "/run/systemd/private"},
	}
	// systemd の notify socket は dockerd が起動完了通知に使うので残し、
	// それ以外の user manager の窓口は隠す。
	dir := filepath.Join(runtimeDir, "systemd")
	entries, err := os.ReadDir(dir)
	if err == nil {
		for _, e := range entries {
			if e.Name() == "notify" {
				continue
			}
			out = append(out, maskTarget{Path: filepath.Join(dir, e.Name()), Dir: e.IsDir()})
		}
	}
	return out
}
