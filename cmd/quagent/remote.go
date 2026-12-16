package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/guest"
	"github.com/nananek/quagent/internal/remote"
)

// cliWrapperWriteFile はゲストに置く /usr/local/bin/quagent ラッパー (cloud-init の
// write_files 断片)。既存の quagent-guest バイナリに __cli サブコマンドを付けて呼ぶ。
func cliWrapperWriteFile() string {
	return writeFileItem("/usr/local/bin/quagent", "0755", `#!/bin/sh
exec /usr/local/bin/quagent-guest __cli "$@"
`)
}

// writeFileItem は cloud-init の write_files に 1 つ項目を足す。
func writeFileItem(path, perms, content string) string {
	return fmt.Sprintf("  - path: %s\n    permissions: '%s'\n    content: |\n%s", path, perms, indentBlock(content, "      "))
}

// remoteSSHDWriteFile は remote agent モードで sshd を 127.0.0.1 だけで待ち受け
// させるスクリプト (cloud-init の write_files 断片)。
func remoteSSHDWriteFile() string {
	return writeFileItem("/usr/local/sbin/quagent-remote-sshd.sh", "0755", `#!/bin/bash
set -e
ssh-keygen -A >/dev/null 2>&1 || true
install -d -m 0755 /etc/ssh/sshd_config.d
cat > /usr/local/bin/quagent-remote-command <<'EOF'
#!/bin/bash
if [ -n "${SSH_ORIGINAL_COMMAND:-}" ]; then
  exec /usr/local/bin/quagent-guest __sandbox -- /bin/bash -c "$SSH_ORIGINAL_COMMAND"
fi
exec /usr/local/bin/quagent-guest __sandbox -- /bin/bash -l
EOF
chmod 0755 /usr/local/bin/quagent-remote-command
cat > /etc/ssh/sshd_config.d/00-quagent-remote.conf <<'EOF'
ListenAddress 127.0.0.1
AddressFamily inet
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin no
AllowUsers agent
PubkeyAuthentication yes
PermitEmptyPasswords no
AllowTcpForwarding no
AllowAgentForwarding no
AllowStreamLocalForwarding no
PermitTunnel no
X11Forwarding no
ForceCommand /usr/local/bin/quagent-remote-command
EOF
if [ -f /etc/ssh/sshd_config ] && ! grep -q '^Include /etc/ssh/sshd_config.d' /etc/ssh/sshd_config; then
  sed -i '1i Include /etc/ssh/sshd_config.d/*.conf' /etc/ssh/sshd_config
fi
for u in sshd-vsock.socket sshd-unix-local.socket ssh.socket sshd.socket; do
  systemctl mask --now "$u" 2>/dev/null || true
done
for u in sshd.service ssh.service; do
  systemctl unmask "$u" 2>/dev/null || true
  systemctl enable "$u" 2>/dev/null || true
done
systemctl restart sshd.service 2>/dev/null || systemctl restart ssh.service
`)
}

// remoteMaskUnits は remote agent モードで起動直後に止める ssh のソケット。
// sshd.service 自体は後段のスクリプトで 127.0.0.1 限定で起動する。
func remoteMaskUnits() []string {
	return []string{"sshd-vsock.socket", "sshd-unix-local.socket", "ssh.socket", "sshd.socket"}
}

// checkRemoteSSH は remote agent モードの sshd が 127.0.0.1:22 だけを待ち受けている
// ことを確かめる。vmnet 外向き (0.0.0.0 など) や vsock に開いていれば起動をやめる。
func checkRemoteSSH(g vmGuest) error {
	script := "ss -Hln -A inet,vsock | awk '$5 ~ /:22$/ {print $5}'"
	out, err := g.sh(script+"; true", nil)
	if err != nil {
		return fmt.Errorf("remote sshd の待ち受けを確かめられない: %v: %s", err, out)
	}
	return validateRemoteSSHListeners(string(out))
}

// validateRemoteSSHListeners は ss の待ち受け一覧 (アドレス列) を検査する。
func validateRemoteSSHListeners(out string) error {
	var foundLoopback bool
	var bad []string
	for _, line := range strings.Split(out, "\n") {
		addr := strings.TrimSpace(line)
		if addr == "" {
			continue
		}
		// 127.0.0.1:22 だけを許可する (IPv6 の ::1 も待ち受けていない前提)。
		if addr == "127.0.0.1:22" {
			foundLoopback = true
			continue
		}
		bad = append(bad, addr)
	}
	if len(bad) > 0 {
		return fmt.Errorf("remote sshd が loopback 以外で待ち受けている: %s", strings.Join(bad, ", "))
	}
	if !foundLoopback {
		return fmt.Errorf("remote sshd が 127.0.0.1:22 で待ち受けていない")
	}
	return nil
}

