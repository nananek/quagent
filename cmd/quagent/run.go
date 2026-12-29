package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/antigravity"
	"github.com/nananek/quagent/internal/authproxy"
	"github.com/nananek/quagent/internal/codex"
	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/control"
	"github.com/nananek/quagent/internal/dockerproxy"
	"github.com/nananek/quagent/internal/exttool"
	"github.com/nananek/quagent/internal/gradlewrap"
	"github.com/nananek/quagent/internal/guest"
	"github.com/nananek/quagent/internal/hostsvc"
	"github.com/nananek/quagent/internal/hub"
	"github.com/nananek/quagent/internal/image"
	"github.com/nananek/quagent/internal/mcpsrv"
	"github.com/nananek/quagent/internal/netns"
	"github.com/nananek/quagent/internal/notifyhub"
	"github.com/nananek/quagent/internal/opencodeweb"
	"github.com/nananek/quagent/internal/paths"
	"github.com/nananek/quagent/internal/pr"
	"github.com/nananek/quagent/internal/proxycache"
	"github.com/nananek/quagent/internal/remote"
	"github.com/nananek/quagent/internal/resourcemon"
	"github.com/nananek/quagent/internal/sandbox"
	"github.com/nananek/quagent/internal/tlsmitm"
	"github.com/nananek/quagent/internal/vm"
)

type runOpts struct {
	Repo string
	// Repos は複数リポジトリを横並びに渡すときの指定。空なら Repo を使う。
	Repos []string
	// RemoteRepos はリモートリポジトリの URL (--remote-repo の繰り返し)。
	// 配置はローカルの複数リポジトリと同じ (単一なら /work、複数なら /work/<Name>)。
	RemoteRepos []string
	// Branch はリモートリポジトリで checkout するブランチ (--branch)。
	// 空なら各リポジトリの既定ブランチ。複数のときは全てに同じブランチ。
	Branch string
	Recipe string
	CPUs   int
	MemMiB int
	Allow  []string
	// Interactive は端末から使うとき true。tmux でエージェントと承認コンソールを開く。
	Interactive bool
	// MountTmp は host の repo の .tmp と VM の /work/.tmp を受け渡す (tmpdisk.go)。
	MountTmp bool
	// Copy は repo を git の履歴ではなくディレクトリそのものとして /work へコピーする
	// (workdisk.go)。docker-compose のデータなど git 管理外のファイルを渡すときに使う。
	Copy bool
	// WorkSize は --copy の /work ディスクの容量 (例: 20G)。空ならコピー元から自動。
	WorkSize string
	// NestedVirt は VM の中で KVM を使えるようにする (VM の中で VM を動かす開発用)。
	NestedVirt bool
	// LocalHead は checkout 中のブランチをローカルの先頭 (未 push のコミットを含む) で
	// VM に渡す。既定では upstream (fetch 済みの先頭) で渡す。
	LocalHead bool
	// Agent は VM 内で動かすエージェント (agents のキー)。API 中継の選択。
	Agent string
	// Remote は Tailscale 経由の remote login (SSH で VM へ入る) を有効にする。
	// エージェントの選択 (API 中継) とは独立した軸。
	Remote bool
	// PRApproval は PR の作成を承認コンソールで確認してから push する。
	PRApproval bool
	// Tools はこのセッションへ渡す外部ツールサーバー名の明示選択。
	// ToolsSet が false なら設定の enabled を既定とし、WithTools /
	// WithoutTools で足し引きする。
	Tools        []string
	ToolsSet     bool
	WithTools    []string
	WithoutTools []string
	// AfterSession は対話セッションが終わったあと (VM を破棄する前) に呼ばれ、次の操作を
	// 返す。current は直前まで動かしていたエージェント、choices は選べるエージェント、
	// tools は渡せる外部ツール、selected は現在の選択。
	// next が空でなければ、同じ VM でそのエージェントを起動し直す (VM は破棄しない)。
	// そのとき nextTools が次のセッションの外部ツール選択になる。
	// 空なら終了で、discardLogs が true ならこの VM の host 側のログを残さない
	// (discardLogs は終了のときだけ意味を持つ)。nil なら何も尋ねない。
	AfterSession func(current string, choices []string, tools []config.ExternalTool, selected []string) (next string, nextTools []string, discardLogs bool)
	// Hub は Web 遠隔操作 (quagent hub) にこのセッションを登録する。
	Hub bool
	// TermTheme はエージェントに伝える端末の配色 (auto / light / dark)。auto は
	// 起動した端末の背景色から判定する。空も auto と同じ。
	TermTheme string
	// forkReady は --hub の fork で親へ起動状態を伝える書き込み口 (子だけが持つ)。
	forkReady *os.File
	// headless は端末に接続せず、tmux セッションの終了だけを待つ。
	headless bool
	// hubLaunched は hub が起動した子プロセス (QUAGENT_LAUNCH_ID あり) か。
	hubLaunched bool
}

// expectedImageVersion は run が期待するベースイメージの版数。run と
// cloud-init イメージの境界は厳格で、起動時にイメージの版数と照合し、一致しない
// (または版数の無い古い) イメージでは起動を拒否して更新を促す。版数を上げる
// 手順は docs/design.md の「ベースイメージと run の版数確認」を参照。
const expectedImageVersion = image.ImageVersion

// checkImageVersion は使おうとしているベースイメージが run の期待する版数と
// 一致するか確かめる。
func checkImageVersion(img image.Image) error {
	return image.CheckVersion(img, expectedImageVersion)
}

func logf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "\033[1;34m[quagent]\033[0m "+format+"\n", a...)
}

// caGuestPath は TLS 終端に使う使い捨て CA を guest の信頼ストアへ入れる場所。
const caGuestPath = "/usr/local/share/ca-certificates/quagent-mitm.crt"

// caEnv は、システムの信頼ストアを使わず自前の束 (certifi など) を見る実装にも
// 使い捨て CA を教える。Node / Bun は NODE_EXTRA_CA_CERTS を見る。curl や git など
// システムの束を見るものは update-ca-certificates が更新した束で足りる。
const caEnv = `export NODE_EXTRA_CA_CERTS=` + caGuestPath

// injectCA はエージェントの entrypoint に使い捨て CA を教える export を差し込み、
// cloud-init の write_files に足す CA の断片と、信頼ストアを更新する runcmd の断片を
// 返す。shebang は先頭に残す。caCert が空なら何も変えない。
func injectCA(entrypoint, caCert string) (newEntrypoint, writeFile, runCmd string) {
	if caCert == "" {
		return entrypoint, "", ""
	}
	head, rest, _ := strings.Cut(entrypoint, "\n")
	if rest == "" {
		// 1 行しかない entrypoint でも export が shebang の次に来るようにする。
		return entrypoint + "\n" + caEnv, caWriteFile(caCert), caRunCmd
	}
	return head + "\n" + caEnv + "\n" + rest, caWriteFile(caCert), caRunCmd
}

// caRunCmd は書き込んだ CA を信頼ストアに反映する runcmd の行。
const caRunCmd = "  - [update-ca-certificates]\n"

// caWriteFile は CA の証明書を guest に置く write_files の断片 (YAML のリスト項目)。
func caWriteFile(caCert string) string {
	return fmt.Sprintf("  - path: %s\n    permissions: '0644'\n    content: |\n%s",
		caGuestPath, indentBlock(caCert, "      "))
}

// sandboxWriteFile は sandbox の方針を guest に置く write_files の断片
// (YAML のリスト項目)。root 所有 0644 で置くので、作業ユーザーは読めるが書き換えられない。
func sandboxWriteFile(policy []byte) string {
	return fmt.Sprintf("  - path: %s\n    permissions: '0644'\n    content: |\n%s",
		sandbox.ConfigPath, indentBlock(string(policy), "      "))
}

// protectedPathsWriteFile は opencode ツールフィルター用の保護パス定義を guest に置く
// write_files の断片。root 所有 0644 で、この VM の作業ユーザーのホームを基底にする。
func protectedPathsWriteFile(home string) (string, error) {
	b, err := sandbox.ProtectedPathsSpecFor(home).JSON()
	if err != nil {
		return "", fmt.Errorf("保護パス定義を JSON にできない: %w", err)
	}
	return writeFileItem(sandbox.ProtectedPathsConfigPath, "0644", string(b)), nil
}

const dockerSeccompGuestPath = "/etc/quagent/docker-seccomp.json"

// dockerWriteFiles は Docker 向け seccomp プロファイルと daemon.json を guest に置く write_files の断片。
func dockerWriteFiles(seccompJSON, daemonJSON []byte) string {
	daemonPath := fmt.Sprintf("/home/%s/.config/docker/daemon.json", vm.GuestUser)
	return fmt.Sprintf("  - path: %s\n    permissions: '0644'\n    content: |\n%s\n  - path: %s\n    permissions: '0644'\n    content: |\n%s",
		dockerSeccompGuestPath, indentBlock(string(seccompJSON), "      "),
		daemonPath, indentBlock(string(daemonJSON), "      "))
}

// dockerGuardWriteFiles は rootless Docker を bwrap で包み、Docker API を
// 検査するプロキシのユニットと設定を置く write_files の断片。
func dockerGuardWriteFiles() string {
	uid := vm.GuestUID
	wrapper := fmt.Sprintf(`#!/bin/sh
exec /usr/local/bin/quagent-guest %s -- /home/%s/bin/dockerd "$@"
`, sandbox.DockerBwrapCommand, vm.GuestUser)
	proxyUnit := fmt.Sprintf(`[Unit]
Description=quagent Docker API guard proxy

[Service]
Type=simple
ExecStart=/usr/local/bin/quagent-guest %s --listen /run/user/%d/docker.sock --backend /run/user/%d/docker-real.sock
Restart=always
RestartSec=1

[Install]
WantedBy=default.target
`, dockerproxy.Command, uid, uid)
	dropin := fmt.Sprintf(`[Unit]
Wants=quagent-docker-proxy.service
After=quagent-docker-proxy.service

[Service]
Environment=DOCKERD=/usr/local/bin/quagent-dockerd-bwrap
ExecStartPre=/bin/rm -f /run/user/%d/docker.pid
ExecStart=
ExecStart=/home/%s/bin/dockerd-rootless.sh --host=unix:///run/user/%d/docker-real.sock --exec-opt native.cgroupdriver=cgroupfs
ExecStopPost=/bin/rm -f /run/user/%d/docker.pid
`, uid, vm.GuestUser, uid, uid)
	return writeFileItem("/usr/local/bin/quagent-dockerd-bwrap", "0755", wrapper) + "\n" +
		writeFileItem(fmt.Sprintf("/home/%s/.config/systemd/user/quagent-docker-proxy.service", vm.GuestUser), "0644", proxyUnit) + "\n" +
		writeFileItem(fmt.Sprintf("/home/%s/.config/systemd/user/docker.service.d/quagent-bwrap.conf", vm.GuestUser), "0644", dropin)
}

// dockerGuardRuncmd は Docker のガード用ユニットを有効化して起動し直す runcmd。
func dockerGuardRuncmd() string {
	uid := vm.GuestUID
	return fmt.Sprintf(`  - [sh, -c, "chown -R %s:%s /home/%s/.config/systemd/user 2>/dev/null; for i in $(seq 1 60); do [ -S /run/user/%d/bus ] && break; sleep 1; done; runuser -u %s -- env HOME=/home/%s USER=%s LOGNAME=%s XDG_RUNTIME_DIR=/run/user/%d DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/%d/bus sh -c 'systemctl --user daemon-reload; systemctl --user reset-failed docker.service quagent-docker-proxy.service 2>/dev/null || true; systemctl --user enable quagent-docker-proxy.service; systemctl --user stop docker.service 2>/dev/null || true; rm -f /run/user/%d/docker.pid /run/user/%d/docker.sock /run/user/%d/docker-real.sock; systemctl --user restart quagent-docker-proxy.service; systemctl --user start docker.service'"]
`, vm.GuestUser, vm.GuestUser, vm.GuestUser, uid, vm.GuestUser, vm.GuestUser, vm.GuestUser, vm.GuestUser, uid, uid, uid, uid, uid)
}

// subboxLauncherWriteFile は opencode の shell / terminal ツールが使う subbox の入口を置く。
func subboxLauncherWriteFile() string {
	return writeFileItem("/usr/local/bin/quagent-subbox-shell", "0755", `#!/bin/sh
exec /usr/local/bin/quagent-guest __subbox -- /bin/bash "$@"
`)
}

