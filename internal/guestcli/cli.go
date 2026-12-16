package guestcli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/control"
)

// Options は CLI の接続先と出力先。テストで差し替える。
type Options struct {
	BaseURL   string
	TokenPath string
	Stdout    io.Writer
	Stderr    io.Writer
}

// defaultBaseURL は guest 内から host 窓口 (relay) を見る URL。
const defaultBaseURL = "http://quagent.host:7070"

// Run はゲスト内の `quagent` コマンドを実行する。
func Run(args []string, o Options) error {
	if o.Stdout == nil {
		o.Stdout = os.Stdout
	}
	if o.Stderr == nil {
		o.Stderr = os.Stderr
	}
	if len(args) == 0 {
		fmt.Fprint(o.Stdout, Skill)
		return nil
	}
	switch args[0] {
	case "help", "skill", "-h", "--help":
		fmt.Fprint(o.Stdout, Skill)
		return nil
	case "net":
		return runNet(args[1:], o)
	case "header":
		return runHeader(args[1:], o)
	case "pr":
		return runPR(args[1:], o)
	default:
		return fmt.Errorf("不明なサブコマンド %q (quagent help を参照)", args[0])
	}
}

func loadClient(o Options) (*control.Client, error) {
	path := o.TokenPath
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("ホームディレクトリを取れない: %w", err)
		}
		path = filepath.Join(home, ".quagent", "remote-token")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("remote agent のトークンを読めない (%s): %w", path, err)
	}
	token := strings.TrimSpace(string(b))
	if token == "" {
		return nil, fmt.Errorf("remote agent のトークンが空 (%s)", path)
	}
	base := o.BaseURL
	if base == "" {
		base = defaultBaseURL
	}
	return control.NewClient(base, token), nil
}

func newFlags(name string, o Options) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func parseFlags(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return fmt.Errorf("使い方は quagent help を参照")
		}
		return err
	}
	return nil
}

func runNet(args []string, o Options) error {
	if len(args) == 0 {
		return fmt.Errorf("net: request / wait / release / list を指定する")
	}
	switch args[0] {
	case "request":
		fs := newFlags("net request", o)
		reason := fs.String("reason", "", "申請理由 (必須)")
		noWait := fs.Bool("no-wait", false, "承認待ちがあっても待ち切らず pending で返す")
		jsonOut := fs.Bool("json", false, "JSON で出力する")
		if err := parseFlags(fs, args[1:]); err != nil {
			return err
		}
		domains := fs.Args()
		if len(domains) == 0 {
			return fmt.Errorf("net request: ドメインを 1 つ以上指定する")
		}
		cl, err := loadClient(o)
		if err != nil {
			return err
		}
		res, err := cl.NetRequest(control.NetRequest{Domains: domains, Reason: *reason})
		if err != nil {
			return err
		}
		if res.Status == access.Pending && !*noWait {
			res, err = waitNet(cl, res.RequestID)
			if err != nil {
				return err
			}
		}
		return printDecision(o.Stdout, res, *jsonOut)

	case "wait":
		fs := newFlags("net wait", o)
		jsonOut := fs.Bool("json", false, "JSON で出力する")
		if err := parseFlags(fs, args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("net wait: request_id を 1 つ指定する")
		}
		id, err := strconv.Atoi(fs.Arg(0))
		if err != nil {
			return fmt.Errorf("request_id が数値ではない: %q", fs.Arg(0))
		}
		cl, err := loadClient(o)
		if err != nil {
			return err
		}
		res, err := waitNet(cl, id)
		if err != nil {
			return err
		}
		return printDecision(o.Stdout, res, *jsonOut)

	case "release":
		fs := newFlags("net release", o)
		jsonOut := fs.Bool("json", false, "JSON で出力する")
		if err := parseFlags(fs, args[1:]); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			return fmt.Errorf("net release: ドメインを 1 つ以上指定する")
		}
		cl, err := loadClient(o)
		if err != nil {
			return err
		}
		res, err := cl.NetRelease(fs.Args())
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(o.Stdout).Encode(res)
		}
		if len(res.Released) == 0 {
			fmt.Fprintln(o.Stdout, "解放したドメインは無い")
			return nil
		}
		fmt.Fprintf(o.Stdout, "解放した: %s\n", strings.Join(res.Released, ", "))
		return nil

	case "list":
		fs := newFlags("net list", o)
		jsonOut := fs.Bool("json", false, "JSON で出力する")
		if err := parseFlags(fs, args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return fmt.Errorf("net list: 想定しない引数 %q", fs.Arg(0))
		}
		cl, err := loadClient(o)
		if err != nil {
			return err
		}
		res, err := cl.NetList()
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(o.Stdout).Encode(res)
		}
		if len(res.Grants) == 0 {
			fmt.Fprintln(o.Stdout, "許可されているドメインは無い")
			return nil
		}
		for _, g := range res.Grants {
			if g.ExpiresAt != "" {
				fmt.Fprintf(o.Stdout, "%s\t(期限 %s)\n", g.Domain, g.ExpiresAt)
			} else {
				fmt.Fprintf(o.Stdout, "%s\n", g.Domain)
			}
		}
		return nil

	default:
		return fmt.Errorf("net: 不明なサブコマンド %q (request / wait / release / list)", args[0])
	}
}

