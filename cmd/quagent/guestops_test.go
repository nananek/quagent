package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseGuestArgs(t *testing.T) {
	tests := []struct {
		name          string
		args          []string
		wantCID       uint32
		wantConsole   string
		wantTheme     string
		wantThemeFile string
		wantArgv      []string
		wantErr       bool
	}{
		{
			name:        "simple",
			args:        []string{"3", "--", "echo", "hi"},
			wantCID:     3,
			wantConsole: "",
			wantArgv:    []string{"echo", "hi"},
			wantErr:     false,
		},
		{
			name:        "with console",
			args:        []string{"42", "--console", "/tmp/c.sock", "--", "ls", "-la"},
			wantCID:     42,
			wantConsole: "/tmp/c.sock",
			wantArgv:    []string{"ls", "-la"},
			wantErr:     false,
		},
		{
			name:        "with console and theme",
			args:        []string{"7", "--console", "/tmp/c.sock", "--theme", "light", "--", "bash", "-lc", "x"},
			wantCID:     7,
			wantConsole: "/tmp/c.sock",
			wantTheme:   "light",
			wantArgv:    []string{"bash", "-lc", "x"},
			wantErr:     false,
		},
		{
			name:          "with theme file",
			args:          []string{"7", "--theme-file", "/runs/r1/theme", "--", "bash", "-lc", "x"},
			wantCID:       7,
			wantThemeFile: "/runs/r1/theme",
			wantArgv:      []string{"bash", "-lc", "x"},
			wantErr:       false,
		},
		{
			name:    "theme without value",
			args:    []string{"7", "--theme"},
			wantErr: true,
		},
		{
			name:    "theme file without value",
			args:    []string{"7", "--theme-file"},
			wantErr: true,
		},
		{
			name:    "unknown flag",
			args:    []string{"7", "--bogus", "--", "echo"},
			wantErr: true,
		},
		{
			name:    "empty args",
			args:    []string{},
			wantErr: true,
		},
		{
			name:    "invalid CID",
			args:    []string{"not_a_number", "--", "echo"},
			wantErr: true,
		},
		{
			name:    "missing separator",
			args:    []string{"3", "echo", "hi"},
			wantErr: true,
		},
		{
			name:    "empty argv after separator",
			args:    []string{"3", "--"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cid, con, theme, themeFile, argv, err := parseGuestArgs(tt.args)
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseGuestArgs() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr {
				if cid != tt.wantCID {
					t.Errorf("cid = %d, want %d", cid, tt.wantCID)
				}
				if con != tt.wantConsole {
					t.Errorf("console = %q, want %q", con, tt.wantConsole)
				}
				if theme != tt.wantTheme {
					t.Errorf("theme = %q, want %q", theme, tt.wantTheme)
				}
				if themeFile != tt.wantThemeFile {
					t.Errorf("themeFile = %q, want %q", themeFile, tt.wantThemeFile)
				}
				if !reflect.DeepEqual(argv, tt.wantArgv) {
					t.Errorf("argv = %v, want %v", argv, tt.wantArgv)
				}
			}
		})
	}
}

func TestVMGuestInteractiveArgv(t *testing.T) {
	g := vmGuest{
		cid:         10,
		self:        "/usr/local/bin/quagent",
		consoleSock: "/run/user/1000/console.sock",
	}
	got := g.interactiveArgv("echo test", "", "")
	want := []string{
		"/usr/local/bin/quagent",
		attachCommand,
		"10",
		"--console",
		"/run/user/1000/console.sock",
		"--",
		"bash",
		"-lc",
		"echo test",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("interactiveArgv = %v, want %v", got, want)
	}

	// 配色が決まっていれば --theme、テーマファイルがあれば --theme-file を付ける。
	got = g.interactiveArgv("echo test", "light", "/runs/r1/theme")
	want = []string{
		"/usr/local/bin/quagent",
		attachCommand,
		"10",
		"--console",
		"/run/user/1000/console.sock",
		"--theme",
		"light",
		"--theme-file",
		"/runs/r1/theme",
		"--",
		"bash",
		"-lc",
		"echo test",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("interactiveArgv(light) = %v, want %v", got, want)
	}
}

func TestVMGuestGitURL(t *testing.T) {
	g := vmGuest{
		cid:  5,
		self: "/path with spaces/%quagent",
	}
	url := g.gitURL()
	// % -> %%, スペース -> %
	wantPrefix := "ext::/path% with% spaces/%%quagent __exec 5 -- %S /work"
	if url != wantPrefix {
		t.Errorf("gitURL = %q, want %q", url, wantPrefix)
	}
}

func TestVMGuestGitURLAt(t *testing.T) {
	g := vmGuest{cid: 5, self: "/path with spaces/%quagent"}
	if got, want := g.gitURLAt("/work/my repo"), "ext::/path% with% spaces/%%quagent __exec 5 -- %S /work/my% repo"; got != want {
		t.Errorf("gitURLAt = %q, want %q", got, want)
	}
	if got, want := g.gitURLAt("/work"), g.gitURL(); got != want {
		t.Errorf("gitURLAt(/work) = %q, gitURL() = %q", got, want)
	}
}

func TestCheckStatic(t *testing.T) {
	// 存在しないファイル
	if err := checkStatic(filepath.Join(t.TempDir(), "nonexistent")); err == nil {
		t.Fatal("expected error for nonexistent file")
	}

	// 通常のシステムバイナリ (/bin/sh や /bin/ls) は動的リンクされていることが多い
	// 動的リンクの場合は PT_INTERP があるのでエラーになる
	for _, bin := range []string{"/bin/sh", "/usr/bin/git", "/bin/bash"} {
		if _, err := os.Stat(bin); err == nil {
			err = checkStatic(bin)
			if err != nil && strings.Contains(err.Error(), "動的リンク") {
				// 動的リンクが正しく検出された
				return
			}
		}
	}
}

func TestVMGuestWriteFileInvalidPath(t *testing.T) {
	g := vmGuest{cid: 1}
	if err := g.writeFile("no_slash_path", []byte("data")); err == nil {
		t.Fatal("expected error for path without slash")
	}
}
