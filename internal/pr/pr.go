// Package pr は guest のブランチを host 側で取り込み、署名して push し、PR を作る。
//
// forge (GitHub / Gitea) のトークンも利用者の署名鍵も VM に入れない。VM 内の
// コミットは run ごとの捨て鍵 (印) で署名させておき、host は guest の /work から
// ブランチを取り込んで、
// 印の付いたコミット (= VM で作ったもの) だけを利用者の鍵で署名し直して、host の
// repo の origin へ push する。host の repo に既にあるコミット (他人のものや未 push
// のもの) には一切触らない。push 先は固定で、保護ブランチには push しない。
// リモートに同名のブランチが既にあれば上書きしない。
package pr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// DefaultProtected は既定の保護ブランチ。
var DefaultProtected = []string{"main", "master", "develop"}

// 敵対的なエージェントに host の資源 (署名・ディスク・Git サーバー) を使い潰させない上限。
const (
	maxTitleRunes = 256
	maxNoteRunes  = 1000
	maxBodyBytes  = 60000
	maxNewCommits = 500 // 1 回の依頼で署名し直すコミット数
	maxBranches   = 10  // 1 回の run で PR にできるブランチ数
	minInterval   = 10 * time.Second
	maxFetchFile  = 2 << 30 // guest からの取り込みで書けるファイルの大きさ
	gitTimeout    = 10 * time.Minute
)

// Request はエージェントからの PR 作成・更新の依頼。
type Request struct {
	// Repo は複数リポジトリを /work/<名前> に渡したときのディレクトリ名。
	// 単一リポジトリのときは空。
	Repo   string
	Branch string
	Title  string
	Body   string
	// Base は PR の向き先。空なら origin の既定ブランチ。
	Base string
	// FromBranch は PR の基盤にした origin の既存ブランチ。空なら従来どおり。
	// 指定した場合はその先端から到達可能なコミットを署名し直さずそのまま使う。
	FromBranch string
	// Draft は PR をドラフトにするか。nil なら、作成時は通常の PR を作り、
	// 既存 PR のドラフト状態は変えない。
	Draft *bool
	// Note は承認者に見せる備考 (直前の質問への回答など)。空なら出さない。
	Note string
}

// StatusQuestion は承認者が判断の代わりに質問を返したことを表す Result.Status。
const StatusQuestion = "question"

// Result は依頼の結果。
type Result struct {
	Repo    string `json:"repo,omitempty"`
	URL     string `json:"url,omitempty"`
	Branch  string `json:"branch"`
	Base    string `json:"base"`
	Head    string `json:"head"`    // push したコミット
	Signed  int    `json:"signed"`  // 今回署名し直したコミット数
	Created bool   `json:"created"` // PR を新しく作った
	Draft   bool   `json:"draft"`   // 依頼後の PR のドラフト状態
	// Status は承認者から質問が返ったときだけ "question" になる。
	Status string `json:"status,omitempty"`
	// Question は承認者が返した質問文。質問が無ければ空。
	Question string `json:"question,omitempty"`
	// BranchesUsed / BranchesLimit / BranchesRemaining は、この run で PR に
	// したブランチ数・上限・残り。失敗した依頼でも現在の値を返す。
	BranchesUsed      int `json:"branches_used"`
	BranchesLimit     int `json:"branches_limit"`
	BranchesRemaining int `json:"branches_remaining"`
}

// BranchLimitError は 1 回の run で PR にできるブランチ数の上限に
// 達したことを示す。通常の失敗と区別できるよう専用の型にしている。
type BranchLimitError struct {
	Limit int
}

func (e *BranchLimitError) Error() string {
	return fmt.Sprintf("1 回の run で PR にできるブランチは %d 本まで (上限に達したため新しいブランチは作れない。既存ブランチの更新は可能)", e.Limit)
}