func waitNet(cl *control.Client, id int) (control.Decision, error) {
	for {
		res, err := cl.NetWait(id)
		if err != nil {
			return res, err
		}
		if res.Status != access.Pending {
			return res, nil
		}
	}
}

func runHeader(args []string, o Options) error {
	if len(args) == 0 {
		return fmt.Errorf("header: request / wait / release / list を指定する")
	}
	switch args[0] {
	case "request":
		fs := newFlags("header request", o)
		headers := fs.String("headers", "", "追加で許可するヘッダ (カンマ区切り)")
		methods := fs.String("methods", "", "追加で許可するメソッド (カンマ区切り)")
		body := fs.Bool("body", false, "リクエストボディを許可する")
		reason := fs.String("reason", "", "申請理由 (必須)")
		noWait := fs.Bool("no-wait", false, "承認待ちがあっても待ち切らず pending で返す")
		jsonOut := fs.Bool("json", false, "JSON で出力する")
		if err := parseFlags(fs, args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("header request: ホスト名を 1 つ指定する")
		}
		cl, err := loadClient(o)
		if err != nil {
			return err
		}
		res, err := cl.HeaderRequest(control.HeaderRequest{
			Host:      fs.Arg(0),
			Headers:   splitList(*headers),
			Methods:   splitList(*methods),
			AllowBody: *body,
			Reason:    *reason,
		})
		if err != nil {
			return err
		}
		if res.Status == access.Pending && !*noWait {
			res, err = waitHeader(cl, res.RequestID)
			if err != nil {
				return err
			}
		}
		return printDecision(o.Stdout, res, *jsonOut)

	case "wait":
		fs := newFlags("header wait", o)
		jsonOut := fs.Bool("json", false, "JSON で出力する")
		if err := parseFlags(fs, args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("header wait: request_id を 1 つ指定する")
		}
		id, err := strconv.Atoi(fs.Arg(0))
		if err != nil {
			return fmt.Errorf("request_id が数値ではない: %q", fs.Arg(0))
		}
		cl, err := loadClient(o)
		if err != nil {
			return err
		}
		res, err := waitHeader(cl, id)
		if err != nil {
			return err
		}
		return printDecision(o.Stdout, res, *jsonOut)

	case "release":
		fs := newFlags("header release", o)
		jsonOut := fs.Bool("json", false, "JSON で出力する")
		if err := parseFlags(fs, args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("header release: ホスト名を 1 つ指定する")
		}
		host := fs.Arg(0)
		cl, err := loadClient(o)
		if err != nil {
			return err
		}
		if _, err := cl.HeaderRelease(host); err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(o.Stdout).Encode(map[string]string{"released": host})
		}
		fmt.Fprintf(o.Stdout, "解放した: %s\n", host)
		return nil

	case "list":
		fs := newFlags("header list", o)
		jsonOut := fs.Bool("json", false, "JSON で出力する")
		if err := parseFlags(fs, args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return fmt.Errorf("header list: 想定しない引数 %q", fs.Arg(0))
		}
		cl, err := loadClient(o)
		if err != nil {
			return err
		}
		res, err := cl.HeaderList()
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(o.Stdout).Encode(res)
		}
		if len(res.Relaxations) == 0 {
			fmt.Fprintln(o.Stdout, "緩和されているホストは無い")
			return nil
		}
		for _, r := range res.Relaxations {
			fmt.Fprintf(o.Stdout, "%s", r.Host)
			if len(r.AllowedHeaders) > 0 {
				fmt.Fprintf(o.Stdout, " headers=%s", strings.Join(r.AllowedHeaders, ","))
			}
			if len(r.AllowedMethods) > 0 {
				fmt.Fprintf(o.Stdout, " methods=%s", strings.Join(r.AllowedMethods, ","))
			}
			if r.AllowRequestBody {
				fmt.Fprint(o.Stdout, " body")
			}
			fmt.Fprintln(o.Stdout)
		}
		return nil

	default:
		return fmt.Errorf("header: 不明なサブコマンド %q (request / wait / release / list)", args[0])
	}
}