// subboxWrapperFiles はエージェントの子孫プロセスから機密設定を不可視化する bash/sh ラッパーを置く write_files の断片。
func subboxWrapperFiles() string {
	bashWrapper := `#!/bin/bash
if [ -z "$QUAGENT_SUBBOX_ACTIVE" ] && /usr/local/bin/quagent-guest __check_agent_child 2>/dev/null; then
  export QUAGENT_SUBBOX_ACTIVE=1
  exec /usr/local/bin/quagent-guest __subbox -- /bin/bash "$@"
fi
exec /bin/bash "$@"`

	shWrapper := `#!/bin/sh
if [ -z "$QUAGENT_SUBBOX_ACTIVE" ] && /usr/local/bin/quagent-guest __check_agent_child 2>/dev/null; then
  export QUAGENT_SUBBOX_ACTIVE=1
  exec /usr/local/bin/quagent-guest __subbox -- /bin/sh "$@"
fi
exec /bin/sh "$@"`

	return fmt.Sprintf("  - path: /usr/local/bin/bash\n    permissions: '0755'\n    content: |\n%s\n  - path: /usr/local/bin/sh\n    permissions: '0755'\n    content: |\n%s",
		indentBlock(bashWrapper, "      "),
		indentBlock(shWrapper, "      "))
}

// pkgCacheWriteFiles は言語パッケージ (Go, Cargo, npm, PyPI, Maven/Gradle, pub) の透過キャッシュ設定を guest に置く write_files の断片。
func pkgCacheWriteFiles(guestUser string) (string, string) {
	proxy := guest.GuestProxyCacheAddr
	files := fmt.Sprintf(`  - path: /etc/profile.d/quagent-pkgcache.sh
    permissions: '0644'
    content: |
      export GOPROXY="http://%s/go,direct"
      export PIP_INDEX_URL="http://%s/pypi/simple/"
      export PIP_TRUSTED_HOST="127.0.0.1"
      export NPM_CONFIG_REGISTRY="http://%s/npm/"
  - path: /home/%s/.cargo/config.toml
    permissions: '0644'
    content: |
      [registries.crates-io]
      protocol = "sparse"
      index = "sparse+http://%s/cargo/index/"

      [source.crates-io]
      registry = "sparse+http://%s/cargo/index/"
  - path: /home/%s/.npmrc
    permissions: '0644'
    content: |
      registry=http://%s/npm/
  - path: /home/%s/.config/pip/pip.conf
    permissions: '0644'
    content: |
      [global]
      index-url = http://%s/pypi/simple/
      trusted-host = 127.0.0.1`,
		proxy, proxy, proxy, guestUser, proxy, proxy, guestUser, proxy, guestUser, proxy)
	files += "\n" + writeFileItem("/etc/quagent/gradle-init.d/quagent.gradle", "0644", gradleInitScript())

	cmd := fmt.Sprintf("  - [sh, -c, \"mkdir -p /home/%s/.cargo /home/%s/.config/pip && chown -R %s:%s /home/%s/.cargo /home/%s/.npmrc /home/%s/.config 2>/dev/null || true\"]\n",
		guestUser, guestUser, guestUser, guestUser, guestUser, guestUser, guestUser)

	return files, cmd
}

// gradleInitScript は Gradle の Maven リポジトリ URL をローカルキャッシュへ書き換える init script。
func gradleInitScript() string {
	return `// quagent: Maven リポジトリの取得をローカルの pull-through キャッシュへ向ける。
def quagentBase = System.getenv('QUAGENT_PKG_PROXY') ?: 'http://127.0.0.1:51337'
quagentBase = quagentBase.replaceAll('/+$', '')

def quagentRewrites = [
    'https://dl.google.com/dl/android/maven2': quagentBase + '/maven/google',
    'https://maven.google.com': quagentBase + '/maven/google',
    'https://repo1.maven.org/maven2': quagentBase + '/maven/central',
    'https://repo.maven.apache.org/maven2': quagentBase + '/maven/central',
    'https://plugins.gradle.org/m2': quagentBase + '/maven/plugins',
    'https://storage.googleapis.com/download.flutter.io': quagentBase + '/maven/flutter',
]

def quagentRewriteRepo = { repo ->
    if (repo instanceof MavenArtifactRepository) {
        def current = repo.url.toString()
        for (entry in quagentRewrites) {
            if (current.startsWith(entry.key)) {
                repo.url = new URI(entry.value + current.substring(entry.key.length()))
                repo.allowInsecureProtocol = true
                break
            }
        }
    }
}

settingsEvaluated { settings ->
    settings.pluginManagement.repositories.configureEach { repo ->
        quagentRewriteRepo(repo)
    }
    settings.dependencyResolutionManagement.repositories.configureEach { repo ->
        quagentRewriteRepo(repo)
    }
}

allprojects {
    buildscript.repositories.configureEach { repo ->
        quagentRewriteRepo(repo)
    }
    repositories.configureEach { repo ->
        quagentRewriteRepo(repo)
    }
}
`
}

// gradlePrefetchRuncmd は Gradle wrapper のディストリビューションを背景で取得する runcmd。
// 起動をブロックしないよう待機と取得をサブシェルにまとめ、ログだけ残す。
func gradlePrefetchRuncmd(guestUser string) string {
	logPath := fmt.Sprintf("/home/%s/.quagent/gradle-prefetch.log", guestUser)
	return fmt.Sprintf("  - [sh, -c, \"mkdir -p /home/%s/.gradle /home/%s/.quagent && touch %s && chown %s:%s /home/%s/.gradle /home/%s/.quagent %s; (for i in $(seq 1 120); do grep -q ':C889 ' /proc/net/tcp 2>/dev/null && break; sleep 1; done; runuser -u %s -- env HOME=/home/%s LOGNAME=%s USER=%s GRADLE_USER_HOME=/home/%s/.gradle /usr/local/bin/quagent-guest %s /work) >>%s 2>&1 </dev/null &\"]\n",
		guestUser, guestUser, logPath, guestUser, guestUser, guestUser, guestUser, logPath,
		guestUser, guestUser, guestUser, guestUser, guestUser, gradlewrap.GuestCommand, logPath)
}

// normalizePassthrough は TLS 終端しない行き先のパターンを検証・正規化する
// ("example.com" か "*.example.com")。空なら nil を返す。
func normalizePassthrough(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	return access.NormalizeDomains(in)
}