// Publisher は 1 つの run の PR 作成を担う。
type Publisher struct {
	Repo      string   // host の repo (origin と forge の対象)
	Work      string   // run の作業ディレクトリ
	GuestURL  string   // guest の repo を取り込む URL
	GitConfig []string // git に足す設定 (-c の値。ext:: 転送の許可など)
	Protected []string // 保護ブランチ
	// MarkPub は VM に渡した捨て鍵の公開鍵 (ssh 形式)。この鍵の署名がある
	// コミットだけを「VM で作ったもの」として署名し直す。
	MarkPub string
	// MinInterval は依頼と依頼の最小の間隔 (0 なら制限しない)。
	MinInterval time.Duration
	// Approve は push の前に承認を求める (nil なら確認なしで進む)。エラーを返すと
	// push も PR の作成もしない。base は既定ブランチを埋めた値。
	Approve func(Request) error
	// Forge は PR を作る (nil なら作らずに push まで)。テストで差し替える。
	Forge Forge

	mu        sync.Mutex
	bare      string
	markFP    string
	signed    map[string]string // VM のコミット -> 署名し直したコミット
	identity  [2]string         // 署名し直すコミットの committer (host の user.name / user.email)
	signCfg   []string          // 署名し直すときに足す -c (host の repo で効いている署名の設定)
	branches  map[string]bool   // この run で扱ったブランチ
	last      time.Time         // 前回の依頼の時刻
	remoteTip string            // 既に push 済みのブランチの先端 (無ければ空)
}

func (p *Publisher) gitIO(dir string, env []string, stdin io.Reader, args ...string) (string, error) {
	// 取り込んだ内容に由来する hooks は実行しない (bare repo にも念のため無効化)
	// 不正・破損した Git オブジェクトの取り込みを防ぐため transfer.fsckObjects を有効化する
	pre := []string{}
	for _, c := range p.GitConfig {
		pre = append(pre, "-c", c)
	}
	// git 2.54 以降は fetch などの後に detach した git maintenance を起動し、
	// objects/pack を書き換える。run の作業リポジトリは終了時に捨てるので
	// maintenance は要らず、書かれると push や掃除と競合する。
	// 呼び出し側の GitConfig で上書きされないよう、安全側の設定はその後ろに置く。
	pre = append(pre,
		"-c", "core.hooksPath=/dev/null",
		"-c", "transfer.fsckObjects=true",
		"-c", "maintenance.auto=false",
	)
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()
	gitArgs := make([]string, 0, len(pre)+len(args))
	gitArgs = append(gitArgs, pre...)
	gitArgs = append(gitArgs, args...)
	var cmd *exec.Cmd
	if len(args) > 0 && args[0] == "fetch" {
		// guest から取り込むときは書けるファイルの大きさを制限する (host のディスクを守る)
		limitArgs := append([]string{fmt.Sprintf("--fsize=%d", maxFetchFile), "--", "git"}, gitArgs...)
		// 実行ファイルは固定でシェルを介さずに直接起動する。
		// lgtm[go/command-injection]
		cmd = exec.CommandContext(ctx, "prlimit", limitArgs...)
	} else {
		// 実行ファイルは固定でシェルを介さずに直接起動する。
		// lgtm[go/command-injection]
		cmd = exec.CommandContext(ctx, "git", gitArgs...)
	}
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0"), env...)
	cmd.Stdin = stdin
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("git %s が %s 以内に終わらなかった", args[0], gitTimeout)
		}
		return "", fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func (p *Publisher) git(dir string, args ...string) (string, error) {
	return p.gitIO(dir, nil, nil, args...)
}

