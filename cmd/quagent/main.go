// quagent — プロジェクトごとに使い捨て qemu VM を立て、egress を host 側で
// 制限したうえでコーディングエージェントを動かす。
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/dockerproxy"
	"github.com/nananek/quagent/internal/gradlewrap"
	"github.com/nananek/quagent/internal/guest"
	"github.com/nananek/quagent/internal/guestcli"
	"github.com/nananek/quagent/internal/hostsandbox"
	"github.com/nananek/quagent/internal/hostsvc"
	"github.com/nananek/quagent/internal/hub"
	"github.com/nananek/quagent/internal/image"
	"github.com/nananek/quagent/internal/netns"
	"github.com/nananek/quagent/internal/paths"
	"github.com/nananek/quagent/internal/proxycache"
	"github.com/nananek/quagent/internal/sandbox"
	"github.com/nananek/quagent/internal/tui"
	"github.com/nananek/quagent/internal/vmfiles"
)

const usage = `usage:
  quagent                                      TUI (VM の起動設定とベースイメージの管理)
  quagent image recipes                        使えるレシピ (OS) の一覧
  quagent image build [--refresh] [RECIPE]     ベースイメージを焼く (既定: arch)
  quagent image ls                             焼いたベースイメージの一覧
  quagent image rm IMAGE                       ベースイメージを消す
  quagent always ls | rm DOMAIN...              「以後確認しない」ドメインの一覧・取り消し
  quagent ctl list | watch | decide             承認の流れを読む・判断する (外部プロセス向け)
  quagent cache ls | clean [docker|go|cargo|npm|pypi|maven|gradle|pub|all]  ローカルキャッシュの一覧・削除
  quagent hub                                    Web 遠隔操作モードを起動 (Tailscale 越しにブラウザから操作)
  quagent hub set-password USERNAME              hub のパスワードログイン用ハッシュを設定 (パスワードは対話入力)
  quagent discord-hub                            Discord Bot の承認ハブを起動 (Bot トークンと Gateway 接続を集約)
  quagent run [--repo DIR]... [--remote-repo URL]... [--copy] [--work-size SIZE] [--image RECIPE] [--cpus N] [--mem MiB] [--agent opencode|claude|agy|codex|remote] [--allow "d1 d2"] [--tools "a,b"|all|none] [--with-tool NAME] [--without-tool NAME] [--mount-tmp] [--nested-virt] [--local-head] [--pr-approval[=false]] [--hub]
                                               VM を起動し、tmux でエージェントと承認コンソールを開く (--repo を複数指定すると /work/<名前> に横並びで渡す。--remote-repo は許可ホストのみ)
`

func main() {
	if err := dispatch(os.Args[1:]); err != nil {
		code := 1
		var ce *ctlExitError
		if errors.As(err, &ce) {
			code = ce.Code
		}
		fmt.Fprintf(os.Stderr, "quagent: %v\n", err)
		os.Exit(code)
	}
}

