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
	var out bytes.Buffer
	printRemoteStatus(&out, remote.InfoPath(work))
	for _, want := range []string{"quagent-test", "test.tail.ts.net", "100.64.0.10", "ssh agent@test.tail.ts.net", "quagent help"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status output に %q が無い:\n%s", want, out.String())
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