// prepare は run 専用の bare repo を用意する。オブジェクトは host の repo を
// 参照する (alternates) ので複製しない。捨て鍵の署名を確かめる設定も置く。
func (p *Publisher) prepare() error {
	if p.bare != "" {
		return nil
	}
	if p.MarkPub == "" {
		return fmt.Errorf("捨て鍵の公開鍵 (MarkPub) が無い")
	}
	if err := os.MkdirAll(p.Work, 0o700); err != nil {
		return err
	}
	bare := filepath.Join(p.Work, "pr.git")
	if _, err := p.git(p.Work, "init", "-q", "--bare", bare); err != nil {
		return err
	}
	if _, err := p.git(bare, "config", "transfer.fsckObjects", "true"); err != nil {
		return err
	}
	objects, err := p.git(p.Repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	alt := filepath.Join(bare, "objects", "info", "alternates")
	if err := os.WriteFile(alt, []byte(filepath.Join(objects, "objects")+"\n"), 0o644); err != nil {
		return err
	}
	signers := filepath.Join(p.Work, "pr-allowed-signers")
	if err := os.WriteFile(signers, []byte("* namespaces=\"git\" "+strings.TrimSpace(p.MarkPub)+"\n"), 0o644); err != nil {
		return err
	}
	if _, err := p.git(bare, "config", "gpg.ssh.allowedSignersFile", signers); err != nil {
		return err
	}
	pubFile := filepath.Join(p.Work, "pr-mark.pub")
	if err := os.WriteFile(pubFile, []byte(p.MarkPub+"\n"), 0o644); err != nil {
		return err
	}
	out, err := exec.Command("ssh-keygen", "-lf", pubFile).Output()
	if err != nil {
		return fmt.Errorf("捨て鍵の指紋を取れない: %w", err)
	}
	f := strings.Fields(string(out))
	if len(f) < 2 {
		return fmt.Errorf("捨て鍵の指紋を取れない: %q", out)
	}
	name, _ := p.git(p.Repo, "config", "--get", "user.name")
	email, _ := p.git(p.Repo, "config", "--get", "user.email")
	if name == "" || email == "" {
		return fmt.Errorf("host の git に user.name / user.email が無い")
	}
	signCfg, err := p.signingConfig()
	if err != nil {
		return err
	}
	p.bare, p.markFP, p.identity, p.signCfg = bare, f[1], [2]string{name, email}, signCfg
	p.signed = map[string]string{}
	p.branches = map[string]bool{}
	return nil
}

// checkBranchFormat はブランチ名として git が受け付ける形式かを確かめる。
// refspec などに差し込む値なので、":" や ".." を含む値もここで弾く。
func (p *Publisher) checkBranchFormat(branch string) error {
	if branch == "" || strings.HasPrefix(branch, "-") {
		return fmt.Errorf("ブランチ名が不正: %q", branch)
	}
	// この確認は承認前に行われるため、prepare が作る前でも Work が必要。
	// 複数リポジトリでは Work が run ディレクトリ直下ではなく pr/<名前> になる。
	if err := os.MkdirAll(p.Work, 0o700); err != nil {
		return fmt.Errorf("ブランチ名を確認する作業ディレクトリを用意できない: %w", err)
	}
	// --branch は @{-n} を展開して通すことがあるため、refs/heads/ を付けた
	// リテラルの ref 名として検証する。
	if _, err := p.git(p.Work, "check-ref-format", "refs/heads/"+branch); err != nil {
		return fmt.Errorf("ブランチ名が不正: %q: %w", branch, err)
	}
	return nil
}

// CheckBranch はエージェントが使ってよいブランチ名かを確かめる。
func (p *Publisher) CheckBranch(branch string) error {
	if err := p.checkBranchFormat(branch); err != nil {
		return err
	}
	if slices.Contains(p.Protected, branch) {
		return fmt.Errorf("%q は保護ブランチなので push できない。別のブランチで作業する", branch)
	}
	return nil
}

func (p *Publisher) defaultBase() string {
	ref, err := p.git(p.Repo, "symbolic-ref", "--short", "refs/remotes/origin/HEAD")
	if err == nil {
		if b, ok := strings.CutPrefix(ref, "origin/"); ok && b != "" {
			return b
		}
	}
	return "main"
}

// Publish はブランチを取り込み、VM で作ったコミットだけを署名し直して push し、
// PR を作る (既にあれば更新)。
// Publish は依頼を処理し、結果へこの run のブランチ使用状況 (使った数・
// 上限・残り) を必ず含めて返す。失敗した依頼でも現在の使用状況が分かる。
func (p *Publisher) Publish(req Request) (Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	res, err := p.publish(req)
	res.BranchesUsed = len(p.branches)
	res.BranchesLimit = maxBranches
	res.BranchesRemaining = maxBranches - len(p.branches)
	if res.BranchesRemaining < 0 {
		res.BranchesRemaining = 0
	}
	return res, err
}

// publish は Publish の実体 (p.mu を持った状態で呼ぶ)。
func (p *Publisher) publish(req Request) (Result, error) {
	if err := p.CheckBranch(req.Branch); err != nil {
		return Result{}, err
	}
	if strings.TrimSpace(req.Title) == "" {
		return Result{}, fmt.Errorf("タイトルが必要")
	}
	if strings.TrimSpace(req.Body) == "" {
		return Result{}, fmt.Errorf("本文が必要。PR 本文を書いた一時ファイルの内容を body に渡す (本文が空のままだと、何を変えた PR か読めない)")
	}
	if utf8.RuneCountInString(req.Title) > maxTitleRunes || len(req.Body) > maxBodyBytes {
		return Result{}, fmt.Errorf("タイトルは %d 文字、本文は %d バイトまで", maxTitleRunes, maxBodyBytes)
	}
	req.Note = strings.TrimSpace(req.Note)
	if utf8.RuneCountInString(req.Note) > maxNoteRunes {
		return Result{}, fmt.Errorf("備考は %d 文字まで", maxNoteRunes)
	}
	if wait := p.MinInterval - time.Since(p.last); wait > 0 {
		return Result{}, fmt.Errorf("PR の依頼は %s おきにしかできない。%s 後にもう一度", p.MinInterval, wait.Round(time.Second))
	}
	prevLast := p.last
	p.last = time.Now()
	base := req.Base
	if base == "" {
		base = p.defaultBase()
	}
	if strings.HasPrefix(base, "-") {
		return Result{}, fmt.Errorf("base が不正: %q", base)
	}
	if req.FromBranch != "" {
		if err := p.checkBranchFormat(req.FromBranch); err != nil {
			return Result{}, fmt.Errorf("起動元ブランチ: %w", err)
		}
	}
	if !p.branches[req.Branch] && len(p.branches) >= maxBranches {
		return Result{}, &BranchLimitError{Limit: maxBranches}
	}
	// 承認制なら、取り込みや push の前に人が確認する。拒否・時間切れなら何もしない。
	if p.Approve != nil {
		ar := req
		ar.Base = base
		if err := p.Approve(ar); err != nil {
			var q interface{ ApprovalQuestion() string }
			if errors.As(err, &q) {
				// 質問は再申請のための決着なので、依頼間隔を消費しない。
				p.last = prevLast
				return Result{Status: StatusQuestion, Question: strings.TrimSpace(q.ApprovalQuestion())}, nil
			}
			return Result{}, err
		}
	}
	if err := p.prepare(); err != nil {
		return Result{}, err
	}
	origin, err := p.git(p.Repo, "remote", "get-url", "origin")
	if err != nil {
		return Result{}, fmt.Errorf("host の repo に origin が無い: %w", err)
	}

	incoming := "refs/quagent/incoming/" + req.Branch
	baseRef := "refs/quagent/base/" + base
	pushedRef := "refs/heads/" + req.Branch
	remoteRef := "refs/quagent/remote/" + req.Branch
	sourceRef := ""
	if req.FromBranch != "" {
		sourceRef = "refs/quagent/source/" + req.FromBranch
	}
	if _, err := p.git(p.bare, "fetch", "-q", "--no-tags", p.GuestURL, "+refs/heads/"+req.Branch+":"+incoming); err != nil {
		return Result{}, fmt.Errorf("guest からブランチ %q を取り込めない (/work でコミット済みか確認): %w", req.Branch, err)
	}
	if _, err := p.git(p.bare, "fetch", "-q", "--no-tags", origin, "+refs/heads/"+base+":"+baseRef); err != nil {
		return Result{}, fmt.Errorf("origin の %q を取り込めない: %w", base, err)
	}
	// 既に push 済みのブランチなら取り込む。同じ run でなくても、guest に残っている
	// 対応するコミットを再利用して追記できるようにする (内容で照合し、対応しない
	// コミットがあるブランチは rewrite が拒否する)。
	p.remoteTip = ""
	if out, err := p.git(p.bare, "ls-remote", origin, "refs/heads/"+req.Branch); err == nil {
		if f := strings.Fields(out); len(f) > 0 {
			p.remoteTip = f[0]
			if _, err := p.git(p.bare, "fetch", "-q", "--no-tags", origin, "+refs/heads/"+req.Branch+":"+remoteRef); err != nil {
				return Result{}, fmt.Errorf("origin の %q を取り込めない: %w", req.Branch, err)
			}
		}
	}
	if sourceRef != "" {
		out, err := p.git(p.bare, "ls-remote", origin, "refs/heads/"+req.FromBranch)
		if err != nil {
			return Result{}, fmt.Errorf("origin の起動元ブランチ %q を確認できない: %w", req.FromBranch, err)
		}
		found := false
		for _, line := range strings.Split(out, "\n") {
			f := strings.Fields(line)
			if len(f) >= 2 && f[1] == "refs/heads/"+req.FromBranch {
				found = true
				break
			}
		}
		if !found {
			return Result{}, fmt.Errorf("origin に起動元ブランチ %q が無い", req.FromBranch)
		}
		if _, err := p.git(p.bare, "fetch", "-q", "--no-tags", origin, "+refs/heads/"+req.FromBranch+":"+sourceRef); err != nil {
			return Result{}, fmt.Errorf("origin の起動元ブランチ %q を取り込めない: %w", req.FromBranch, err)
		}
	}
	tip, err := p.git(p.bare, "rev-parse", incoming)
	if err != nil {
		return Result{}, err
	}

	head, n, err := p.rewrite(tip, baseRef, sourceRef)
	if err != nil {
		return Result{}, err
	}
	p.branches[req.Branch] = true
	if p.remoteTip != "" && head == p.remoteTip {
		return p.finish(req, base, head, 0)
	}
	// 新規はリモートに同名のブランチが無いことを、更新は取り込んだ先端のままで
	// あることを条件にする。既存ブランチへは、rewrite が「guest のコミットと
	// 対応する」と確かめた先端にしか push しない (他人のブランチを書き換えない)。
	lease := "--force-with-lease=" + pushedRef + ":" + p.remoteTip
	if _, err := p.git(p.bare, "push", "-q", lease, origin, head+":"+pushedRef); err != nil {
		return Result{}, fmt.Errorf("push に失敗 (リモートに同名のブランチが既にあるなら上書きしない): %w", err)
	}
	return p.finish(req, base, head, n)
}

// rewrite は base に無いコミットを古い順に見て、捨て鍵の印があるもの (VM で
// 作ったもの) だけを利用者の鍵で署名し直し、新しい先端と署名し直した数を返す。
// host の repo に既にあるコミットと、起動元ブランチから到達可能なコミットは
// そのまま使う (ハッシュも署名も変えない)。
// 印が無く host にも起動元ブランチにも無いコミットは、VM で署名を切って
// 作られたものなので拒否する。
func (p *Publisher) rewrite(tip, baseRef, sourceRef string) (string, int, error) {
	out, err := p.git(p.bare, "rev-list", "--reverse", "--topo-order", tip, "--not", baseRef)
	if err != nil {
		return "", 0, err
	}
	commits := strings.Fields(out)
	// 既存ブランチなら、前に push したコミットを guest のコミットと内容で照合し、
	// 署名し直さずそのまま使う (ハッシュを変えずに追記できるようにする)。
	if p.remoteTip != "" {
		if err := p.reuseRemote(commits, baseRef); err != nil {
			return "", 0, err
		}
	}
	sourceHas := map[string]bool{}
	if sourceRef != "" {
		out, err := p.git(p.bare, "rev-list", "--topo-order", sourceRef, "--not", baseRef)
		if err != nil {
			return "", 0, err
		}
		for _, c := range strings.Fields(out) {
			sourceHas[c] = true
		}
	}
	fresh := 0
	for _, c := range commits {
		if _, ok := p.signed[c]; !ok {
			fresh++
		}
	}
	// host にあるコミットも含めた数で先に弾く (1 件ずつ確かめる前に)
	if fresh > maxNewCommits*4 {
		return "", 0, fmt.Errorf("base に無いコミットが多すぎる (%d 件)", fresh)
	}
	n := 0
	for _, c := range commits {
		if _, ok := p.signed[c]; ok {
			continue
		}
		if p.hostHas(c) || sourceHas[c] {
			continue
		}
		if n >= maxNewCommits {
			return "", 0, fmt.Errorf("1 回に署名し直せるコミットは %d 件まで", maxNewCommits)
		}
		marked, err := p.isMarked(c)
		if err != nil {
			return "", 0, err
		}
		if !marked {
			return "", 0, fmt.Errorf("コミット %s は VM の署名 (捨て鍵) が無く、host の repo にも無い。"+
				"commit.gpgsign を無効にせずにコミットし直す", c[:12])
		}
		nc, err := p.resign(c)
		if err != nil {
			return "", 0, err
		}
		p.signed[c] = nc
		n++
	}
	if nc, ok := p.signed[tip]; ok {
		return nc, n, nil
	}
	return tip, n, nil
}

// reuseRemote は、既に push 済みのブランチのコミットを guest のコミットと内容で
// 照合し、対応するものは署名し直さずそのまま使う (PR への追記でハッシュを変え
// ないため)。リモートに guest と対応しないコミットがあるなら、quagent が作った
// ブランチではないので拒否する (他人のブランチを書き換えない)。
func (p *Publisher) reuseRemote(commits []string, baseRef string) error {
	out, err := p.git(p.bare, "rev-list", "--reverse", "--topo-order", p.remoteTip, "--not", baseRef)
	if err != nil {
		return err
	}
	remote := strings.Fields(out)
	used := map[string]bool{}
	for _, c := range commits {
		if s, ok := p.signed[c]; ok {
			used[s] = true // この run で既に署名した分
			continue
		}
		cm, err := p.commitMeta(c)
		if err != nil {
			return err
		}
		want := make([]string, len(cm.parents))
		for i, par := range cm.parents {
			if s, ok := p.signed[par]; ok {
				want[i] = s
			} else {
				want[i] = par
			}
		}
		for _, r := range remote {
			if used[r] {
				continue
			}
			rm, err := p.commitMeta(r)
			if err != nil {
				return err
			}
			if sameCommit(cm, rm, want) {
				p.signed[c] = r
				used[r] = true
				break
			}
		}
	}
	if !used[p.remoteTip] {
		return fmt.Errorf("リモートのブランチは guest のコミットと対応していない。上書きしない")
	}
	for _, r := range remote {
		if !used[r] {
			return fmt.Errorf("リモートのブランチに guest と対応しないコミットがある。上書きしない")
		}
	}
	return nil
}

// commitMeta は署名と committer の名義を除いた、コミットの中身を比べるための情報。
// guest のコミット (捨て鍵で署名) と host が署名し直したコミットは、中身・author・
// author date・committer date・メッセージが同じで、親は署名し直しの対応をたどれば
// 一致する。committer の名義 (捨て鍵の run か利用者か) と署名だけが違う。
type commitMeta struct {
	tree          string
	parents       []string
	authorName    string
	authorEmail   string
	authorDate    string
	committerDate string
	message       string
}

func (p *Publisher) commitMeta(rev string) (commitMeta, error) {
	out, err := p.git(p.bare, "log", "-1", "--date=raw",
		"--format=%T%x00%P%x00%an%x00%ae%x00%ad%x00%cd%x00%B", rev)
	if err != nil {
		return commitMeta{}, err
	}
	f := strings.Split(out, "\x00")
	if len(f) < 7 {
		return commitMeta{}, fmt.Errorf("コミット %s を読めない", rev)
	}
	return commitMeta{tree: f[0], parents: strings.Fields(f[1]), authorName: f[2], authorEmail: f[3],
		authorDate: f[4], committerDate: f[5], message: f[6]}, nil
}

func sameCommit(a, b commitMeta, wantParents []string) bool {
	if a.tree != b.tree || a.authorName != b.authorName || a.authorEmail != b.authorEmail ||
		a.authorDate != b.authorDate || a.committerDate != b.committerDate || a.message != b.message {
		return false
	}
	if len(b.parents) != len(wantParents) {
		return false
	}
	for i := range wantParents {
		if b.parents[i] != wantParents[i] {
			return false
		}
	}
	return true
}

func (p *Publisher) hostHas(c string) bool {
	_, err := p.git(p.Repo, "cat-file", "-e", c+"^{commit}")
	return err == nil
}

// isMarked はコミットが捨て鍵で正しく署名されているかを返す。
func (p *Publisher) isMarked(c string) (bool, error) {
	out, err := p.git(p.bare, "log", "-1", "--format=%G?%x00%GF", c)
	if err != nil {
		return false, err
	}
	st, fp, _ := strings.Cut(out, "\x00")
	return st == "G" && fp == p.markFP, nil
}

// signingConfig は host の repo で効いている署名の設定 (gpg.* と user.signingkey) を
// -c の引数の形で返す。署名し直しは run 専用の bare repo で行うので、そのままでは
// repo の .git/config や includeIf "gitdir:..." の設定が効かない。捨て鍵の確認に使う
// allowedSignersFile は bare repo のものを使うので渡さない。
func (p *Publisher) signingConfig() ([]string, error) {
	cmd := exec.Command("git", "config", "-z", "--get-regexp", `^(gpg\.|user\.signingkey$)`)
	cmd.Dir = p.Repo
	out, err := cmd.Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return nil, nil // 該当する設定が無い
	}
	if err != nil {
		return nil, fmt.Errorf("host の repo の署名の設定を読めない: %w", err)
	}
	var args []string
	for _, ent := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		key, val, hasVal := strings.Cut(ent, "\n")
		switch {
		case key == "gpg.ssh.allowedsignersfile":
		case hasVal:
			args = append(args, "-c", key+"="+val)
		default: // 値の無い真偽値 ("[gpg] foo" だけの行)
			args = append(args, "-c", key)
		}
	}
	return args, nil
}