func dispatch(args []string) error {
	if len(args) == 0 {
		if !isTerminal(os.Stdin) {
			fmt.Fprint(os.Stderr, usage)
			os.Exit(2)
		}
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		tools, err := cfg.ExternalTools()
		if err != nil {
			return err
		}
		l, err := tui.Run(agentNames(), tools)
		if errors.Is(err, tui.ErrQuit) {
			return nil
		}
		if err != nil {
			return err
		}
		return runMain(runOpts{Repo: l.Repo, Repos: l.Repos, Recipe: l.Recipe, CPUs: l.CPUs, MemMiB: l.MemMiB,
			MountTmp: l.MountTmp, Copy: l.Copy, WorkSize: l.WorkSize,
			NestedVirt: l.NestedVirt, LocalHead: l.LocalHead, Agent: l.Agent, Remote: l.Remote, PRApproval: l.PRApproval, Interactive: true, Hub: l.Hub,
			Tools: l.Tools, ToolsSet: l.ToolsSet,
			AfterSession: afterSession})
	}
	switch args[0] {
	case netns.ChildCommand:
		if len(args) != 2 {
			return fmt.Errorf("%s: spec のパスが必要", netns.ChildCommand)
		}
		return netns.RunChild(args[1])
	case gradlewrap.GuestCommand:
		return gradlewrap.Run(args[1:])
	case guestCommand:
		if len(args) < 2 {
			return fmt.Errorf("%s: host の窓口のポートが必要", guestCommand)
		}
		port, err := strconv.ParseUint(args[1], 10, 32)
		if err != nil {
			return fmt.Errorf("%s: ポートが不正: %q", guestCommand, args[1])
		}
		var dockerPort uint32
		if len(args) >= 3 {
			if dp, err := strconv.ParseUint(args[2], 10, 32); err == nil {
				dockerPort = uint32(dp)
			}
		}
		remote := len(args) >= 4 && args[3] == "remote"
		return guest.Serve(hostsvc.GuestPort, uint32(port), dockerPort, remote)
	case cliCommand:
		return guestcli.Run(args[1:], guestcli.Options{})
	case vmfiles.GuestCommand:
		return vmfiles.RunGuest(os.Stdin, os.Stdout)
	case remoteStatusCommand:
		return cmdRemoteStatus(args[1:])
	case "cache":
		return cmdCache(args[1:])

	case execCommand:
		return cmdExec(args[1:])
	case sandbox.LauncherCommand:
		return sandbox.Run(args[1:])
	case sandbox.LauncherCommandSubbox:
		return sandbox.RunSubbox(args[1:])
	case sandbox.DockerBwrapCommand:
		return sandbox.RunDockerBwrap(args[1:])
	case dockerproxy.Command:
		return dockerproxy.Run(args[1:])
	case guest.CheckAgentChildCommand:
		if guest.IsDescendantOfAgent("/proc", os.Getppid()) {
			return nil
		}
		os.Exit(1)
		return nil
	case hostsandbox.LauncherCommand:
		if len(args) != 2 {
			return fmt.Errorf("%s: spec のパスが必要", hostsandbox.LauncherCommand)
		}
		return hostsandbox.Run(args[1])
	case attachCommand:
		return cmdAttach(args[1:])
	case consoleCommand:
		if len(args) != 2 {
			return fmt.Errorf("%s: socket のパスが必要", consoleCommand)
		}
		return console.RunClient(args[1])
	case "image":
		return cmdImage(args[1:])
	case "run":
		return cmdRun(args[1:])
	case "hub":
		return cmdHub(args[1:])
	case "discord-hub":
		return cmdDiscordHub(args[1:])
	case "always":
		return cmdAlways(args[1:])
	case "ctl":
		return cmdCtl(args[1:])
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	return nil
}

func cmdImage(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("image: recipes / build / ls / rm を指定する")
	}
	switch args[0] {
	case "recipes":
		rs, err := image.Recipes()
		if err != nil {
			return err
		}
		for _, r := range rs {
			fmt.Printf("%-10s %s (%s)\n", r.Name, r.Description, r.Source)
		}
		return nil
	case "build":
		fs := flag.NewFlagSet("image build", flag.ExitOnError)
		cpus := fs.Int("cpus", 4, "焼き込み VM の CPU 数")
		mem := fs.Int("mem", 4096, "焼き込み VM のメモリ (MiB)")
		refresh := fs.Bool("refresh", false, "クラウドイメージを取り直す")
		_ = fs.Parse(args[1:])
		name := image.DefaultRecipe
		if fs.NArg() > 0 {
			name = fs.Arg(0)
		}
		r, err := image.FindRecipe(name)
		if err != nil {
			return err
		}
		img, err := image.Build(r, image.BuildOpts{CPUs: *cpus, MemMiB: *mem, Refresh: *refresh}, os.Stderr)
		if err != nil {
			return err
		}
		fmt.Println(img.Path)
		return nil
	case "ls":
		imgs, err := image.List("")
		if err != nil {
			return err
		}
		for _, img := range imgs {
			fmt.Printf("%-10s %s  %5.1f GiB  %s\n", img.Recipe, img.Built.Format("2006-01-02 15:04"),
				float64(img.Size)/(1<<30), img.Path)
		}
		return nil
	case "rm":
		if len(args) != 2 {
			return fmt.Errorf("image rm: イメージのパスを 1 つ指定する")
		}
		imgs, err := image.List("")
		if err != nil {
			return err
		}
		for _, img := range imgs {
			if img.Path == args[1] || filepath.Base(img.Path) == args[1] {
				return image.Remove(img)
			}
		}
		return fmt.Errorf("そのイメージは無い: %s", args[1])
	default:
		return fmt.Errorf("image: 不明なサブコマンド %q", args[0])
	}
}

// stringListFlag は繰り返し指定できる文字列フラグ。
type stringListFlag []string

