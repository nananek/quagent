package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/remote"
)

// setRemoteColorEnv は上ペインの装飾を有効・無効に固定する。
func setRemoteColorEnv(t *testing.T, enabled bool) {
	t.Helper()
	if enabled {
		t.Setenv("NO_COLOR", "")
		t.Setenv("TERM", "xterm-256color")
		return
	}
	t.Setenv("NO_COLOR", "1")
}

func TestRemoteSSHDScript(t *testing.T) {
	script := remoteSSHDWriteFile()
	for _, want := range []string{
		"ListenAddress 127.0.0.1",
		"AddressFamily inet",
		"PasswordAuthentication no",
		"PermitRootLogin no",
		"AllowUsers agent",
		"PubkeyAuthentication yes",
		"AllowTcpForwarding no",
		"AllowAgentForwarding no",
		"AllowStreamLocalForwarding no",
		"PermitTunnel no",
		"ForceCommand /usr/local/bin/quagent-remote-command",
		"__sandbox",
		"ssh-commands.log",
		"__quagent_log_ssh_command",
		"sshd-vsock.socket",
		"systemctl restart sshd.service",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("remote sshd script に %q が無い", want)
		}
	}
	history := remoteHistoryWriteFile()
	for _, want := range []string{
		"/etc/profile.d/quagent-remote-history.sh",
		"ssh-commands.log",
		"PROMPT_COMMAND=__quagent_ssh_history_prompt",
		"PS0='$(__quagent_ssh_history_ps0)'",
		"case $- in",
	} {
		if !strings.Contains(history, want) {
			t.Errorf("remote history hook に %q が無い", want)
		}
	}
	wrapper := cliWrapperWriteFile()
	if !strings.Contains(wrapper, "/usr/local/bin/quagent") || !strings.Contains(wrapper, "__cli") {
		t.Errorf("CLI wrapper = %q", wrapper)
	}
	for _, u := range remoteMaskUnits() {
		if u == "sshd.service" || u == "ssh.service" {
			t.Errorf("remoteMaskUnits が sshd 本体を止めている: %v", remoteMaskUnits())
		}
	}
}

func TestValidateRemoteSSHListeners(t *testing.T) {
	if err := validateRemoteSSHListeners("127.0.0.1:22\n"); err != nil {
		t.Fatalf("loopback only should be ok: %v", err)
	}
	for _, bad := range []string{
		"0.0.0.0:22\n127.0.0.1:22\n",
		"*:22\n127.0.0.1:22\n",
		"[::]:22\n",
		"",
	} {
		if err := validateRemoteSSHListeners(bad); err == nil {
			t.Errorf("bad listeners %q should fail", bad)
		}
	}
}

type countingWriter struct {
	bytes.Buffer
	calls int
}

func (c *countingWriter) Write(p []byte) (int, error) {
	c.calls++
	return c.Buffer.Write(p)
}

func TestPrintRemoteStatus(t *testing.T) {
	setRemoteColorEnv(t, true)
	work := t.TempDir()
	info := remote.Info{
		Hostname: "quagent-test", DNSName: "test.tail.ts.net",
		IPs: []string{"100.64.0.10"}, SSHUser: "agent",
		SSHCommand: "ssh agent@test.tail.ts.net", SSHPort: 22,
	}
	if err := remote.WriteInfo(remote.InfoPath(work), info); err != nil {
		t.Fatal(err)
	}
	var out countingWriter
	printRemoteStatus(&out, remote.InfoPath(work))
	s := out.String()
	if out.calls != 1 {
		t.Errorf("Write 呼び出し回数 = %d, want 1", out.calls)
	}
	if !strings.HasPrefix(s, "\x1b[H") {
		t.Errorf("output が \\x1b[H で始まらない: %q", s)
	}
	if !strings.HasSuffix(s, "\x1b[J") {
		t.Errorf("output が \\x1b[J で終わらない: %q", s)
	}
	if strings.Contains(s, "\x1b[2J") {
		t.Errorf("output に全画面クリア \\x1b[2J が含まれる")
	}
	if !strings.Contains(s, "\x1b[K\n") {
		t.Errorf("output に \\x1b[K\\n が無い")
	}
	trimmed := strings.TrimSuffix(strings.TrimPrefix(s, "\x1b[H"), "\x1b[J")
	for _, line := range strings.Split(strings.TrimSuffix(trimmed, "\n"), "\n") {
		if !strings.HasSuffix(line, "\x1b[K") {
			t.Errorf("行が \\x1b[K\\n で終端されていない: %q", line)
		}
	}
	for _, want := range []string{"quagent-test", "test.tail.ts.net", "100.64.0.10", "ssh agent@test.tail.ts.net", "quagent help", "SSH コマンド履歴:"} {
		if !strings.Contains(s, want) {
			t.Errorf("status output に %q が無い:\n%s", want, s)
		}
	}
	for _, want := range []string{
		"\x1b[1;36mquagent remote agent (Tailscale / SSH)\x1b[0m",
		"\x1b[1mnode:\x1b[0m",
		"\x1b[1mcli:\x1b[0m",
		"\x1b[90mVM 内で quagent help を実行\x1b[0m",
		"\x1b[1mSSH コマンド履歴:\x1b[0m",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("status output に装飾 %q が無い:\n%s", want, s)
		}
	}
	if strings.Contains(s, "repo:") {
		t.Errorf("meta.json が無いのに repo 行が出ている:\n%s", s)
	}
	if strings.Contains(s, "VM top") {
		t.Errorf("status output に top が残っている:\n%s", s)
	}
}