// resign はコミット c を、中身・author・メッセージはそのままに、親を署名し直した
// ものに付け替え、committer を利用者にして利用者の鍵で署名し直す。
func (p *Publisher) resign(c string) (string, error) {
	info, err := p.git(p.bare, "log", "-1", "--date=raw", "--format=%T%x00%P%x00%an%x00%ae%x00%ad%x00%cd", c)
	if err != nil {
		return "", err
	}
	f := strings.Split(info, "\x00")
	if len(f) != 6 {
		return "", fmt.Errorf("コミット %s を読めない", c)
	}
	raw, err := p.git(p.bare, "cat-file", "commit", c)
	if err != nil {
		return "", err
	}
	_, msg, _ := strings.Cut(raw, "\n\n")
	args := append(slices.Clone(p.signCfg), "commit-tree", "--gpg-sign", f[0])
	for _, parent := range strings.Fields(f[1]) {
		if np, ok := p.signed[parent]; ok {
			parent = np
		}
		args = append(args, "-p", parent)
	}
	args = append(args, "-F", "-")
	env := []string{
		"GIT_AUTHOR_NAME=" + f[2], "GIT_AUTHOR_EMAIL=" + f[3], "GIT_AUTHOR_DATE=" + f[4],
		"GIT_COMMITTER_NAME=" + p.identity[0], "GIT_COMMITTER_EMAIL=" + p.identity[1], "GIT_COMMITTER_DATE=" + f[5],
	}
	nc, err := p.gitIO(p.bare, env, strings.NewReader(msg), args...)
	if err != nil {
		return "", fmt.Errorf("署名し直しに失敗: %w", err)
	}
	return nc, nil
}