func waitHeader(cl *control.Client, id int) (control.Decision, error) {
	for {
		res, err := cl.HeaderWait(id)
		if err != nil {
			return res, err
		}
		if res.Status != access.Pending {
			return res, nil
		}
	}
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func runPR(args []string, o Options) error {
	if len(args) == 0 {
		return fmt.Errorf("pr: create を指定する")
	}
	if args[0] != "create" {
		return fmt.Errorf("pr: 不明なサブコマンド %q (create)", args[0])
	}
	fs := newFlags("pr create", o)
	branch := fs.String("branch", "", "PR にする /work のブランチ")
	title := fs.String("title", "", "PR タイトル")
	body := fs.String("body", "", "PR 本文")
	bodyFile := fs.String("body-file", "", "PR 本文を書いたファイルのパス")
	base := fs.String("base", "", "マージ先ブランチ (既定: origin の既定ブランチ)")
	draft := fs.Bool("draft", false, "ドラフト PR にする / 戻す")
	ready := fs.Bool("ready", false, "既存のドラフト PR をレビュー可能にする")
	jsonOut := fs.Bool("json", false, "JSON で出力する")
	if err := parseFlags(fs, args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("pr create: 想定しない引数 %q", fs.Arg(0))
	}
	if *draft && *ready {
		return fmt.Errorf("--draft と --ready は同時に指定できない")
	}
	if *branch == "" || *title == "" {
		return fmt.Errorf("--branch と --title が必要")
	}
	if *body != "" && *bodyFile != "" {
		return fmt.Errorf("--body と --body-file は同時に指定できない")
	}
	text := *body
	if *bodyFile != "" {
		b, err := os.ReadFile(*bodyFile)
		if err != nil {
			return fmt.Errorf("本文ファイルを読めない: %w", err)
		}
		text = string(b)
	}
	var draftPtr *bool
	if *draft {
		v := true
		draftPtr = &v
	} else if *ready {
		v := false
		draftPtr = &v
	}
	cl, err := loadClient(o)
	if err != nil {
		return err
	}
	res, err := cl.PRCreate(control.PRRequest{
		Branch: *branch, Title: *title, Body: text, Base: *base, Draft: draftPtr,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(o.Stdout).Encode(res)
	}
	verb := "更新"
	if res.Created {
		verb = "作成"
	}
	state := ""
	if res.Draft {
		state = " (ドラフト)"
	}
	fmt.Fprintf(o.Stdout, "PR を%s: %s%s\nbranch: %s\nbase: %s\nsigned: %d commits\n", verb, res.URL, state, res.Branch, res.Base, res.Signed)
	return nil
}

func printDecision(w io.Writer, d control.Decision, asJSON bool) error {
	if asJSON {
		return json.NewEncoder(w).Encode(d)
	}
	fmt.Fprintf(w, "status: %s\n", d.Status)
	if d.RequestID != 0 {
		fmt.Fprintf(w, "request_id: %d\n", d.RequestID)
	}
	if len(d.Domains) > 0 {
		fmt.Fprintf(w, "domains: %s\n", strings.Join(d.Domains, ", "))
	}
	if d.Host != "" {
		fmt.Fprintf(w, "host: %s\n", d.Host)
	}
	if d.Kind != "" {
		fmt.Fprintf(w, "kind: %s\n", d.Kind)
	}
	if d.ExpiresAt != "" {
		fmt.Fprintf(w, "expires_at: %s\n", d.ExpiresAt)
	}
	if d.Question != "" {
		fmt.Fprintf(w, "question: %s\n", d.Question)
	}
	if d.Message != "" {
		fmt.Fprintf(w, "message: %s\n", d.Message)
	}
	return nil
}