func run(o runOpts) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	decisionTimeout := cfg.Approval.DecisionTimeoutResolved()
	denyCooldown := cfg.Approval.DenyCooldownResolved()
	// ヘッダの制限 (header_policy) は、HTTPS を平文に戻さないと掛けられないので、
	// 有効なら TLS を終端する (使い捨て CA)。passthrough_https の行き先は終端しない。
	headersOn := cfg.HeaderPolicy != nil && cfg.HeaderPolicy.Enabled
	// Content Guard (DLP) はリクエストを平文に戻さないと検査できない。DLP が有効なら
	// header_policy の有無に関わらず HTTPS を TLS 終端する (使い捨て CA を使う)。
	dlpOn := cfg.ContentGuard.IsEnabled()
	tlsTermOn := headersOn || dlpOn
	var passthrough []string
	if cfg.HeaderPolicy != nil {
		passthrough, err = normalizePassthrough(cfg.HeaderPolicy.Passthrough)
		if err != nil {
			return err
		}
		if len(passthrough) > 0 && !headersOn {
			return fmt.Errorf("header_policy.passthrough_https を使うには header_policy.enabled を true にする")
		}
	}
	if o.Agent == "" {
		o.Agent = DefaultAgent
	}
	if err := validateAgentSelection(o.Agent, o.Remote); err != nil {
		return err
	}
	// VM の中のコマンドにかける一枚 (seccomp / Landlock)。未指定なら既定で有効。
	sb := cfg.Sandbox
	if sb == nil {
		sb = sandbox.Default()
	}
	if err := sb.Validate(); err != nil {
		return err
	}
	ag, ok := agents[o.Agent]
	if !ok {
		return fmt.Errorf("不明なエージェント %q (使えるもの: %s)", o.Agent, strings.Join(agentNames(), ", "))
	}
	// remoteLogin は remote login の有効化、noRelay は API 中継を提供しない
	// (エージェントを自動起動しない) こと。旧 remote agent モードは、この
	// 2 つの組み合わせ (noRelay かつ remoteLogin) に分解した。
	remoteLogin := o.Remote
	noRelay := o.Agent == NoneAgent
	if remoteLogin {
		if _, err := cfg.Remote.AuthKey(); err != nil {
			return err
		}
		if _, err := cfg.Remote.AuthorizedKeysResolved(); err != nil {
			return err
		}
		for _, b := range []struct{ name, setting, path string }{
			{"tailscale", "remote.tailscale_bin", cfg.Remote.TailscaleBinResolved()},
			{"tailscaled", "remote.tailscaled_bin", cfg.Remote.TailscaledBinResolved()},
		} {
			if _, err := remote.ResolveBin(b.name, b.setting, b.path); err != nil {
				return fmt.Errorf("remote agent には %s コマンドが必要: %w", b.name, err)
			}
		}
	}
	// 外部ツール (OpenAPI / MCP) はセッションごとに渡すものを選べる。
	// 名前の誤りは VM を作る前に弾く。実際の接続は窓口へ載せる直前に行う。
	toolSelection, err := resolveToolSelection(cfg, o.Tools, o.ToolsSet, o.WithTools, o.WithoutTools)
	if err != nil {
		return err
	}
	toolRegistry := exttool.NewRegistry(dlpOn, func(s string) { logf("%s", s) })
	defer func() { _ = toolRegistry.Close() }()
	// サブスクで agy を起動するなら、VM を作る前にホスト側で agy を短時間
	// 起動して認証が通るか確かめる (通ればすぐ落とす)。先に起動しておかないと
	// ゲスト側で失敗することがあるため。失敗したら VM は作らない。
	if o.Agent == "agy" && cfg.Agy.Subscription {
		if err := warmupAgyHost(agyRefreshSource(cfg)); err != nil {
			return fmt.Errorf("agy のサブスクリプションを使えない: %w", err)
		}
	}
	if o.Agent == "codex" && cfg.Codex.Subscription {
		if err := warmupCodexHost(codexRefreshSource(cfg)); err != nil {
			return fmt.Errorf("codex のサブスクリプションを使えない: %w", err)
		}
	}
	remoteURLs, err := remoteRepoInputs(o, cfg)
	if err != nil {
		return err
	}
	remoteRepoMode := len(remoteURLs) > 0
	var remoteSpecs []remoteRepoSpec
	var targets []repoTarget
	if remoteRepoMode {
		if err := validateRemoteRepoUse(o); err != nil {
			return err
		}
		var allowed []string
		if cfg.RemoteRepos != nil {
			allowed = cfg.RemoteRepos.AllowedHosts
		}
		remoteSpecs, err = resolveRemoteRepos(remoteURLs, allowed, o.Branch)
		if err != nil {
			return err
		}
	} else {
		targets, err = resolveRepoTargets(o.repoInputs(), o.Copy)
		if err != nil {
			return err
		}
	}
	img, err := image.Latest(o.Recipe)
	if err != nil {
		return err
	}
	if err := checkImageVersion(img); err != nil {
		return err
	}
	base := img.Path
	dns, err := vm.HostDNS()
	if err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if err := checkStatic(self); err != nil {
		return err
	}
	if err := guest.Available(); err != nil {
		return err
	}
	g := vmGuest{cid: newCID(), self: self}

	if err := os.MkdirAll(paths.RunsDir(), 0o755); err != nil {
		return err
	}
	sweepRuns()

	resPolicy := cfg.ResourcePolicyOrDefault()
	if resPolicy.Enabled != nil && *resPolicy.Enabled {
		if err := resourcemon.CheckHostFreeSpace(paths.RunsDir(), resPolicy.MinFreeDiskGiB); err != nil {
			return err
		}
	}

	id := time.Now().Format("20060102-150405")
	work, err := os.MkdirTemp(paths.RunsDir(), id+"-")
	if err != nil {
		return err
	}
	// run のあいだ作業ディレクトリをロックしておく (強制終了で残ったものを次回掃除するため)
	lock, err := lockRun(work)
	if err != nil {
		return err
	}
	defer lock.Close()
	// 終了時の選択で「ログを残さない」にしたとき true にする
	discardLogs := false
	defer func() {
		if discardLogs {
			os.RemoveAll(work)
			logf("VM を破棄した (ログは残さない)")
			return
		}
		saveLogs(work)
		os.RemoveAll(work)
		logf("VM を破棄した (ログ: %s)", filepath.Join(paths.LogsDir(), filepath.Base(work)))
	}()
	if remoteRepoMode {
		prepared, cleanup, err := prepareRemoteRepos(remoteSpecs, work)
		if err != nil {
			return err
		}
		defer cleanup()
		targets, err = remoteRepoTargets(prepared)
		if err != nil {
			return err
		}
	}
	multi := len(targets) > 1
	repoLabel := targets[0].Display()
	repoName := targets[0].Name
	hostPaths := make([]string, len(targets))
	targetNames := make([]string, len(targets))
	for i, t := range targets {
		hostPaths[i] = t.Display()
		targetNames[i] = t.Name
	}
	if multi {
		repoLabel = strings.Join(hostPaths, ", ")
		repoName = strings.Join(targetNames, "+")
	}
	// ctl (quagent ctl list / watch) が run を特定できるようにする。古い run には
	// meta.json が無いので、ctl 側は無くても動くこと。
	if err := writeRunMeta(work, runMeta{
		ID: id, Name: repoName, Repo: repoLabel, Repos: hostPaths, Agent: o.Agent,
		Tmux: "quagent-" + filepath.Base(work), PID: os.Getpid(),
	}); err != nil {
		logf("meta.json を書けない (ctl list で名前などが出ない): %v", err)
	}
	var tmpDir string
	var disks []vm.DataDisk
	var workImg string
	var workDiskBytes int64
	if o.Copy {
		logf("コピー元の大きさを調べる: %s", repoLabel)
		size, data, err := workDiskSizeMany(hostPaths, o.WorkSize, o.MountTmp && !multi)
		if err != nil {
			return err
		}
		img, err := prepareWorkDisk(work, size, data)
		if err != nil {
			return err
		}
		workImg, workDiskBytes = img, size
		disks = append(disks, vm.DataDisk{Serial: workSerial, Path: img, Format: "qcow2"})
		logf("%s を VM の /work (容量 %s、実データ %s) へコピーする (host の原本は変更しない)",
			repoLabel, humanBytes(size), humanBytes(data))
	}
	if o.MountTmp {
		tmpSrc, err := tmpSourceDir(targets)
		if err != nil {
			return err
		}
		dir, img, err := prepareTmpAt(tmpSrc, work, !o.Copy && !multi)
		if err != nil {
			return err
		}
		tmpDir = dir
		disks = append(disks, vm.DataDisk{Serial: tmpSerial, Path: img})
		logf("%s を VM の /work/.tmp (容量 %d MiB) と受け渡す (終了時に回収)", dir, tmpDiskSize>>20)
	}

	// guest からの唯一の窓口 (host の vsock。VM 内の受け口が 127.0.0.1 から中継する)
	hostLog, err := os.Create(filepath.Join(work, "host.log"))
	if err != nil {
		return err
	}
	defer hostLog.Close()
	logger := log.New(hostLog, "", log.Ltime)
	svc, err := hostsvc.New(g.cid)
	if err != nil {
		return err
	}
	// 窓口 (vsock) へのリクエストを host 信頼で記録する。VM が何を host に求めたかは
	// VM の中の記録と違い改変されない (host.log に残る)。
	svc.Audit = func(e hostsvc.AuditEvent) {
		logger.Print(e.LogLine())
	}
	svc.OnReject = func(reason string, remote net.Addr) {
		logger.Printf("reject: %s (remote=%v)", reason, remote)
	}
	// 許可していない LLM API の操作は、承認コンソールができてからそこに出す
	llmDenied := make(chan string, 16)
	// HTTPS を終端するなら、run ごとの使い捨て CA を 1 つ作る。証明書は
	// guest の信頼ストアに入れ、秘密鍵は host の作業ディレクトリ (0700) から出さない。
	var ca *tlsmitm.CA
	var caCert string
	if tlsTermOn {
		ca, err = tlsmitm.NewCA()
		if err != nil {
			return fmt.Errorf("TLS 終端の CA を作れない: %w", err)
		}
		caCert = string(ca.CertPEM())
	}
	if headersOn {
		logf("外向きリクエストのヘッダを絞る (User-Agent は固定。HTTPS は使い捨て CA で TLS を終端する。LLM プロキシは対象外)")
		if len(passthrough) > 0 {
			logf("注意: %s は終端せず素通しするので、ヘッダは絞れない", strings.Join(passthrough, ", "))
		}
	}
	if dlpOn && !headersOn {
		logf("Content Guard (DLP) のため HTTPS を使い捨て CA で TLS 終端する")
	}
	var providers []string
	if !noRelay {
		cfg.Providers = cfg.EffectiveProviders()
		providers, err = authproxy.Register(svc.Mux, cfg.Providers, logger, func(s string) {
			select {
			case llmDenied <- s:
			default: // 溢れた分は host.log にだけ残る
			}
		})
		if err != nil {
			return err
		}
	}
	// agy のサブスクリプションは providers ではなく host の agy の OAuth ログインを
	// 使う。短命アクセストークンは認証プロキシが host 側で作り直して付ける。
	// guest に書く種 (起動直後のユーザー情報確認の直接通信用) もここで 1 つ作り、
	// 窓口の追加の合言葉にする。再起動で agy に切り替えるときもこれを使う。
	// agy 起動時の一時 egress の開放と初推論成功時の取り消しは agyEgress で管理する。
	var agyEgress *agyEgressController
	if !noRelay && cfg.Agy.Subscription {
		minter := antigravity.NewMinter(agyRefreshSource(cfg))
		seed, err := minter.Token()
		if err != nil {
			return fmt.Errorf("agy のサブスクリプションを使えない: %w", err)
		}
		cfg.Agy.Seed = seed
		svc.ExtraTokens = append(svc.ExtraTokens, seed)
		// 起動直後のユーザー情報確認とプロフィール画像は guest から直接行くので、
		// その宛先だけ egress も一時的に開ける (それ以外はプロキシ経由)。
		// 画像の置き場所は人によって違うので、ユーザー情報から取る。
		egress := []string{"www.googleapis.com"}
		if _, picture, err := antigravity.UserInfo(seed); err != nil {
			return fmt.Errorf("agy のユーザー情報を取れない: %w", err)
		} else if host := antigravity.PictureHost(picture); host != "" {
			egress = append(egress, host)
		}
		cfg.Agy.Egress = egress
		agyEgress = &agyEgressController{egress: egress}
		// header_policy が有効でも、agy を起動するときだけ、起動直後のユーザー情報確認
		// (Authorization 付き) は TLS 終端の対象外にして素通しする。終端すると
		// Authorization が落とされて userinfo が 401 になり、agy が起動できないため。
		// opencode など他のエージェントで起動するときは googleapis を素通ししない
		// (egress も開けないので guest からは届かないが、紛らわしい表示を出さない)。
		if headersOn && o.Agent == "agy" {
			seen := map[string]bool{}
			for _, p := range passthrough {
				seen[strings.ToLower(p)] = true
			}
			for _, h := range egress {
				if !seen[strings.ToLower(h)] {
					passthrough = append(passthrough, h)
					seen[strings.ToLower(h)] = true
				}
			}
		}
		secret := func() (string, error) {
			tok, err := minter.Token()
			if err != nil {
				return "", err
			}
			return "Bearer " + tok, nil
		}
		if err := authproxy.RegisterDynamic(svc.Mux, antigravity.ProviderID, antigravity.Upstream,
			"Authorization", secret, antigravity.Allow, logger, func(s string) {
				select {
				case llmDenied <- s:
				default:
				}
			}, func(id, method, path string, status int) {
				// 初回の推論が通れば起動 (ユーザー情報確認を含む) は済んでいるので、
				// 一時的に開けた egress をすぐ閉じる。
				if id == antigravity.ProviderID && status/100 == 2 &&
					strings.HasPrefix(path, "/v1internal:streamGenerateContent") {
					agyEgress.Revoke()
				}
			}); err != nil {
			return err
		}
		providers = append(providers, antigravity.ProviderID)
	}
	var codexEgress *codexEgressController
	if !noRelay && cfg.Codex.Subscription {
		minter := codex.NewMinter(codexRefreshSource(cfg))
		seed, err := minter.Token()
		if err != nil {
			return fmt.Errorf("codex のサブスクリプションを使えない: %w", err)
		}
		cfg.Codex.Seed = seed
		cfg.Codex.AccountID = minter.AccountID()
		svc.ExtraTokens = append(svc.ExtraTokens, seed)
		egress := codex.EgressHosts
		cfg.Codex.Egress = egress
		codexEgress = &codexEgressController{egress: egress}
		if headersOn && o.Agent == "codex" {
			seen := map[string]bool{}
			for _, p := range passthrough {
				seen[strings.ToLower(p)] = true
			}
			for _, h := range egress {
				if !seen[strings.ToLower(h)] {
					passthrough = append(passthrough, h)
					seen[strings.ToLower(h)] = true
				}
			}
		}
		secret := func() (string, error) {
			tok, err := minter.Token()
			if err != nil {
				return "", err
			}
			return "Bearer " + tok, nil
		}
		if err := authproxy.RegisterDynamic(svc.Mux, codex.ProviderID, codex.Upstream,
			"Authorization", secret, codex.Allow, logger, func(s string) {
				select {
				case llmDenied <- s:
				default:
				}
			}, func(id, method, path string, status int) {
				if id == codex.ProviderID && status/100 == 2 {
					codexEgress.Revoke()
				}
			}); err != nil {
			return err
		}
		providers = append(providers, codex.ProviderID)
	}
	if !noRelay && len(providers) == 0 {
		logf("認証プロキシの provider が未設定 (%s)。VM から LLM API は使えない", config.Path())
	}
	if err := svc.Start(); err != nil {
		return err
	}
	defer svc.Stop()

	var cacheSrv *proxycache.Server
	var proxyCachePort uint32
	cachePolicy := cfg.Cache
	if cachePolicy.IsEnabled() {
		storage, err := proxycache.NewStorage(cachePolicy.DirResolved(), cachePolicy.MaxSizeGiBResolved())
		if err != nil {
			return fmt.Errorf("キャッシュプロキシ初期化失敗: %w", err)
		}
		cacheSrv = proxycache.NewServer(storage, nil, nil)
		if err := cacheSrv.Start(g.cid); err != nil {
			return fmt.Errorf("キャッシュプロキシ起動失敗: %w", err)
		}
		defer cacheSrv.Stop()
		proxyCachePort = cacheSrv.Port
		logf("proxycache: vsock :%d で待受開始 (dir: %s, max: %d GiB)",
			cacheSrv.Port, cachePolicy.DirResolved(), cachePolicy.MaxSizeGiBResolved())
	}

	// VM の受け口 (quagent 自身) を seed に入れ、cloud-init で常駐させる。
	// ssh は完全に停止する (vsock 経由のみ)。
	tmpCmd := ""
	if tmpDir != "" {
		tmpCmd = tmpRuncmd(strconv.Itoa(vm.GuestUID))
	}
	// 作業ディスクは /work を置き換えるので、/work/.tmp のマウントより先に実行する。
	workCmd := ""
	if workImg != "" {
		workCmd = workRuncmd(strconv.Itoa(vm.GuestUID))
	}
	// HTTPS を終端するときは、使い捨て CA を guest の信頼ストアに入れ、自前の
	// 証明書束を見る実装 (Node / Bun など) にも環境変数で教える。信頼を入れてから
	// エージェントを起動する (runcmd の先頭で update-ca-certificates)。
	entrypoint := ag.entrypoint
	extraFiles := ""
	trustCmd := ""
	if caCert != "" {
		entrypoint, extraFiles, trustCmd = injectCA(entrypoint, caCert)
	}
	// VM の中の一枚 (seccomp / Landlock) の方針を cloud-init で置く。root 所有 0644
	// なので、作業ユーザーは読めるが書き換えられない。受け口 (quagent-guest) が
	// 起動時に読み、以降のコマンドを起動役経由で起動する。
	sandboxFile := ""
	dockerSetupCmd := ""
	dockerBwrapCmd := ""
	if sb.On() {
		sbJSON, err := sb.JSON()
		if err != nil {
			return err
		}
		sandboxFile = sandboxWriteFile(sbJSON)
		if sb.DockerInheritOn() {
			seccompJSON, err := sb.DockerSeccompJSON()
			if err != nil {
				return err
			}
			var mirrors []string
			if proxyCachePort != 0 {
				mirrors = append(mirrors, "http://"+guest.GuestProxyCacheAddr)
			}
			daemonJSON, err := sandbox.GenerateDockerDaemonJSON(dockerSeccompGuestPath, mirrors...)
			if err != nil {
				return err
			}
			sandboxFile += "\n" + dockerWriteFiles(seccompJSON, daemonJSON)

			dockerSetupCmd = fmt.Sprintf("  - [sh, -c, \"chown -R %s:%s /home/%s/.config/docker 2>/dev/null; true\"]\n",
				vm.GuestUser, vm.GuestUser, vm.GuestUser)
		}
		if sb.MaskAgentConfigOn() {
			sandboxFile += "\n" + subboxWrapperFiles()
		}
		sandboxFile += "\n" + dockerGuardWriteFiles()
		dockerBwrapCmd = dockerGuardRuncmd()
		note := ""
		if sb.Landlock {
			note = " + Landlock"
		}
		extra := ""
		if sb.DockerInheritOn() {
			extra += " + Docker"
		}
		if sb.MaskAgentConfigOn() {
			extra += " + Subbox"
		}
		logf("sandbox: VM 内のコマンドに %s の方針をかける (seccomp%s%s)", sb.Mode, note, extra)
	} else {
		logf("sandbox: 無効")
	}

	pkgCacheCmd := ""
	gradlePrefetchCmd := ""
	if proxyCachePort != 0 {
		pkgCacheFile, cmd := pkgCacheWriteFiles(vm.GuestUser)
		pkgCacheCmd = cmd
		gradlePrefetchCmd = gradlePrefetchRuncmd(vm.GuestUser)
		if sandboxFile != "" {
			sandboxFile += "\n" + pkgCacheFile
		} else {
			sandboxFile = pkgCacheFile
		}
	}

	// /usr/local/bin/quagent ラッパーは常に置く (remote へ切り替えたときにも使う)。
	// subbox の入口も常に置き、sandbox が無効なら __subbox がそのままコマンドを起動する。
	protectedPathsFile, err := protectedPathsWriteFile("/home/" + vm.GuestUser)
	if err != nil {
		return err
	}
	rootFiles := cliWrapperWriteFile() + "\n" + subboxLauncherWriteFile() + "\n" + protectedPathsFile
	remoteCmd := ""
	sshOffCmd := maskCmd(sshUnits())
	if remoteLogin {
		rootFiles += "\n" + remoteSSHDWriteFile() + "\n" + remoteHistoryWriteFile()
		remoteCmd = "  - [sh, /usr/local/sbin/quagent-remote-sshd.sh]\n"
		sshOffCmd = maskCmd(remoteMaskUnits())
	}
	if extraFiles != "" {
		extraFiles += "\n" + rootFiles
	} else {
		extraFiles = rootFiles
	}
	remoteArg := ""
	if remoteLogin {
		remoteArg = `, "remote"`
	}

	userData := fmt.Sprintf(`#cloud-config
write_files:
  # エージェントの起動はここにまとめる (↑ で呼び戻せる)
  - path: /entrypoint.sh
    permissions: '0755'
    content: |
%s
%s
%s
bootcmd:
  - [mkdir, -p, /etc/quagent]
  - echo '127.0.0.1 %s' >> /etc/hosts
  # 外へは出られないので NTP は使えない (時計は KVM が合わせる)。拒否の記録が並ぶだけなので止める
  - [sh, -c, "systemctl mask --now systemd-timesyncd.service 2>/dev/null; true"]
  - [sh, -c, "%s"]
runcmd:
  # 再起動のとき作業ユーザーが差し替えられるよう、/entrypoint.sh の実体は作業ユーザーのホームに置く
  - [sh, -c, "install -o %s -g %s -m 755 /entrypoint.sh %s && ln -sf %s /entrypoint.sh"]
%s%s%s%s%s  - [sh, -c, "mkdir -p /run/quagent-seed && mount -o ro /dev/disk/by-label/cidata /run/quagent-seed && install -m 755 /run/quagent-seed/quagent-guest /usr/local/bin/quagent-guest && umount /run/quagent-seed"]
%s%s  - [systemd-run, --unit=quagent-guest, --uid=%s, -p, Restart=always, /usr/local/bin/quagent-guest, %s, "%d", "%d"%s]
%s`, indentBlock(entrypoint, "      "), extraFiles, sandboxFile, hostsvc.GuestHost, sshOffCmd, vm.GuestUser, vm.GuestUser, entrypointPath, entrypointPath, workCmd, trustCmd, tmpCmd, dockerSetupCmd, pkgCacheCmd, remoteCmd, dockerBwrapCmd, vm.GuestUser, guestCommand, svc.Port, proxyCachePort, remoteArg, gradlePrefetchCmd)

	// 時刻の表示 (承認の期限やコミットの日時) を host とそろえる
	if tz := hostTimezone(); tz != "" {
		userData += "timezone: " + tz + "\n"
	}
	seed, err := vm.MakeSeed(work, "quagent-"+filepath.Base(work), "quagent", userData,
		map[string]string{"quagent-guest": self})
	if err != nil {
		return err
	}
	overlay := filepath.Join(work, "overlay.qcow2")
	if err := vm.MakeOverlay(base, overlay); err != nil {
		return err
	}

	// DNS は qemu 既定の 10.0.2.3 -> 子 netns の自前 DNS。子 netns は IPv4 のみ。
	netdev := "ipv6=off"
	qemu, err := vm.QemuArgv(vm.QemuOpts{
		Disk: overlay, Seed: seed, CPUs: o.CPUs, MemMiB: o.MemMiB,
		ConsoleLog: filepath.Join(work, "console.log"),
		Netdev:     netdev, VsockCID: g.cid, DataDisks: disks, NestedVirt: o.NestedVirt,
		UEFI:       img.Firmware == "uefi",
		IOReadBPS:  resPolicy.IOReadBPS,
		IOWriteBPS: resPolicy.IOWriteBPS,
	})
	if err != nil {
		return err
	}
	logf("VM を起動 (base=%s, allow=%v)", filepath.Base(base), o.Allow)
	var dataDiskPaths []string
	for _, d := range disks {
		dataDiskPaths = append(dataDiskPaths, d.Path)
	}
	nftBin, err := remote.ResolveBin("nft", "nft_bin", cfg.NftBinResolved())
	if err != nil {
		return fmt.Errorf("VM の起動には nft コマンドが必要: %w", err)
	}
	spec := netns.Spec{
		WorkDir: work, DNS: dns, Allow: o.Allow, QemuArgv: qemu, NftBin: nftBin,
		BaseDisk: base, DataDiskPaths: dataDiskPaths,
		Nice:              resPolicy.Nice,
		OOMScoreAdj:       resPolicy.OOMScoreAdj,
		CPUQuotaPercent:   resPolicy.CPUQuotaPercent,
		MemMiB:            o.MemMiB,
		MemoryOverheadMiB: resPolicy.MemoryOverheadMiB,
	}
	if cfg.QemuSandbox != nil && cfg.QemuSandbox.Enabled != nil && !*cfg.QemuSandbox.Enabled {
		spec.DisableHostSandbox = true
	}
	if spec.DisableHostSandbox {
		logf("QEMU サンドボックス: 無効")
	} else {
		logf("QEMU サンドボックス: 有効 (名前空間分離、ディレクトリ最小化、Landlock、Seccomp)")
	}
	if tlsTermOn {
		keyPEM, err := ca.KeyPEM()
		if err != nil {
			return fmt.Errorf("TLS 終端の CA の鍵を書き出せない: %w", err)
		}
		spec.TerminateHTTPS = true
		spec.CACertPEM, spec.CAKeyPEM = caCert, string(keyPEM)
		spec.PassthroughHTTPS = passthrough
		if len(passthrough) > 0 {
			logf("TLS 終端しない行き先: %s (SNI/Host の確認だけ続けて素通しする)", strings.Join(passthrough, ", "))
		}
	}
	if headersOn {
		spec.HeaderPolicy = cfg.HeaderPolicy
	}
	spec.DLPEnabled = dlpOn
	if dlpOn {
		logf("Content Guard (DLP / DNS トンネリング検知): 有効")
	} else {
		logf("Content Guard: 無効")
	}
	l, err := netns.Start(spec)
	if err != nil {
		return err
	}
	defer l.Stop()

	// 接続先の申請と承認 (MCP -> Manager -> launcher の nft)
	mgr, err := access.NewManager(l, access.AlwaysPath(), access.WithTimeouts(decisionTimeout, denyCooldown))
	if err != nil {
		return err
	}
	if err := mgr.Preallow(o.Allow); err != nil {
		return err
	}
	con, err := console.NewServer(mgr, filepath.Join(work, "console.sock"), console.WithDecisionTimeout(decisionTimeout))
	if err != nil {
		return err
	}
	defer con.Close()
	con.SetNotifyCommand(cfg.NotifyCommand)
	// opencode の通知とフォームは承認コンソール (TUI / hub) に常に配り、回答も
	// 受け付ける。Discord が有効なときは同じ通知を Bridge にも配る。
	opencodeRelay := newOpencodeNoticeRelay(con)
	con.SetNoticeAnswerer(opencodeRelay)
	con.SetOpenCodeFormsSource(opencodeRelay.ActiveForms)
	opencodeRelay.SetFormsObserver(func([]console.OpenCodeForm) { con.BroadcastOpenCodeForms() })
	if cfg.Discord != nil && cfg.Discord.Configured() {
		// Bot トークンと Gateway 接続は discord-hub だけが持つ。run は
		// Unix domain socket で hub に登録し、承認依頼だけを送る。
		// カード冒頭に出すリポジトリは origin の URL (取れなければ名前) を使う。
		cardRepos := make([]string, 0, len(targets))
		for _, t := range targets {
			cardRepos = append(cardRepos, t.DisplayName())
		}
		applier := opencodeDecisionApplier{approvals: con, relay: opencodeRelay}
		bridge := notifyhub.StartBridge(notifyhub.BridgeConfig{
			Socket: paths.DiscordHubSocket(),
			Repo:   strings.Join(cardRepos, "\n"),
		}, applier, func(s string) { logf("%s", s) })
		opencodeRelay.AddSink(bridge)
		con.SetApprovalObserver(bridge)
		defer bridge.Close()
		logf("Discord 承認: 有効 (hub 経由 socket=%s, channel=%s, api=%s)",
			paths.DiscordHubSocket(), cfg.Discord.ChannelIDResolved(), cfg.Discord.BaseURLResolved())
	}
	if cacheSrv != nil {
		cacheSrv.AskApproval = con.AskDockerDownload
		cacheSrv.SetAskBatch(con.AskBatchDownload)
		cacheSrv.SetBatchLogger(con.Log)
	}
	g.consoleSock = filepath.Join(work, "console.sock")

	con.Clipboard, err = clipboardSink(cfg.Clipboard)
	if err != nil {
		return err
	}
	if resPolicy.Enabled != nil && *resPolicy.Enabled {
		monCtx, monCancel := context.WithCancel(context.Background())
		defer monCancel()
		mon := resourcemon.New(resourcemon.Config{
			WorkDir:              work,
			OverlayPath:          overlay,
			BaseDiskPath:         base,
			WorkDiskPath:         workImg,
			WorkDiskVirtualBytes: workDiskBytes,
			HostSafetyFreeGiB:    resPolicy.HostSafetyFreeGiB,
			DiskWarnPercent:      resPolicy.DiskWarnPercent,
			DiskStopPercent:      resPolicy.DiskStopPercent,
			MaxLogSizeMiB:        resPolicy.MaxLogSizeMiB,
		})
		mon.OnAlert = func(msg string) {
			con.Log("[警告] " + msg)
		}
		mon.OnStop = func(reason string) {
			con.Log("[リソース保護停止] " + reason)
			logger.Printf("resource limit stop: %s", reason)
			con.TriggerQuit()
			l.Stop()
		}
		go mon.Start(monCtx)
	}
	if agyEgress != nil {
		agyEgress.mgr = mgr
		agyEgress.con = con
		if o.Agent == "agy" {
			agyEgress.Open()
		}
	}
	if codexEgress != nil {
		codexEgress.mgr = mgr
		codexEgress.con = con
		if o.Agent == "codex" {
			codexEgress.Open()
		}
	}
	go relayDenied(l, con)
	go relayBlocked(l, con)
	go relayTunnelBlocked(l, con)
	go relayDLPBlocked(l, con)
	// Once の動的緩和は、子 (プロキシ) が期限を知らないので親が定期的に失効させる。
	relaxCtx, relaxCancel := context.WithCancel(context.Background())
	defer relaxCancel()
	go func() {
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			select {
			case <-relaxCtx.Done():
				return
			case <-tick.C:
				mgr.PruneRelaxations()
			}
		}
	}()
	go func() {
		// 連打で承認コンソールを埋めないよう 1 分に 10 件まで (残りは host.log にある)
		var window time.Time
		shown := 0
		for s := range llmDenied {
			if now := time.Now(); now.Sub(window) >= time.Minute {
				window, shown = now, 0
			}
			if shown++; shown <= 10 {
				con.Log("LLM プロキシで拒否: " + s)
			}
		}
	}()
	protected := cfg.PR.ProtectedBranches
	if len(protected) == 0 {
		protected = pr.DefaultProtected
	}
	// VM 内のコミットに付けさせる印 (run ごとの捨て鍵)。PR 化のとき、この鍵で
	// 署名されたコミットだけを利用者の鍵で署名し直す (他人のコミットには触らない)。
	markKey := filepath.Join(work, "mark_ed25519")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "quagent-mark", "-f", markKey).CombinedOutput(); err != nil {
		return fmt.Errorf("捨て鍵の生成に失敗: %v: %s", err, out)
	}
	markPub, err := os.ReadFile(markKey + ".pub")
	if err != nil {
		return err
	}
	// --copy はデータ込みのディレクトリを試験するためのモードなので、PR は作らない。
	// MCP の create_pull_request は残し、呼ばれたら理由を返す。
	var publisher mcpsrv.PRPublisher
	if o.Copy {
		publisher = unavailablePublisher{reason: "「そのままコピー (--copy)」で起動しているので PR を作れない。git の履歴を渡すなら --copy を外す"}
	} else {
		publisher, err = newWorkspacePublisher(cfg, targets, work, g, protected, string(markPub), o.PRApproval, con)
		if err != nil {
			return err
		}
	}
	// 外部ツールは通常エージェントには MCP で、remote agent には CLI で渡す。
	// どちらも同じレジストリを見るため、選択の差し替えが両方へ効く。
	// MCP 自体も remote で公開するが、LLM 認証プロキシは公開しない。
	if err := applyToolSelection(toolRegistry, cfg, toolSelection, con.Log); err != nil {
		logf("警告: 外部ツールを渡せない: %s", exttool.SanitizeLogText(err.Error()))
	}
	svc.Mux.Handle(control.Prefix+"/", control.Handler(mgr, publisher, con.Log, toolRegistry))
	svc.Mux.Handle(mcpsrv.Path, mcpsrv.Handler(mgr, publisher, con.Log, toolRegistry))
	svc.Mux.Handle(opencodeEventsPath, opencodeEventsHandler(opencodeRelay))
	svc.Mux.Handle(opencodeEventsWaitPath, opencodeWaitHandler(opencodeRelay))

	// 待機中の Ctrl-C でも後始末を通す。対話中の入力は tmux の端末が受けるので届かない。
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	interrupted := func() error {
		select {
		case <-sigs:
			return fmt.Errorf("中断された")
		default:
			return l.Failed()
		}
	}

	if err := l.WaitReady(30 * time.Second); err != nil {
		return err
	}
	if err := guest.WaitReady(g.cid, 3*time.Minute, interrupted); err != nil {
		return err
	}
	if out, err := g.sh("cloud-init status --wait", nil); err != nil {
		return fmt.Errorf("cloud-init が失敗: %v: %s", err, out)
	}
	if remoteLogin {
		if err := checkRemoteSSH(g); err != nil {
			return err
		}
	} else if err := checkSSHOff(g, sshUnits()); err != nil {
		return err
	}

	if o.Copy {
		for _, t := range targets {
			logf("ディレクトリを %s へコピー: %s", t.GuestPath, t.Host)
			st, err := copyDirTo(g, t.Host, t.GuestPath, tmpDir != "" && !multi)
			if err != nil {
				return err
			}
			logf("%s へ %d ファイル / %d ディレクトリ / %d リンク (%s) をコピーした (スキップ: %d)",
				t.GuestPath, st.Files, st.Dirs, st.Links, humanBytes(st.Bytes), st.Skipped)
		}
	} else {
		for _, t := range targets {
			logf("repo を %s へコピー: %s", t.GuestPath, t.Display())
			if t.Remote != nil {
				if err := copyRemoteRepoTo(g, *t.Remote, t.GuestPath, markKey); err != nil {
					return err
				}
				// bundle は取り込み済みなので消す。mirror は PR の作成で使うので
				// cleanup (run の終わり) まで残す。
				if err := os.Remove(t.Remote.Bundle); err != nil && !os.IsNotExist(err) {
					logf("リモートの bundle を片付けられなかった (%s): %v", t.Remote.Bundle, err)
				}
				continue
			}
			if err := copyRepoTo(g, t.Host, t.GuestPath, work, markKey, o.LocalHead); err != nil {
				return err
			}
		}
	}
	if tmpDir != "" {
		if err := copyInTmp(g, tmpDir); err != nil {
			return err
		}
		defer finishTmp(g, tmpDir, work)
	}
	if err := copySkills(g, cfg.SkillsDirResolved(), cfg.SkillsMaxBytes()); err != nil {
		return err
	}
	if err := setupRules(g); err != nil {
		return err
	}
	if err := ag.setup(g, cfg, providers, svc.Token); err != nil {
		return err
	}
	if remoteLogin {
		if err := setupRemoteAgent(g, cfg, providers, svc.Token); err != nil {
			return err
		}
	}
	if !noRelay {
		if err := setupHistory(g); err != nil {
			return err
		}
	}

	var remoteAccess *remote.Access
	startRemote := func() error {
		if remoteAccess != nil {
			return nil
		}
		ra, err := startRemoteAccess(g, cfg, work)
		if err != nil {
			return err
		}
		remoteAccess = ra
		return nil
	}
	defer func() {
		if remoteAccess != nil {
			_ = remoteAccess.Close(context.Background())
		}
	}()
	if remoteLogin {
		if err := startRemote(); err != nil {
			return err
		}
	}

	if !o.Interactive {
		if noRelay {
			logf("エージェントを自動起動しない VM を非対話で起動している。終了するには SIGINT / SIGTERM を送る")
			stop := make(chan os.Signal, 1)
			signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
			defer signal.Stop(stop)
			<-stop
			return nil
		}
		// 端末が無い (自動テスト等): tmux を使わず stdin をそのまま VM のシェルへ流す。
		// 出力先が端末のこともあるので、OSC 52 (クリップボード操作) は抜き取って捨てる
		_ = g.stream("cd /work && exec bash -l", os.Stdin, guest.StripClipboard(os.Stdout), guest.StripClipboard(os.Stderr))
		return nil
	}

	session := "quagent-" + filepath.Base(work)
	// ブラウザや hub には per-run のアクセストークンだけを渡し、VM 内の
	// opencode バックグラウンドサービスへの認証はプロキシが代理する。
	var opencodeWeb *opencodeweb.Server
	defer func() {
		if opencodeWeb != nil {
			opencodeWeb.Close()
		}
	}()
	ensureOpencodeWeb := func() error {
		if opencodeWeb != nil {
			return nil
		}
		srv, err := opencodeweb.Start(opencodeweb.Options{
			CID:        g.cid,
			SocketPath: paths.OpenCodeSocket(work),
			ReloadPassword: func(context.Context) (string, error) {
				return readOpencodeServicePassword(g)
			},
		})
		if err != nil {
			return fmt.Errorf("opencode web プロキシを起動できない: %w", err)
		}
		opencodeWeb = srv
		logf("opencode web: %s", srv.URL())
		return nil
	}
	if o.Agent == "opencode" {
		if err := ensureOpencodeWeb(); err != nil {
			return err
		}
	}
	var filesRelay *filesRelay
	if o.Hub {
		fr, err := startFilesRelay(paths.FilesSocket(work), g, logf)
		if err != nil {
			logf("ファイル中継の待ち受け socket を作れない: %v", err)
		} else {
			filesRelay = fr
			defer filesRelay.Close()
		}
	}
	// ブラウザの配色を hub が書き込むファイル。run が端末の配色を判定できなかった
	// (--theme が空の) ときだけ __attach が読み、色問い合わせに直接答える。これで
	// tmux クライアントの接続状況で配色が揺れない (デタッチで黒く転ぶのを防ぐ)。
	themeFile := filepath.Join(work, "theme")
	// Web 遠隔操作 (hub) への登録。登録はオプトインで、hub が居なくても run は続ける。
	// 自身の state に socket を置くので、後から起動した hub が状態を走査して
	// 能動的に接続してくる (hub の再起動で orphan にならない)。
	hubRegistered := false
	hubReady := false // 登録に成功し、再発見用の state socket も用意できた
	hubSessURL := ""  // フォーク後に案内するセッション画面の URL
	var hubErr error
	if o.Hub {
		req := hubRequest(session, work, repoName, hubRepoDisplay(targets), o.Agent, o.Remote, themeFile, hub.NewInstanceID())
		if opencodeWeb != nil {
			req.OpenCode = opencodeWeb.Sock()
		}
		if filesRelay != nil {
			req.Files = filesRelay.Sock()
		}
		runSrv, err := hub.ListenRun(paths.RunSocket(work), req, func(s string) { logf("%s", s) })
		if err != nil {
			logf("hub 用の待ち受け socket を作れない: %v", err)
		} else {
			defer runSrv.Close()
			con.SetHubReissue(runSrv.Reissue)
		}
		reg, err := hubDial(req)
		if err != nil {
			hubErr = err
			if runSrv != nil {
				logf("hub に登録できない: %v (hub を起動すると run の状態から再発見される)", err)
			} else {
				logf("hub に登録できない: %v (quagent hub を起動してから再実行すると遠隔操作できる)", err)
			}
		} else {
			defer reg.Close()
			hubRegistered = true
			if runSrv != nil {
				runSrv.Attach(reg)
				hubReady = true
			} else {
				con.SetHubReissue(reg.Reissue)
			}
			if reg.HubVersionStatus != hub.VersionMatch {
				logf("hub の登録プロトコルの版を確認: %s (hub=%d, run=%d)",
					reg.HubVersionStatus, reg.HubVersion, hub.ProtocolVersion)
			}
			logf("hub に登録した。スマホから開く: %s", reg.URL())
			hubSessURL = hubSessionURL(reg, filepath.Base(work), o.Agent)
		}
	}
	// hub が起動した子は登録が成功したことを前提にしている。登録できなければ
	// 終了して hub 側で起動失敗として扱わせる (PR #169 の起動経路)。
	if o.hubLaunched && !hubRegistered {
		if hubErr != nil {
			return fmt.Errorf("hub に登録できない: %w", hubErr)
		}
		return fmt.Errorf("hub に登録できない")
	}

	// 端末の配色を決めてエージェントに伝える。tmux のクライアント接続状況で答えが
	// 揺れないよう、色問い合わせには __attach が直接答える (internal/guest/osc.go)。
	termTheme := resolveTermTheme(o.TermTheme)
	switch {
	case termTheme != "":
		logf("端末の配色: %s (エージェントの色問い合わせに直接答える)", termTheme)
	case o.Hub:
		logf("端末の配色を判定できない。ブラウザの配色を %s に記録し、接続中はそれで答える", themeFile)
	default:
		logf("端末の配色を判定できない。必要なら --term-theme light|dark で固定できる")
	}

	// hub が起動した子は、登録が済んだ時点で標準入出力を run.log へ付け替える。
	// hub へのパイプにつないだままだと、hub の終了後にログを書いた瞬間に
	// 読み口の無いパイプへの書き込みで SIGPIPE を受ける (runMain で無視して
	// いるので死なないが、ログの行き先も hub の起動ログに残らない)。付け替えで
	// パイプが EOF になっても、hub 側は登録済みの起動を失敗扱いにしない
	// (internal/hub の finishLaunch)。付け替えに失敗しても落ちず、パイプの
	// まま続ける。
	if o.hubLaunched && o.forkReady == nil {
		if err := detachStdioToLog(work, false); err != nil {
			logf("標準入出力をログへ付け替えられない (パイプのまま続ける): %v", err)
		}
	}

	// --hub で起動した run は、VM の起動と hub 登録が済んでからバックグラウンドへ移る。
	// 登録できなかったときはフォークせず、そのまま端末の TUI で続ける。
	if o.forkReady != nil {
		if hubReady {
			if err := detachForkedChild(work, o.forkReady, hubSessURL); err != nil {
				return err
			}
			o.forkReady = nil
			o.headless = true
		} else {
			notifyForkStay(o.forkReady)
			o.forkReady = nil
		}
	}
	if o.headless {
		// 端末から切り離された後は、SIGINT / SIGTERM で終了操作を発火させる。
		go func() {
			select {
			case <-sigs:
				con.TriggerQuit()
			case <-con.Quit:
			}
		}()
	}

	cur := o.Agent
	for {
		if cur == "opencode" {
			if err := ensureOpencodeWeb(); err != nil {
				return err
			}
		}
		var agent []string
		if cur == NoneAgent && remoteLogin {
			if err := startRemote(); err != nil {
				return err
			}
			agent = []string{self, remoteStatusCommand, "--work", work}
		} else {
			agent = g.interactiveArgv(paneCommand, termTheme, themeFile)
		}
		consoleArgv := []string{self, consoleCommand, filepath.Join(work, "console.sock")}
		if o.headless {
			if err := runTmuxHeadless(session, agent, consoleArgv, con.Quit); err != nil {
				return err
			}
			// バックグラウンドでは次のエージェントを尋ねず、セッションの終了で run を終える。
			return nil
		}
		if err := runTmux(session, agent, consoleArgv, con.Quit); err != nil {
			return err
		}
		// 端末が戻ったら、VM を破棄する前に、同じ VM でエージェントを起動し直すか終了するかを尋ねる
		if o.AfterSession == nil {
			return nil
		}
		select {
		case <-con.Quit: // 承認コンソールから終了を指示された
			return nil
		default:
		}
		next, nextTools, discard := askRestart(o, cur, cfg, toolSelection, cfg.Agy.Subscription, agyRefreshSource(cfg), cfg.Codex.Subscription, codexRefreshSource(cfg))
		if next == "" {
			discardLogs = discard
			return nil
		}
		// 次のセッションの外部ツール選択を反映する。同じ選択なら上流接続を
		// 張り直さない。
		applyNextTools := func() {
			if slices.Equal(nextTools, toolSelection) {
				return
			}
			if err := applyToolSelection(toolRegistry, cfg, nextTools, con.Log); err != nil {
				logf("警告: 外部ツールの選択を切り替えられない (前の選択のまま): %s", exttool.SanitizeLogText(err.Error()))
				return
			}
			toolSelection = nextTools
		}
		if next == cur {
			applyNextTools()
			if next == "agy" {
				agyEgress.Open()
			} else if next == "codex" {
				codexEgress.Open()
			}
			continue
		}
		if err := switchAgent(g, cfg, next, providers, svc.Token, caCert); err != nil {
			logf("エージェントを %s に切り替えられない (%s のまま起動し直す): %v", next, cur, err)
			continue
		}
		applyNextTools()
		if next == "agy" {
			agyEgress.Open()
		} else {
			agyEgress.Revoke()
		}
		if next == "codex" {
			codexEgress.Open()
		} else {
			codexEgress.Revoke()
		}
		cur = next
	}
}