func TestWriteRemoteStatusRepos(t *testing.T) {
	setRemoteColorEnv(t, false)
	info := remote.Info{
		Hostname: "quagent-test", SSHUser: "agent",
		SSHCommand: "ssh agent@quagent-test", SSHPort: 22,
	}

	newWork := func(t *testing.T) string {
		t.Helper()
		work := t.TempDir()
		if err := remote.WriteInfo(remote.InfoPath(work), info); err != nil {
			t.Fatal(err)
		}
		return work
	}
	render := func(t *testing.T, work string) string {
		t.Helper()
		var out bytes.Buffer
		writeRemoteStatus(&out, remote.InfoPath(work))
		return out.String()
	}

	t.Run("single", func(t *testing.T) {
		work := newWork(t)
		if err := writeRunMeta(work, runMeta{Repo: "/srv/repos/foo"}); err != nil {
			t.Fatal(err)
		}
		s := render(t, work)
		if !strings.Contains(s, "\nrepo:     foo\n") || strings.Contains(s, "/srv/repos/foo") {
			t.Errorf("単一リポジトリの repo 行が無い:\n%s", s)
		}
	})

	t.Run("multiple", func(t *testing.T) {
		work := newWork(t)
		if err := writeRunMeta(work, runMeta{
			Repo:  "/srv/repos/foo, /srv/repos/bar",
			Repos: []string{"/srv/repos/foo", "/srv/repos/bar"},
		}); err != nil {
			t.Fatal(err)
		}
		s := render(t, work)
		if !strings.Contains(s, "\nrepo:     foo\n          bar\n") || strings.Contains(s, "/srv/repos/") {
			t.Errorf("複数リポジトリが 1 行ずつそろって出ていない:\n%s", s)
		}
	})

	t.Run("missing", func(t *testing.T) {
		work := newWork(t)
		s := render(t, work)
		if strings.Contains(s, "repo:") {
			t.Errorf("meta.json が無いのに repo 行が出ている:\n%s", s)
		}
		if !strings.Contains(s, "node:     quagent-test") {
			t.Errorf("meta.json が無いと従来表示にならない:\n%s", s)
		}
	})

	t.Run("broken", func(t *testing.T) {
		work := newWork(t)
		if err := os.WriteFile(filepath.Join(work, "meta.json"), []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		s := render(t, work)
		if strings.Contains(s, "repo:") {
			t.Errorf("壊れた meta.json で repo 行が出ている:\n%s", s)
		}
		if !strings.Contains(s, "node:     quagent-test") {
			t.Errorf("壊れた meta.json で表示が続かない:\n%s", s)
		}
	})
}

func TestRemoteStatusNoColor(t *testing.T) {
	work := t.TempDir()
	if err := remote.WriteInfo(remote.InfoPath(work), remote.Info{
		Hostname: "quagent-test", SSHUser: "agent",
		SSHCommand: "ssh agent@quagent-test", SSHPort: 22,
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeRunMeta(work, runMeta{Repo: "/srv/repos/foo"}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("NO_COLOR", "1")
	t.Setenv("TERM", "xterm-256color")
	var noColor bytes.Buffer
	writeRemoteStatus(&noColor, remote.InfoPath(work))
	if strings.Contains(noColor.String(), "\x1b") {
		t.Errorf("NO_COLOR なのに ANSI が入っている:\n%q", noColor.String())
	}

	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "dumb")
	var dumb bytes.Buffer
	writeRemoteStatus(&dumb, remote.InfoPath(work))
	if strings.Contains(dumb.String(), "\x1b") {
		t.Errorf("TERM=dumb なのに ANSI が入っている:\n%q", dumb.String())
	}

	t.Setenv("TERM", "xterm-256color")
	var colored bytes.Buffer
	writeRemoteStatus(&colored, remote.InfoPath(work))
	if !strings.Contains(colored.String(), "\x1b[") {
		t.Errorf("装飾ありなのに ANSI が入っていない:\n%q", colored.String())
	}
}

func TestWriteRemoteHistoryColor(t *testing.T) {
	setRemoteColorEnv(t, true)
	var out bytes.Buffer
	writeRemoteHistory(&out, "1700000000\techo hi\n")
	ts := time.Unix(1700000000, 0).Local().Format("15:04:05")
	want := "\x1b[90m" + ts + "\x1b[0m  echo hi\n"
	if out.String() != want {
		t.Errorf("writeRemoteHistory = %q, want %q", out.String(), want)
	}
}

func TestParseRemoteHistory(t *testing.T) {
	raw := "1700000000\tcd /work\n1700000001\tgit status\n1700000002\techo a\\nb\\tc\n\nbadline\n"
	entries := parseRemoteHistory(raw)
	if len(entries) != 4 {
		t.Fatalf("entries = %d, want 4: %+v", len(entries), entries)
	}
	if !entries[0].At.Equal(time.Unix(1700000000, 0)) || entries[0].Command != "cd /work" {
		t.Errorf("entry[0] = %+v", entries[0])
	}
	if entries[2].Command != `echo a\nb\tc` {
		t.Errorf("entry[2].Command = %q", entries[2].Command)
	}
	if !entries[3].At.IsZero() || entries[3].Command != "badline" {
		t.Errorf("entry[3] = %+v", entries[3])
	}
}

func TestWriteRemoteHistory(t *testing.T) {
	setRemoteColorEnv(t, false)
	var empty bytes.Buffer
	writeRemoteHistory(&empty, "")
	if !strings.Contains(empty.String(), "まだコマンドはありません") {
		t.Errorf("empty output = %q", empty.String())
	}

	var raw strings.Builder
	for i := 0; i < remoteHistoryDisplay+5; i++ {
		if i > 0 {
			raw.WriteByte('\n')
		}
		if i == remoteHistoryDisplay+4 {
			raw.WriteString("1700000000\tcmd-24 \x1b[2J" + strings.Repeat("x", 200))
		} else {
			fmt.Fprintf(&raw, "1700000000\tcmd-%02d", i)
		}
	}
	var out bytes.Buffer
	writeRemoteHistory(&out, raw.String())
	s := out.String()
	if strings.Contains(s, "cmd-00") {
		t.Errorf("古い履歴が残っている:\n%s", s)
	}
	if !strings.Contains(s, "cmd-05") || !strings.Contains(s, "cmd-24") {
		t.Errorf("最新の履歴が無い:\n%s", s)
	}
	if strings.Contains(s, "\x1b") {
		t.Errorf("制御文字が無害化されていない: %q", s)
	}
	if !strings.Contains(s, `\u001b[2J`) {
		t.Errorf("エスケープ表記が出力に無い:\n%s", s)
	}
	if !strings.Contains(s, "…") {
		t.Errorf("長いコマンドが切り詰められていない:\n%s", s)
	}
	lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	if len(lines) != remoteHistoryDisplay {
		t.Errorf("表示行数 = %d, want %d", len(lines), remoteHistoryDisplay)
	}
	if !strings.HasPrefix(lines[0], time.Unix(1700000000, 0).Local().Format("15:04:05")+"  cmd-05") {
		t.Errorf("先頭行 = %q", lines[0])
	}
}

func TestRestartChoicesMatchesCatalog(t *testing.T) {
	// 再起動の候補は API 中継のカタログそのもの。remote login は起動時の
	// 設定のままなので、現在のエージェントで候補は変わらない。
	for _, cur := range []string{"opencode", NoneAgent} {
		choices := restartChoices(cur)
		if len(choices) != len(agentNames()) {
			t.Fatalf("restartChoices(%q) = %v, want %v", cur, choices, agentNames())
		}
		for _, n := range choices {
			if n == RemoteAgent {
				t.Fatalf("再起動候補に廃止した remote が入っている: %v", choices)
			}
		}
	}
}
