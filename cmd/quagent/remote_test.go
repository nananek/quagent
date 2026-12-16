package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/remote"
)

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
	if strings.Contains(s, "VM top") {
		t.Errorf("status output に top が残っている:\n%s", s)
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

func TestRestartChoicesExcludesRemoteForLocalVM(t *testing.T) {
	for _, n := range restartChoices("opencode") {
		if n == RemoteAgent {
			t.Fatalf("local VM の再起動候補に remote が入っている: %v", restartChoices("opencode"))
		}
	}
	found := false
	for _, n := range restartChoices(RemoteAgent) {
		if n == RemoteAgent {
			found = true
		}
	}
	if !found {
		t.Fatal("remote VM の再起動候補に remote が無い")
	}
}