// warmupAgyHost はホスト側で agy を短時間起動してサブスク認証が通るか確かめる
// (通ればプロセスはすぐ終わる)。先に起動しておかないとゲスト側で失敗する
// ことがあるため、VM 起動前と agy への切り替え前に呼ぶ。
func warmupAgyHost(src antigravity.RefreshSource) error {
	logf("ホスト側で agy の起動確認中 (サブスク認証を通し、すぐ終了する)...")
	if err := antigravity.Warmup(context.Background(), src); err != nil {
		return err
	}
	logf("ホスト側の agy 起動確認 OK")
	return nil
}

// warmupCodexHost はホスト側で codex を短時間起動してサブスク認証が通るか確かめる。
func warmupCodexHost(src codex.RefreshSource) error {
	logf("ホスト側で codex の起動確認中 (サブスク認証を通し、すぐ終了する)...")
	if err := codex.Warmup(context.Background(), src); err != nil {
		return err
	}
	logf("ホスト側の codex 起動確認 OK")
	return nil
}

// askRestart は再起動フローの聞き取り。agy または codex (サブスク) が選ばれたらホスト側で
// 起動確認してから返す。確認に失敗したら VM は残したまま選び直しに戻る
// (next が空なら終了で、discardLogs がログを残さないか)。
func askRestart(o runOpts, cur string, cfg *config.Config, selected []string, agySubscription bool, agySrc antigravity.RefreshSource, codexSubscription bool, codexSrc codex.RefreshSource) (next string, nextTools []string, discardLogs bool) {
	tools, _ := cfg.ExternalTools()
	for {
		n, nextTools, discard := o.AfterSession(cur, restartChoices(cur), tools, selected)
		if n == "" {
			return "", nil, discard
		}
		if n == "agy" && agySubscription {
			if err := agyWarmup(agySrc); err != nil {
				logf("agy の起動確認に失敗したので選び直しに戻る (%s の VM は残っている): %v", cur, err)
				continue
			}
		}
		if n == "codex" && codexSubscription {
			if err := codexWarmup(codexSrc); err != nil {
				logf("codex の起動確認に失敗したので選び直しに戻る (%s の VM は残っている): %v", cur, err)
				continue
			}
		}
		return n, nextTools, false
	}
}

