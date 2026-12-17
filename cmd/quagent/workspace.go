package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/mcpsrv"
	"github.com/nananek/quagent/internal/pr"
)

// repoTarget は host の 1 つのリポジトリ (または --copy のディレクトリ) と、
// VM 内で置く場所。1 つだけなら従来どおり /work の直下に展開し、複数なら
// /work/<Name> に横並びに置く。
type repoTarget struct {
	Host      string
	Name      string
	GuestPath string
}

// repoInputs は --repo の指定をまとめる。どちらも空ならカレントディレクトリ。
func (o runOpts) repoInputs() []string {
	if len(o.Repos) > 0 {
		return o.Repos
	}
	if o.Repo != "" {
		return []string{o.Repo}
	}
	return []string{"."}
}

// resolveRepoTargets は渡されたパスから host のリポジトリを決める。
// git モードでは、git 管理外のディレクトリが複数の git リポジトリを直下に
// 持つ場合、それらをまとめて対象にする (横並びのワークスペース)。
func resolveRepoTargets(inputs []string, copyMode bool) ([]repoTarget, error) {
	if len(inputs) == 0 {
		inputs = []string{"."}
	}
	var hosts []string
	seen := map[string]bool{}
	addHost := func(h string) error {
		if seen[h] {
			return fmt.Errorf("同じリポジトリが複数指定されている: %s", h)
		}
		seen[h] = true
		hosts = append(hosts, h)
		return nil
	}
	for _, input := range inputs {
		if input == "" {
			input = "."
		}
		if copyMode {
			src, err := copySource(input)
			if err != nil {
				return nil, err
			}
			if err := addHost(src); err != nil {
				return nil, err
			}
			continue
		}
		top, err := repoRoot(input)
		if err == nil {
			if err := addHost(top); err != nil {
				return nil, err
			}
			continue
		}
		roots, rerr := gitWorkspaceRepos(input)
		if rerr != nil {
			return nil, rerr
		}
		if len(roots) == 0 {
			return nil, err
		}
		for _, root := range roots {
			if err := addHost(root); err != nil {
				return nil, err
			}
		}
	}
	if len(hosts) == 1 {
		return []repoTarget{{
			Host:      hosts[0],
			Name:      filepath.Base(hosts[0]),
			GuestPath: "/work",
		}}, nil
	}
	names := map[string]string{}
	targets := make([]repoTarget, 0, len(hosts))
	for _, host := range hosts {
		name := filepath.Base(host)
		if err := validateRepoName(name); err != nil {
			return nil, fmt.Errorf("%s: %w", host, err)
		}
		if prev, ok := names[name]; ok {
			return nil, fmt.Errorf("リポジトリ名が重複する: %q (%s と %s)。別のディレクトリ名にする", name, prev, host)
		}
		names[name] = host
		targets = append(targets, repoTarget{
			Host:      host,
			Name:      name,
			GuestPath: "/work/" + name,
		})
	}
	return targets, nil
}

// gitWorkspaceRepos は git 管理外のディレクトリの直下にある git リポジトリを返す。
func gitWorkspaceRepos(dir string) ([]string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("git repo ではない: %s (git 管理外のディレクトリを渡すなら --copy を付ける)", dir)
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	var roots []string
	for _, e := range entries {
		child := filepath.Join(abs, e.Name())
		info, err := os.Stat(child)
		if err != nil || !info.IsDir() {
			continue
		}
		top, err := repoRoot(child)
		if err != nil {
			continue
		}
		roots = append(roots, top)
	}
	sort.Strings(roots)
	return roots, nil
}

// validateRepoName は複数リポジトリを /work/<Name> に置くときのディレクトリ名を確かめる。
func validateRepoName(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("リポジトリ名が不正: %q", name)
	}
	if name == ".tmp" {
		return fmt.Errorf("リポジトリ名に .tmp は使えない (/work/.tmp と重なる)")
	}
	if strings.ContainsAny(name, "/") {
		return fmt.Errorf("リポジトリ名に使えない文字がある: %q", name)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("リポジトリ名に使えない文字がある: %q", name)
		}
	}
	return nil
}

// tmpSourceDir は --mount-tmp で受け渡す host 側 .tmp の親ディレクトリを返す。
// 複数リポジトリのときは、すべて同じ親の下にある場合だけその親を使う。
func tmpSourceDir(targets []repoTarget) (string, error) {
	if len(targets) == 1 {
		return targets[0].Host, nil
	}
	parent := filepath.Dir(targets[0].Host)
	for _, t := range targets[1:] {
		if filepath.Dir(t.Host) != parent {
			return "", fmt.Errorf("複数のリポジトリで --mount-tmp を使うには、すべて同じ親ディレクトリの下に置く (%s と %s)", targets[0].Host, t.Host)
		}
	}
	return parent, nil
}

// multiPublisher は複数リポジトリの PR をディレクトリ名で振り分ける。
type multiPublisher struct {
	pubs  map[string]*pr.Publisher
	names []string
}

func newMultiPublisher(pubs map[string]*pr.Publisher, names []string) *multiPublisher {
	return &multiPublisher{pubs: pubs, names: names}
}

func normalizeRepoRef(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "/work/")
	s = strings.TrimPrefix(s, "./")
	s = strings.TrimSuffix(s, "/")
	return s
}

func (m *multiPublisher) Publish(req pr.Request) (pr.Result, error) {
	name := normalizeRepoRef(req.Repo)
	if name == "" || name == "/work" || name == "." {
		return pr.Result{}, fmt.Errorf("repo を指定する (複数のリポジトリがある: %s)", strings.Join(m.names, ", "))
	}
	p, ok := m.pubs[name]
	if !ok {
		return pr.Result{}, fmt.Errorf("不明な repo %q (指定できるもの: %s)", req.Repo, strings.Join(m.names, ", "))
	}
	req.Repo = name
	res, err := p.Publish(req)
	if err != nil {
		return pr.Result{}, fmt.Errorf("%s: %w", name, err)
	}
	res.Repo = name
	return res, nil
}

// newWorkspacePublisher は対象リポジトリごとに PR の Publisher を作る。
// 1 つだけのときは従来どおり単一の Publisher を返す。
func newWorkspacePublisher(cfg *config.Config, targets []repoTarget, work string, g vmGuest, protected []string, markPub string, prApproval bool, con *console.Server) (mcpsrv.PRPublisher, error) {
	multi := len(targets) > 1
	pubs := make(map[string]*pr.Publisher, len(targets))
	names := make([]string, 0, len(targets))
	for _, t := range targets {
		forge, err := newPRForge(cfg, t.Host)
		if err != nil {
			return nil, err
		}
		pw := work
		approvalName := ""
		if multi {
			pw = filepath.Join(work, "pr", t.Name)
			approvalName = t.Name
		}
		p := &pr.Publisher{
			Repo: t.Host, Work: pw, Protected: protected, Forge: forge,
			GuestURL: g.gitURLAt(t.GuestPath), GitConfig: []string{"protocol.ext.allow=always"},
			MarkPub: strings.TrimSpace(markPub), MinInterval: 10 * time.Second,
		}
		if prApproval {
			repoName := approvalName
			p.Approve = func(req pr.Request) error {
				return con.AskPR(console.PRInfo{Repo: repoName, Branch: req.Branch, Base: req.Base, Title: req.Title, Body: req.Body, Draft: req.Draft})
			}
		}
		pubs[t.Name] = p
		names = append(names, t.Name)
	}
	if !multi {
		return pubs[targets[0].Name], nil
	}
	return newMultiPublisher(pubs, names), nil
}