func (f *stringListFlag) String() string { return strings.Join(*f, ",") }
func (f *stringListFlag) Set(v string) error {
	*f = append(*f, v)
	return nil
}

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	var repos stringListFlag
	fs.Var(&repos, "repo", "VM に渡すディレクトリ (既定: cwd。繰り返し指定すると /work/<名前> に横並び。git repo なら履歴ごと、--copy ならそのまま)")
	var remoteRepos stringListFlag
	fs.Var(&remoteRepos, "remote-repo", "リモートリポジトリの URL (繰り返し指定可。1 件なら /work、複数なら /work/<名前> に横並び。設定 remote_repos.allowed_hosts で許可したホストのみ)")
	branch := fs.String("branch", "", "リモートリポジトリで checkout するブランチ (既定: 各リポジトリの既定ブランチ。複数を指定したときは全てに同じブランチ)")
	cpus := fs.Int("cpus", hub.DefaultLaunchCPUs, "VM の CPU 数")
	mem := fs.Int("mem", hub.DefaultLaunchMemMiB, "VM のメモリ (MiB)")
	recipe := fs.String("image", image.DefaultRecipe, "使うベースイメージのレシピ (quagent image recipes)")
	agent := fs.String("agent", DefaultAgent, "VM 内で動かすエージェント ("+strings.Join(agentNames(), " / ")+")")
	remoteLogin := fs.Bool("remote", false, "Tailscale 経由の remote login (SSH で VM へ入る) を有効にする。エージェントの選択とは独立")
	copyDir := fs.Bool("copy", false, "git の履歴ではなく、--repo (既定 cwd) のディレクトリをそのまま VM の /work へコピーする")
	workSize := fs.String("work-size", "", "--copy の /work ディスク容量 (例: 20G)。空ならコピー元から自動")
	mountTmp := fs.Bool("mount-tmp", false, "repo の .tmp と VM の /work/.tmp (64 MiB) を受け渡す (起動時にコピー、終了時に回収)")
	localHead := fs.Bool("local-head", false, "checkout 中のブランチをローカルの先頭 (未 push のコミットを含む) で渡す。既定は upstream の先頭")
	nested := fs.Bool("nested-virt", false, "VM の中で KVM を使えるようにする (VM の中で VM を動かすとき)")
	prApproval := fs.Bool("pr-approval", hub.DefaultLaunchPRApproval, "PR の作成を承認コンソールで確認してから push する (既定: true)")
	allow := fs.String("allow", "", "egress を許すドメイン (空白区切り)。LLM API は認証プロキシ経由なので不要")
	tools := fs.String("tools", "", "このセッションへ渡す外部ツール (tool_servers / mcp_servers の名前をカンマ区切り、all で全部、none で無し)。未指定なら設定の enabled")
	var withTools, withoutTools stringListFlag
	fs.Var(&withTools, "with-tool", "既定に加えてこのセッションへ渡す外部ツール (繰り返し指定可)")
	fs.Var(&withoutTools, "without-tool", "既定から外してこのセッションへ渡さない外部ツール (繰り返し指定可)")
	hubReg := fs.Bool("hub", false, "Web 遠隔操作 (quagent hub) にこのセッションを登録する")
	termTheme := fs.String("term-theme", "auto", "端末の配色 (auto / light / dark)。auto は起動した端末の背景色から判定し、エージェントの色問い合わせに直接答える")
	_ = fs.Parse(args)
	toolsSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "tools" {
			toolsSet = true
		}
	})
	if toolsSet && (len(withTools) > 0 || len(withoutTools) > 0) {
		return fmt.Errorf("--tools と --with-tool / --without-tool は同時に指定できない")
	}
	// all は設定にある全部を明示選択として扱うため、名前の一覧へ展開する。
	var toolSelection []string
	if toolsSet {
		switch strings.TrimSpace(*tools) {
		case "all":
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			configured, err := cfg.ExternalTools()
			if err != nil {
				return err
			}
			for _, tool := range configured {
				toolSelection = append(toolSelection, tool.Name)
			}
		case "none", "":
			toolSelection = []string{}
		default:
			for _, name := range strings.FieldsFunc(*tools, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
				toolSelection = append(toolSelection, name)
			}
		}
	}
	singleRepo := ""
	if len(repos) == 1 {
		singleRepo = repos[0]
	}
	interactive := isTerminal(os.Stdin)
	o := runOpts{
		Repo:         singleRepo,
		Repos:        repos,
		RemoteRepos:  remoteRepos,
		Branch:       *branch,
		Recipe:       *recipe,
		CPUs:         *cpus,
		MemMiB:       *mem,
		Allow:        strings.Fields(*allow),
		Interactive:  interactive,
		Copy:         *copyDir,
		WorkSize:     *workSize,
		MountTmp:     *mountTmp,
		NestedVirt:   *nested,
		LocalHead:    *localHead,
		Agent:        *agent,
		Remote:       *remoteLogin,
		PRApproval:   *prApproval,
		Hub:          *hubReg,
		TermTheme:    *termTheme,
		Tools:        toolSelection,
		ToolsSet:     toolsSet,
		WithTools:    withTools,
		WithoutTools: withoutTools,
	}
	if interactive {
		o.AfterSession = afterSession
	}
	return runMain(o)
}