// agyWarmup はテストで差し替えられるよう変数にしておく (既定は warmupAgyHost)。
var agyWarmup = func(src antigravity.RefreshSource) error { return warmupAgyHost(src) }

// codexWarmup はテストで差し替えられるよう変数にしておく (既定は warmupCodexHost)。
var codexWarmup = func(src codex.RefreshSource) error { return warmupCodexHost(src) }

// codexEgressController は codex のサブスクリプションで一時的に開ける egress を管理する。
type codexEgressController struct {
	mu     sync.Mutex
	mgr    *access.Manager
	con    *console.Server
	egress []string
	open   bool
}

func (c *codexEgressController) Open() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.egress) == 0 || c.mgr == nil {
		return
	}
	if err := c.mgr.Preallow(c.egress); err != nil {
		logf("codex サブスクリプション: egress の開放に失敗: %v", err)
		return
	}
	c.open = true
	logf("codex サブスクリプション: %s への egress を一時的に開ける (起動時の確認用。初回の推論が通ったら閉じる)", strings.Join(c.egress, ", "))
}

func (c *codexEgressController) Revoke() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.open || c.mgr == nil {
		return
	}
	revoked, err := c.mgr.Revoke(c.egress)
	if err != nil {
		logf("codex サブスクリプション: egress の取り消しに失敗: %v", err)
		return
	}
	c.open = false
	if len(revoked) > 0 && c.con != nil {
		c.con.Log("codex の起動確認が済んだので一時 egress を閉じた (" + strings.Join(revoked, ", ") + ")")
	}
}