func (p *Publisher) finish(req Request, base, head string, signed int) (Result, error) {
	res := Result{Branch: req.Branch, Base: base, Head: head, Signed: signed}
	if p.Forge == nil {
		return res, nil
	}
	// 開いている PR があれば push で更新済み。閉じた・マージ済みの PR は使い回さない。
	// タイトル・本文は push では変わらないので、依頼と違えば入れ直す。
	existing, ok, err := p.Forge.OpenPR(req.Branch)
	if err != nil {
		return res, fmt.Errorf("push はしたが PR を確認できない: %w", err)
	}
	if ok {
		res.URL = existing.URL
		res.Draft = existing.Draft
		if existing.Title != req.Title || existing.Body != req.Body {
			if err := p.Forge.EditPR(existing, req.Title, req.Body); err != nil {
				return res, fmt.Errorf("PR のタイトル・本文を更新できない: %w", err)
			}
		}
		if req.Draft != nil && *req.Draft != existing.Draft {
			if err := p.Forge.SetDraft(existing, *req.Draft); err != nil {
				return res, fmt.Errorf("PR のドラフト状態を更新できない: %w", err)
			}
			res.Draft = *req.Draft
		}
		return res, nil
	}
	draft := req.Draft != nil && *req.Draft
	created, err := p.Forge.CreatePR(req.Branch, base, req.Title, req.Body, draft)
	if err != nil {
		return res, fmt.Errorf("push はしたが PR を作れない: %w", err)
	}
	res.URL = created.URL
	res.Created = true
	res.Draft = draft
	return res, nil
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		return s[i+1:]
	}
	return s
}

// RunGH は host の gh を実行する。
func RunGH(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("gh", args...)
	cmd.Dir = dir
	return cmd.CombinedOutput()
}