// afterSession はエージェントのセッションが終わったあとに TUI で次の操作を尋ねる。
// 起動し直すならエージェント名と次の外部ツール選択を、終了なら空を返す
// (終了のときだけログの扱いも尋ねる)。
func afterSession(current string, choices []string, tools []config.ExternalTool, selected []string) (next string, nextTools []string, discardLogs bool) {
	c := tui.AfterSession(choices, current, tools, selected)
	if c.Restart {
		return c.Agent, c.Tools, false
	}
	return "", nil, c.DiscardLogs
}

func cmdAlways(args []string) error {
	if len(args) == 0 || args[0] == "ls" {
		list, err := access.LoadAlways(access.AlwaysPath())
		if err != nil {
			return err
		}
		for _, d := range list {
			fmt.Println(d)
		}
		return nil
	}
	if args[0] == "rm" && len(args) > 1 {
		removed, err := access.RemoveAlways(access.AlwaysPath(), args[1:])
		if err != nil {
			return err
		}
		if len(removed) == 0 {
			return fmt.Errorf("一覧に無い: %s", strings.Join(args[1:], " "))
		}
		fmt.Println("取り消した:", strings.Join(removed, " "), "(動いている VM には次の起動から効く)")
		return nil
	}
	return fmt.Errorf("always: ls か rm DOMAIN... を指定する")
}

func cmdCache(args []string) error {
	cacheDir := paths.ProxyCacheDir()
	if len(args) == 0 || args[0] == "ls" {
		stats, err := proxycache.InspectCache(cacheDir)
		if err != nil {
			return err
		}
		var totalBytes int64 = stats.TotalBlobBytes
		for _, es := range stats.Packages {
			totalBytes += es.TotalBytes
		}

		fmt.Printf("キャッシュ状況 (%s):\n", cacheDir)
		fmt.Printf("  docker: %d レイヤー (%s)\n", stats.TotalBlobs, proxycache.FormatSize(stats.TotalBlobBytes))
		for _, eco := range []string{"go", "cargo", "npm", "pypi", "maven", "gradle", "pub"} {
			if es, ok := stats.Packages[eco]; ok {
				fmt.Printf("  %s: %d ファイル (%s)\n", eco, es.TotalFiles, proxycache.FormatSize(es.TotalBytes))
			} else {
				fmt.Printf("  %s: なし\n", eco)
			}
		}
		fmt.Printf("  合計使用量: %s\n", proxycache.FormatSize(totalBytes))

		if len(stats.Images) > 0 {
			fmt.Println("  キャッシュされた Docker イメージ:")
			for _, img := range stats.Images {
				fmt.Printf("    - %s/%s:%s (取得日時: %s)\n",
					img.Registry, img.Repository, img.Reference,
					img.CachedAt.Format("2006-01-02 15:04:05"))
			}
		}
		return nil
	}
	if args[0] == "clean" || args[0] == "clear" || args[0] == "rm" {
		target := "all"
		if len(args) > 1 {
			target = args[1]
		}
		stats, _ := proxycache.InspectCache(cacheDir)
		freedSize := ""
		if stats != nil {
			var total int64
			if target == "all" {
				total = stats.TotalBlobBytes
				for _, es := range stats.Packages {
					total += es.TotalBytes
				}
			} else if target == "docker" {
				total = stats.TotalBlobBytes
			} else if es, ok := stats.Packages[target]; ok {
				total = es.TotalBytes
			}
			if total > 0 {
				freedSize = proxycache.FormatSize(total)
			}
		}

		if target == "all" {
			if err := proxycache.CleanCache(cacheDir); err != nil {
				return fmt.Errorf("キャッシュ削除失敗: %w", err)
			}
			if freedSize != "" {
				fmt.Printf("キャッシュを全削除しました (%s 解放)\n", freedSize)
			} else {
				fmt.Println("キャッシュを全削除しました")
			}
			return nil
		}

		if err := proxycache.CleanEcosystemCache(cacheDir, target); err != nil {
			return err
		}
		if freedSize != "" {
			fmt.Printf("%s キャッシュを削除しました (%s 解放)\n", target, freedSize)
		} else {
			fmt.Printf("%s キャッシュを削除しました\n", target)
		}
		return nil
	}
	return fmt.Errorf("cache: ls または clean [docker|go|cargo|npm|pypi|maven|gradle|pub|all] を指定してください")
}

// consoleCommand は承認コンソール UI を動かす隠しサブコマンド名。
const consoleCommand = "__console"

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