// agyEgressController は agy のサブスクリプションで一時的に開ける egress
// (ユーザー情報確認とプロフィール画像) を管理する。
type agyEgressController struct {
	mu     sync.Mutex
	mgr    *access.Manager
	con    *console.Server
	egress []string
	open   bool
}

func (c *agyEgressController) Open() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.egress) == 0 || c.mgr == nil {
		return
	}
	if err := c.mgr.Preallow(c.egress); err != nil {
		logf("agy サブスクリプション: egress の開放に失敗: %v", err)
		return
	}
	c.open = true
	logf("agy サブスクリプション: %s への egress を一時的に開ける (起動時の確認用。初回の推論が通ったら閉じる)", strings.Join(c.egress, ", "))
}

func (c *agyEgressController) Revoke() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.open || c.mgr == nil {
		return
	}
	revoked, err := c.mgr.Revoke(c.egress)
	if err != nil {
		logf("agy サブスクリプション: egress の取り消しに失敗: %v", err)
		return
	}
	c.open = false
	if len(revoked) > 0 && c.con != nil {
		c.con.Log("agy の起動確認が済んだので一時 egress を閉じた (" + strings.Join(revoked, ", ") + ")")
	}
}

// entrypointPath は VM の /entrypoint.sh の実体 (作業ユーザーのホーム)。/entrypoint.sh は
// ここへのシンボリックリンクで、作業ユーザーが VM を破棄せずに差し替えられる。
var entrypointPath = "/home/" + vm.GuestUser + "/.quagent-entrypoint.sh"

// restartChoices は再起動で選べるエージェント (API 中継の選択肢) を返す。
// remote login は起動時の設定のままで、エージェントの切り替えでは変わらない。
func restartChoices(current string) []string {
	return agentNames()
}

// switchAgent は動いている VM のまま、エージェントの設定と /entrypoint.sh だけを next のものに差し替える。
func switchAgent(g vmGuest, cfg *config.Config, next string, providers []string, token, caCert string) error {
	ag, ok := agents[next]
	if !ok {
		return fmt.Errorf("不明なエージェント %q", next)
	}
	if err := ag.setup(g, cfg, providers, token); err != nil {
		return err
	}
	entrypoint, _, _ := injectCA(ag.entrypoint, caCert)
	if err := g.writeFile(entrypointPath, []byte(entrypoint+"\n")); err != nil {
		return err
	}
	if out, err := g.sh("chmod 755 "+entrypointPath, nil); err != nil {
		return fmt.Errorf("%s の権限を変えられない: %v: %s", entrypointPath, err, out)
	}
	return nil
}

type opencodeServiceInfo struct {
	URL      string `json:"url"`
	Password string `json:"password"`
}

// parseOpencodeServiceInfo は opencode の service.json を解釈し、ループバックの
// HTTP サービスと空でないパスワードが書かれていることを確かめる。
func parseOpencodeServiceInfo(data []byte) (opencodeServiceInfo, error) {
	var info opencodeServiceInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return info, fmt.Errorf("service.json を読めない: %w", err)
	}
	if info.Password == "" {
		return info, fmt.Errorf("service.json のパスワードが空")
	}
	u, err := url.Parse(info.URL)
	if err != nil || u.Scheme != "http" || u.Hostname() == "" || u.Port() == "" {
		return info, fmt.Errorf("service.json の url が loopback HTTP ではない: %q", info.URL)
	}
	host := u.Hostname()
	if host != "localhost" {
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			return info, fmt.Errorf("service.json の url が loopback ではない: %q", info.URL)
		}
	}
	return info, nil
}

// opencodeServiceReadScript は VM 内の opencode バックグラウンドサービスの
// 状態ファイルを標準出力へ出すシェルスクリプトを返す。
func opencodeServiceReadScript() string {
	return `cat "${XDG_STATE_HOME:-$HOME/.local/state}/opencode/service.json"`
}

// readOpencodeServicePassword は VM の service.json を読み直し、上流サービスの
// パスワードを返す。サービスが起動・再起動して URL やパスワードが変わったときの
// 初回認証と 401 後の再認証に使う。
func readOpencodeServicePassword(g vmGuest) (string, error) {
	out, err := g.sh(opencodeServiceReadScript(), nil)
	if err != nil {
		return "", fmt.Errorf("opencode の service.json を読めない: %v: %s", err, out)
	}
	info, err := parseOpencodeServiceInfo(out)
	if err != nil {
		return "", err
	}
	return info.Password, nil
}

// finishTmp は VM の /work/.tmp を host の .tmp へ回収する。回収できなければ
// ディスクのイメージをログと一緒に残す (中身を手で取り出せるように)。
func finishTmp(g vmGuest, dir, work string) {
	files, size, err := collectTmp(g, dir)
	if err == nil {
		logf("VM の /work/.tmp から %d 件 (%d KiB) を %s へ回収した", files, (size+1023)>>10, dir)
		return
	}
	keep := filepath.Join(paths.LogsDir(), filepath.Base(work))
	if merr := os.MkdirAll(keep, 0o700); merr == nil {
		if rerr := os.Rename(filepath.Join(work, "tmp.img"), filepath.Join(keep, "tmp.img")); rerr == nil {
			logf("VM の /work/.tmp を回収できなかった (%v)。%d 件は回収済み。ディスクを %s に残した (ext4)", err, files, filepath.Join(keep, "tmp.img"))
			return
		}
	}
	logf("VM の /work/.tmp を回収できなかった: %v (%d 件は回収済み)", err, files)
}

// hostTimezone は host のタイムゾーン名 (例: Asia/Tokyo)。分からなければ空。
// tz database の名前でないもの ("JST-9" など) は VM で設定できないので使わない。
func hostTimezone() string {
	tz := strings.TrimPrefix(os.Getenv("TZ"), ":")
	if tz == "" {
		link, err := os.Readlink("/etc/localtime")
		if err != nil {
			return ""
		}
		_, tz, _ = strings.Cut(link, "zoneinfo/")
	}
	if tz == "" || strings.HasPrefix(tz, "/") || strings.Contains(tz, "..") || strings.ContainsAny(tz, " \t\n\"'") {
		return ""
	}
	if fi, err := os.Stat(filepath.Join("/usr/share/zoneinfo", tz)); err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	return tz
}

// sshUnits は VM で止める ssh のユニット。distro で名前が違う (Debian は ssh.*、
// Arch は sshd.*) ので両方挙げる。systemd-ssh-generator が vsock や unix ソケットを
// 見つけて作る sshd-vsock.socket / sshd-unix-local.socket も含めてすべて止める。
func sshUnits() []string {
	return []string{
		"sshd-vsock.socket", "sshd-unix-local.socket",
		"ssh.service", "ssh.socket",
		"sshd.service", "sshd.socket",
	}
}

// maskCmd は units を 1 つずつ mask して止める sh スクリプト。まとめて渡すと
// 存在しないユニットや別名 (Debian の sshd.service) が 1 つあるだけで全体が止まらない。
// 止まったかは host が checkSSHOff で確かめるので、ここでは失敗を問わない。
func maskCmd(units []string) string {
	return "for u in " + strings.Join(units, " ") + "; do systemctl mask --now $u; done 2>/dev/null; true"
}