// startRemoteAccess はゲストの authorized_keys を設定して Tailscale sidecar を起動する。
func startRemoteAccess(g vmGuest, cfg *config.Config, work string) (*remote.Access, error) {
	pol := cfg.Remote
	authKey, err := pol.AuthKey()
	if err != nil {
		return nil, err
	}
	keys, err := pol.AuthorizedKeysResolved()
	if err != nil {
		return nil, err
	}
	script := `umask 077 && mkdir -p ~/.ssh && cat > ~/.ssh/authorized_keys && chmod 700 ~/.ssh && chmod 600 ~/.ssh/authorized_keys`
	if out, err := g.sh(script, bytes.NewReader([]byte(strings.Join(keys, "\n")+"\n"))); err != nil {
		return nil, fmt.Errorf("SSH 公開鍵を VM に書けない: %v: %s", err, out)
	}
	hostname := remote.Hostname(pol.HostnamePrefixResolved(), filepathBase(work))
	access, err := remote.Start(context.Background(), remote.Config{
		WorkDir:   work,
		Hostname:  hostname,
		AuthKey:   authKey,
		SSHPort:   pol.SSHPortResolved(),
		CID:       g.cid,
		DialGuest: func() (net.Conn, error) { return guest.DialSSH(g.cid) },
		Logf:      logf,
	})
	if err != nil {
		return nil, err
	}
	logf("remote agent: ssh agent@%s (port %d, tailscale node %s)", access.Info.DNSName, access.Info.SSHPort, access.Info.Hostname)
	if len(access.Info.IPs) > 0 {
		logf("remote agent: tailscale ip %s", strings.Join(access.Info.IPs, ", "))
	}
	return access, nil
}

// filepathBase は filepath.Base の薄いラッパ (テストで差し替えやすくする)。
func filepathBase(p string) string {
	p = strings.TrimRight(p, "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// cmdRemoteStatus は remote agent の上ペインに接続情報とゲストの top を出す。
func cmdRemoteStatus(args []string) error {
	fs := flag.NewFlagSet("remote status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	work := fs.String("work", "", "run の作業ディレクトリ")
	once := fs.Bool("once", false, "1 回だけ表示して終了する")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *work == "" {
		return fmt.Errorf("--work が必要")
	}
	path := remote.InfoPath(*work)
	fmt.Fprint(os.Stdout, "\x1b[?25l")
	defer fmt.Fprint(os.Stdout, "\x1b[?25h")
	for {
		printRemoteStatus(os.Stdout, path)
		if *once {
			return nil
		}
		time.Sleep(2 * time.Second)
	}
}

// printRemoteStatus は表示内容をフレーム化し、1 回の Write で出す。
// 全画面クリア (\x1b[2J) は取得完了まで画面が空になって点滅するため使わず、
// カーソルを左上へ戻して行単位で上書きし、残りを \x1b[J で消す。
func printRemoteStatus(w io.Writer, infoPath string) {
	var body bytes.Buffer
	writeRemoteStatus(&body, infoPath)

	var frame bytes.Buffer
	frame.WriteString("\x1b[H")
	lines := strings.Split(strings.TrimSuffix(body.String(), "\n"), "\n")
	for _, line := range lines {
		frame.WriteString(line)
		frame.WriteString("\x1b[K\n")
	}
	frame.WriteString("\x1b[J")
	_, _ = w.Write(frame.Bytes())
}

func writeRemoteStatus(w io.Writer, infoPath string) {
	info, err := remote.ReadInfo(infoPath)
	if err != nil {
		fmt.Fprintf(w, "quagent remote agent\n\nremote.json を読めない: %v\n", err)
		return
	}
	fmt.Fprintln(w, "quagent remote agent (Tailscale / SSH)")
	fmt.Fprintln(w, "----------------------------------------")
	fmt.Fprintf(w, "node:     %s\n", info.Hostname)
	if info.DNSName != "" {
		fmt.Fprintf(w, "dns:      %s\n", info.DNSName)
	}
	if len(info.IPs) > 0 {
		fmt.Fprintf(w, "ip:       %s\n", strings.Join(info.IPs, ", "))
	}
	fmt.Fprintf(w, "ssh:      %s\n", info.SSHCommand)
	fmt.Fprintln(w, "cli:      VM 内で quagent help を実行")
	fmt.Fprintln(w)
	if info.CID == 0 {
		return
	}
	g := vmGuest{cid: info.CID}
	out, err := g.sh("top -bn1 | head -n 20", nil)
	if err != nil {
		fmt.Fprintf(w, "top を取得できない: %v\n", err)
		return
	}
	fmt.Fprintln(w, "VM top:")
	fmt.Fprint(w, string(out))
}
