package main

import (
	"bytes"
	"strings"
	"testing"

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
		"sshd-vsock.socket",
		"systemctl restart sshd.service",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("remote sshd script に %q が無い", want)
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
	for _, want := range []string{"quagent-test", "test.tail.ts.net", "100.64.0.10", "ssh agent@test.tail.ts.net", "quagent help"} {
		if !strings.Contains(s, want) {
			t.Errorf("status output に %q が無い:\n%s", want, s)
		}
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