// checkSSHOff は units が動いていないこと、および 22 番ポートの待ち受けも無いことを
// 確かめる。止められていなければ、ssh を開けたまま進めずに起動をやめる。
func checkSSHOff(g vmGuest, units []string) error {
	script := "for u in " + strings.Join(units, " ") + "; do systemctl is-active --quiet $u && echo $u; done"
	script += "; ss -Hln -A inet,vsock | awk '$5 ~ /:22$/ {print \"listen \" $5}'"
	out, err := g.sh(script+"; true", nil)
	if err != nil {
		return fmt.Errorf("ssh の停止を確かめられない: %v: %s", err, out)
	}
	if s := strings.TrimSpace(string(out)); s != "" {
		return fmt.Errorf("VM の ssh を止められなかった:\n%s", s)
	}
	return nil
}

// writeRunMeta は run の作業ディレクトリに meta.json (0600) を書く。
// ctl が run の id / repo / agent などを読むための補助で、無くても ctl は動く。
func writeRunMeta(work string, m runMeta) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(work, "meta.json"), append(b, '\n'), 0o600)
}

// lockRun は作業ディレクトリのロックを取る。プロセスが終われば (強制終了でも) 外れる。
func lockRun(work string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(work, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// sweepRuns は強制終了などで残った作業ディレクトリ (ロックが外れているもの) を、
// host 側のログだけ残して消す。
func sweepRuns() {
	entries, err := os.ReadDir(paths.RunsDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		dir := filepath.Join(paths.RunsDir(), e.Name())
		// 作られた直後 (まだロックを取っていない) の run を消さない
		if info, err := e.Info(); err != nil || time.Since(info.ModTime()) < time.Minute {
			continue
		}
		f, err := lockRun(dir)
		if err != nil {
			continue // 動いている run
		}
		f.Close()
		saveLogs(dir)
		if os.RemoveAll(dir) == nil {
			logf("前回の残骸を掃除した: %s", e.Name())
		}
	}
}

// clipboardSink は承認したクリップボードの中身の入れ方を設定から選ぶ。
func clipboardSink(c config.Clipboard) (func([]byte) error, error) {
	switch c.Method {
	case "", "tmux":
		return console.TmuxClipboard, nil
	case "osc52":
		return console.OSC52Clipboard("/dev/tty"), nil
	case "command":
		if len(c.Command) == 0 {
			return nil, fmt.Errorf("clipboard.method が command なら clipboard.command (例: [\"wl-copy\"]) が要る")
		}
		return console.CommandClipboard(c.Command), nil
	default:
		return nil, fmt.Errorf("clipboard.method は tmux / osc52 / command のどれか: %q", c.Method)
	}
}

// newCID は vsock の guest CID を選ぶ (3 以上。host 上で他の VM と被らないよう乱数)。
func newCID() uint32 {
	return 3 + uint32(rand.Int64N(1<<31-3))
}

// relayDenied は DNS で拒否したドメインを承認コンソールに流す。
func relayDenied(l *netns.Launcher, con *console.Server) {
	relayNames(l.Denied, con, "DNS で拒否: ")
}

// relayBlocked は透明プロキシが許可外の名前 (SNI/Host) で止めた Web 接続を流す。
func relayBlocked(l *netns.Launcher, con *console.Server) {
	relayNames(l.Blocked, con, "Web で拒否: ")
}

// relayTunnelBlocked は DNS トンネリングの疑いで拒否したドメインを承認コンソールに流す。
func relayTunnelBlocked(l *netns.Launcher, con *console.Server) {
	relayNames(l.TunnelBlocked, con, "DNS トンネリング検知・遮断: ")
}

// relayDLPBlocked は DLP コンテンツ検査で遮断したリクエストを承認コンソールに流す。
func relayDLPBlocked(l *netns.Launcher, con *console.Server) {
	relayNames(l.DLPBlocked, con, "Content Guard (DLP) 遮断: ")
}

// relayNames は名前の連打を抑えて承認コンソールに流す (同じ名前は 1 分に 1 回、
// 全体でも 1 分に 10 件まで)。
func relayNames(ch <-chan string, con *console.Server, prefix string) {
	last := map[string]time.Time{}
	var window time.Time
	var shown, dropped int
	for name := range ch {
		now := time.Now()
		if now.Sub(window) >= time.Minute {
			if dropped > 0 {
				con.Log(fmt.Sprintf("%sほか %d 件 (多すぎるので省略)", prefix, dropped))
			}
			window, shown, dropped = now, 0, 0
			// 覚えている名前も 1 分ごとに捨てる (ランダムな名前で膨らませない)
			clear(last)
		}
		if now.Sub(last[name]) < time.Minute {
			continue
		}
		last[name] = now
		if shown >= 10 {
			dropped++
			continue
		}
		shown++
		con.Log(prefix + name)
	}
}

// holdWindowName は pane のある窓の automatic-rename をいったん止め、元に戻す関数を返す。
func holdWindowName(pane string) func() {
	if pane == "" {
		return nil
	}
	out, err := exec.Command("tmux", "display-message", "-p", "-t", pane, "#{window_id}").Output()
	win := strings.TrimSpace(string(out))
	if err != nil || win == "" {
		return nil
	}
	// 窓ごとの設定 (-w、-g なし) があれば値を覚えておき、無ければ戻すときに外す
	local, _ := exec.Command("tmux", "show-options", "-wqv", "-t", win, "automatic-rename").Output()
	if exec.Command("tmux", "set-option", "-w", "-t", win, "automatic-rename", "off").Run() != nil {
		return nil
	}
	return func() {
		if v := strings.TrimSpace(string(local)); v != "" {
			_ = exec.Command("tmux", "set-option", "-w", "-t", win, "automatic-rename", v).Run()
		} else {
			_ = exec.Command("tmux", "set-option", "-wu", "-t", win, "automatic-rename").Run()
		}
	}
}

// hubRequest は hub への登録内容を組み立てる。登録プロトコルの版と、
// 二重登録を識別するための run インスタンス ID を含める。
func hubRequest(session, work, name, repo, agent string, remote bool, themeFile, instance string) hub.Request {
	return hub.Request{
		ID:        filepath.Base(work),
		Name:      name,
		Repo:      repo,
		Agent:     agent,
		Remote:    remote,
		Session:   session,
		Console:   filepath.Join(work, "console.sock"),
		Files:     paths.FilesSocket(work),
		ThemeFile: themeFile,
		Version:   hub.ProtocolVersion,
		Instance:  instance,
		LaunchID:  os.Getenv(hub.LaunchIDEnv),
	}
}

// hubDial は従来の run -> hub の dial 登録を行う (古い hub との互換のため残す)。
func hubDial(req hub.Request) (*hub.Registration, error) {
	sock := paths.HubSocket()
	if _, err := os.Stat(sock); err != nil {
		return nil, fmt.Errorf("hub の socket が無い (%s)", sock)
	}
	return hub.Register(sock, req, 5*time.Second)
}

// hubSessionURL は hub が発行したアクセス URL (基点 + /s/<シークレット>) から
// 基点を取り出し、この run のセッション画面の URL を組み立てる。基点が
// 読み取れないときは空を返し、案内は出しません。
func hubSessionURL(reg *hub.Registration, id, agent string) string {
	if reg == nil {
		return ""
	}
	u := reg.URL()
	i := strings.LastIndex(u, "/s/")
	if i <= 0 {
		return ""
	}
	path := "/session/" + id
	if agent == NoneAgent {
		path = "/sessions/" + id
	}
	return u[:i] + path
}

// hubRegister は Web 遠隔操作 (hub) にセッションを登録する。hub の socket が無ければ
// エラーを返す (呼び出し側は警告して続行する)。
func hubRegister(session, work, repo, agent, themeFile string) (*hub.Registration, error) {
	return hubRegisterAs(session, work, filepath.Base(repo), repo, agent, themeFile)
}

func hubRegisterAs(session, work, name, repo, agent, themeFile string) (*hub.Registration, error) {
	req := hubRequest(session, work, name, repo, agent, false, themeFile, hub.NewInstanceID())
	return hubDial(req)
}

// runTmux は上にエージェント、下に承認コンソールを置いた tmux セッションを作り、
// 端末から attach して終わるまで待つ。エージェントのペインが終わるとセッションごと閉じる。
func runTmux(session string, agent, consoleArgv []string, quit <-chan struct{}) error {
	return runTmuxSession(session, agent, consoleArgv, quit, true)
}

// runTmuxHeadless は同じ tmux セッションを作るが、端末には attach せずセッションの
// 終了 (エージェントの終了か、承認コンソール / hub からの終了指示) だけを待つ。
func runTmuxHeadless(session string, agent, consoleArgv []string, quit <-chan struct{}) error {
	return runTmuxSession(session, agent, consoleArgv, quit, false)
}

func runTmuxSession(session string, agent, consoleArgv []string, quit <-chan struct{}, attach bool) error {
	tmux := func(args ...string) error {
		if out, err := exec.Command("tmux", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("tmux %s: %v: %s", args[0], err, out)
		}
		return nil
	}
	agentSh := shellJoin(agent) + "; tmux kill-session -t " + shellQuote(session)
	if err := tmux("new-session", "-d", "-s", session, "-n", "quagent", "-x", "200", "-y", "50", "sh", "-c", agentSh); err != nil {
		return err
	}
	defer func() { _ = exec.Command("tmux", "kill-session", "-t", session).Run() }()
	// 窓の名前や外の端末のタイトルを書き換えたり、tmux を素通りして外の端末へ送ったり
	// させない (ペインのタイトルはエージェントが変えてよい)。$TMUX の中から使うと利用者の
	// tmux にこのセッションが出るので、どれもこのセッション・窓だけに設定する。
	for _, opt := range [][]string{
		{"-w", "allow-rename"}, {"-w", "automatic-rename"},
		{"-w", "allow-passthrough"}, {"", "set-titles"},
	} {
		target := session
		args := []string{"set-option"}
		if opt[0] != "" {
			target += ":"
			args = append(args, opt[0])
		}
		if err := tmux(append(args, "-t", target, opt[1], "off")...); err != nil {
			logf("%v", err)
		}
	}
	// セッションが終わったら、このセッションに繋いでいるクライアント (入れ子の
	// 内側の tmux など) を素直に終わらせる。previous にすると、破棄時に別の
	// セッションへ切り替わって外側の画面が乱れる。
	if err := tmux("set-option", "-t", session, "detach-on-destroy", "on"); err != nil {
		logf("%v", err)
	}
	// マウス操作を有効にして、承認コンソールのボタンクリックやスクロール、ペイン操作を行えるようにする
	if err := tmux("set-option", "-t", session, "mouse", "on"); err != nil {
		logf("%v", err)
	}
	// 複数のクライアント (ブラウザの hub など) が同時に見るときは、小さい方の
	// 大きさに合わせて共有ウィンドウを決める。大きい方に合わせると、小さい方の
	// 端末が大きい方の描画に引きずられて見切れる。
	if err := tmux("set-option", "-t", session, "window-size", "smallest"); err != nil {
		logf("%v", err)
	}
	if err := tmux(append([]string{"split-window", "-v", "-l", "30%", "-t", session + ":"}, consoleArgv...)...); err != nil {
		return err
	}
	_ = tmux("select-pane", "-t", session+":.0")

	if !attach {
		logf("tmux セッション %s をバックグラウンドで実行中 (エージェントを終了すると VM を破棄)", session)
		waitSession(session, nil, quit)
		return nil
	}
	logf("tmux セッション %s に接続 (エージェントを終了すると VM を破棄)", session)
	// $TMUX の中から使ったときも switch-client せず、その場の窓の中で入れ子の tmux
	// として attach する。外側のセッションを切り替えないので、終了すると元の
	// シェルに戻る。起動した窓では quagent (の tmux attach) が前面のコマンドに
	// なるので、automatic-rename で窓の名前が変わらないよう終わるまで止める。
	if os.Getenv("TMUX") != "" {
		if restore := holdWindowName(os.Getenv("TMUX_PANE")); restore != nil {
			defer restore()
		}
	}

	// 通常の端末からも、$TMUX の中からも attach する。Ctrl-b d でデタッチされても、
	// 戻るためだけに別に SSH を張らなくて済むよう、同じ端末のここで再アタッチを促す。
	for {
		att, err := attachSession(session)
		if err != nil {
			return err
		}
		if waitSession(session, att, quit) {
			return nil
		}
		if exec.Command("tmux", "has-session", "-t", session).Run() != nil {
			return nil // デタッチと同時にセッションも終わっていた
		}
		if !askReattach(session) {
			return nil
		}
	}
}

// attachSession は tmux セッションへ端末つきで接続し、クライアントが終了したら閉じる
// channel を返す。$TMUX の中から呼ばれたときは、同じサーバーのセッションへ
// 「入れ子のクライアント」として繋ぐ。tmux は既定で入れ子を拒否するため、この
// 子プロセスだけ TMUX / TMUX_PANE を外し、ソケットは -S で明示する。
func attachSession(session string) (<-chan struct{}, error) {
	args := []string{"attach-session", "-t", session}
	env := os.Environ()
	if v := os.Getenv("TMUX"); v != "" {
		if i := strings.IndexByte(v, ','); i >= 0 {
			v = v[:i]
		}
		if v != "" {
			args = append([]string{"-S", v}, args...)
			env = envWithout(env, "TMUX", "TMUX_PANE")
		}
	}
	att := exec.Command("tmux", args...)
	att.Env = env
	att.Stdin, att.Stdout, att.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := att.Start(); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() { _ = att.Wait(); close(done) }()
	return done, nil
}

// envWithout は env から key=value の行を除いたものを返す。
func envWithout(env []string, keys ...string) []string {
	drop := make(map[string]bool, len(keys))
	for _, k := range keys {
		drop[k] = true
	}
	out := make([]string, 0, len(env))
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		if drop[k] {
			continue
		}
		out = append(out, e)
	}
	return out
}

// waitSession はセッションが終わるか quit されるまで見張る。attach クライアント (att) が
// あれば、それが戻った (デタッチ) ときだけ false を返す。セッションが終わった (quit を
// 含む) ときは true を返す。att が nil のときはセッションが終わるまで待ち、常に true を返す。
func waitSession(session string, att <-chan struct{}, quit <-chan struct{}) bool {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-quit:
			// セッションを閉じれば attach も戻る。端末を返してから後始末に進む
			_ = exec.Command("tmux", "kill-session", "-t", session).Run()
			if att != nil {
				<-att
			}
			return true
		case <-tick.C:
		}
		if exec.Command("tmux", "has-session", "-t", session).Run() != nil {
			if att != nil {
				<-att
			}
			return true
		}
		if att == nil {
			continue
		}
		select {
		case <-att:
			return false
		default:
		}
	}
}

// reattachPrompt はデタッチしたときに出す案内。別の端末から戻るコマンドも残す。
func reattachPrompt(session string) string {
	return fmt.Sprintf("デタッチ中。Enter で再アタッチ、q + Enter で終了 "+
		"(別の端末からは: tmux attach -t %s)", session)
}

// askReattach はデタッチ後に、その場で再アタッチするかを尋ねる。再アタッチするなら true。
// 端末から使っていないときは入力を待たず、案内だけ出して false を返す。
func askReattach(session string) bool {
	if !isTerminal(os.Stdin) {
		logf("%s", reattachPrompt(session))
		return false
	}
	fmt.Fprint(os.Stderr, reattachPrompt(session)+": ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return false
	}
	return reattachAnswer(line)
}

// reattachAnswer は入力行が「再アタッチする」を意味するかを返す (Enter などの空行や
// q / Q 以外は再アタッチ)。
func reattachAnswer(line string) bool {
	s := strings.TrimSpace(line)
	return s != "q" && s != "Q"
}

func shellJoin(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = shellQuote(a)
	}
	return strings.Join(q, " ")
}

func repoRoot(dir string) (string, error) {
	if dir == "" {
		dir = "."
	}
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", fmt.Errorf("git repo ではない: %s (git 管理外のディレクトリを渡すなら --copy を付ける)", dir)
	}
	return strings.TrimSpace(string(out)), nil
}

// unavailablePublisher は PR を作れない run 用の PRPublisher。
type unavailablePublisher struct{ reason string }

func (p unavailablePublisher) Publish(pr.Request) (pr.Result, error) {
	return pr.Result{}, fmt.Errorf("%s", p.reason)
}

// copyRepo は host で checkout しているブランチを履歴ごと (git bundle) VM の /work に
// 取り込み、同じ名前で checkout する。単一リポジトリ用の従来の入口。
func copyRepo(g vmGuest, repo, work, markKey string, localHead bool) error {
	return copyRepoTo(g, repo, "/work", work, markKey, localHead)
}

// copyRepoTo は host で checkout しているブランチを履歴ごと (git bundle) VM の
// guestDir に取り込み、同じ名前で checkout する。渡すのはそのブランチと origin の
// remote-tracking (origin に公開済みのもの) だけで、ほかのローカルブランチやタグは
// 渡さない。ブランチの先頭は既定では upstream (fetch 済みのもの) で、未 push の
// コミットは VM に見せない (localHead のときだけローカルの先頭)。未コミットの変更も
// 渡らない。guestDir が空でなくても取り込めるよう clone ではなく init + fetch にする
// (.tmp のマウント先があってもよい)。
func copyRepoTo(g vmGuest, repo, guestDir, work, markKey string, localHead bool) error {
	src, dst, checkout, err := pickHead(repo, localHead)
	if err != nil {
		return err
	}
	// shallow clone の境界は bundle に載らない。ゲスト側にも同じ shallow を書いて、
	// 取り込み時に境界の親を辿らないようにする (辿ると欠けた object で失敗する)。
	shallow, err := shallowBoundary(repo)
	if err != nil {
		return err
	}
	bundle := filepath.Join(work, "repo.bundle")
	if out, err := exec.Command("git", "-C", repo, "bundle", "create", "-q", bundle, src, "--remotes=origin").CombinedOutput(); err != nil {
		return fmt.Errorf("git bundle に失敗: %v: %s", err, out)
	}
	name, email, err := gitIdentity(repo)
	if err != nil {
		return err
	}
	return copyBundleTo(g, bundle, guestDir, src, dst, checkout, shallow, markKey, name, email)
}

// copyBundleTo は host の git bundle を VM の guestDir へ取り込み、checkout する。
// bundle は /tmp/repo.bundle へ流し込み、取り込み後に消す。捨て鍵の転送と
// git の利用者設定もここで行う (ローカル repo とリモート repo で共通)。
func copyBundleTo(g vmGuest, bundle, guestDir, src, dst, checkout string, shallow []byte, markKey, name, email string) error {
	f, err := os.Open(bundle)
	if err != nil {
		return err
	}
	defer f.Close()
	if out, err := g.sh("cat > /tmp/repo.bundle", f); err != nil {
		return fmt.Errorf("bundle の転送に失敗: %v: %s", err, out)
	}
	key, err := os.ReadFile(markKey)
	if err != nil {
		return err
	}
	if out, err := g.sh("mkdir -p ~/.ssh && umask 077 && cat > ~/.ssh/quagent-mark", bytes.NewReader(key)); err != nil {
		return fmt.Errorf("捨て鍵の転送に失敗: %v: %s", err, out)
	}
	pub, err := os.ReadFile(markKey + ".pub")
	if err != nil {
		return err
	}
	// VM 内の git log でも署名を確かめられるようにする (無いとエラーが出て紛らわしい)
	if out, err := g.sh("cat > ~/.ssh/quagent-allowed-signers", strings.NewReader("* "+string(pub))); err != nil {
		return fmt.Errorf("捨て鍵の公開鍵の転送に失敗: %v: %s", err, out)
	}
	// コミットは利用者の名前で作り (host と同じ user.name / user.email)、run ごとの
	// 捨て鍵で署名して「VM で作った」印にする。利用者の鍵での署名は PR 化のときに host で行う。
	script := "set -e\n" + guestGitIdentityScript(name, email) + repoImportScript("/tmp/repo.bundle", guestDir, name, email, shallow, src, dst, checkout)
	if out, err := g.sh(script, nil); err != nil {
		return fmt.Errorf("VM 内での取り込みに失敗 (%s): %v: %s", guestDir, err, out)
	}
	return nil
}

// guestGitIdentityScript は VM の git に利用者の名前と捨て鍵の署名設定を入れる。
func guestGitIdentityScript(name, email string) string {
	return `git config --global user.name ` + shellQuote(name) + `
git config --global user.email ` + shellQuote(email) + `
git config --global gpg.format ssh
git config --global user.signingkey ~/.ssh/quagent-mark
git config --global gpg.ssh.allowedSignersFile ~/.ssh/quagent-allowed-signers
git config --global commit.gpgsign true
git config --global tag.gpgsign false
`
}

// repoImportScript は VM の guestDir に bundle を取り込んで checkout する
// シェルの断片。ローカル repo とリモート repo の両方で同じ経路を使う。
func repoImportScript(bundle, guestDir, name, email string, shallow []byte, src, dst, checkout string) string {
	shallowCmd := ""
	if len(shallow) > 0 {
		shallowCmd = "printf '%s' " + shellQuote(string(shallow)) + " > .git/shallow\n"
	}
	enter := "cd /work"
	if guestDir != "/work" {
		enter = "mkdir -p " + shellQuote(guestDir) + "\ncd " + shellQuote(guestDir)
	}
	return enter + `
git init -q -b quagent-init
git config user.name ` + shellQuote(name) + `
git config user.email ` + shellQuote(email) + `
` + shallowCmd + `git fetch -q ` + shellQuote(bundle) + ` '+refs/remotes/*:refs/remotes/*' ` + shellQuote("+"+src+":"+dst) + `
git checkout -q ` + checkout + `
rm ` + shellQuote(bundle)
}

// shallowBoundary は repo が shallow clone のとき境界コミットの一覧 (.git/shallow)
// を返す。shallow でなければ nil を返す。
func shallowBoundary(repo string) ([]byte, error) {
	out, err := exec.Command("git", "-C", repo, "rev-parse", "--git-path", "shallow").Output()
	if err != nil {
		return nil, fmt.Errorf("shallow の場所を調べられない: %v", err)
	}
	path := strings.TrimSpace(string(out))
	if !filepath.IsAbs(path) {
		path = filepath.Join(repo, path)
	}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("shallow を読めない: %v", err)
	}
	return b, nil
}

// pickHead は VM に渡す先頭を決める。src は host の ref (bundle に入れるもの)、dst は
// VM で受ける ref、checkout は VM で git checkout に渡す引数。
func pickHead(repo string, localHead bool) (src, dst, checkout string, err error) {
	git := func(args ...string) string {
		out, _ := exec.Command("git", append([]string{"-C", repo}, args...)...).Output()
		return strings.TrimSpace(string(out))
	}
	ref := git("symbolic-ref", "-q", "HEAD")
	if !strings.HasPrefix(ref, "refs/heads/") {
		// detached HEAD: そのコミットを渡す。既定では origin などに公開済みのコミットに限る
		if !localHead && git("for-each-ref", "--count=1", "--contains", "HEAD", "refs/remotes") == "" {
			return "", "", "", fmt.Errorf("HEAD のコミットはどのリモートにも無い (未 push)。VM に渡すなら --local-head を付ける")
		}
		return "HEAD", "refs/quagent/head", "--detach refs/quagent/head", nil
	}
	name := strings.TrimPrefix(ref, "refs/heads/")
	if localHead {
		logf("%s をローカルの先頭で VM に渡す (未 push のコミットも渡る)", name)
		return ref, ref, shellQuote(name), nil
	}
	up := git("rev-parse", "--symbolic-full-name", name+"@{upstream}")
	if !strings.HasPrefix(up, "refs/remotes/") {
		return "", "", "", fmt.Errorf("%s に upstream (リモートのブランチ) が無い。ローカルの先頭を VM に渡すなら --local-head を付ける", name)
	}
	if n := git("rev-list", "--count", up+"..HEAD"); n != "" && n != "0" {
		logf("%s の未 push のコミット %s 件は VM に渡さない (渡すなら --local-head)", name, n)
	}
	return up, ref, shellQuote(name), nil
}

// gitIdentity は repo で使われる user.name / user.email を返す (repo ごとの設定があれば
// そちら)。VM に渡すのはこの 2 つだけで、署名や認証の設定は渡さない。
func gitIdentity(repo string) (name, email string, err error) {
	get := func(key string) string {
		out, _ := exec.Command("git", "-C", repo, "config", "--get", key).Output()
		return strings.TrimSpace(string(out))
	}
	name, email = get("user.name"), get("user.email")
	if name == "" || email == "" {
		return "", "", fmt.Errorf("host の git に user.name / user.email が設定されていない (VM 内のコミットに使う)")
	}
	return name, email, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// indentBlock は s の各行を prefix で字下げする (cloud-config のブロックスカラー用)。
func indentBlock(s, prefix string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, line := range lines {
		if line != "" {
			lines[i] = prefix + line
		}
	}
	return strings.Join(lines, "\n")
}

// saveLogs は host 側のログだけを残す (VM のディスクや鍵は残さない)。
func saveLogs(work string) {
	dst := filepath.Join(paths.LogsDir(), filepath.Base(work))
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return
	}
	for _, name := range []string{"host.log", "launcher.log", "console.log", "run.log"} {
		if b, err := os.ReadFile(filepath.Join(work, name)); err == nil {
			_ = os.WriteFile(filepath.Join(dst, name), b, 0o600)
		}
	}
}
