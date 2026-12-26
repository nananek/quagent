package pr

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func keygen(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", path).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
}

func commit(t *testing.T, dir, file, content string, extra ...string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, dir, "git", "add", file)
	run(t, dir, append(append([]string{"git"}, extra...), "commit", "-q", "-m", "edit "+file)...)
}

// sigFP はコミットの署名鍵の指紋 (無ければ空) を返す。
func sigFP(t *testing.T, repo, rev, signers string) string {
	t.Helper()
	return run(t, repo, "git", "-c", "gpg.ssh.allowedSignersFile="+signers, "log", "-1", "--format=%GF", rev)
}

func fingerprint(t *testing.T, pub string) string {
	return strings.Fields(run(t, ".", "ssh-keygen", "-lf", pub))[1]
}

type fixture struct {
	origin, host, guest string
	hostKey, markKey    string // 利用者の鍵、VM の捨て鍵 (どちらも ssh)
	signers             string // 両方の鍵を許可した allowed signers
	p                   *Publisher
}

// newFixture は origin / host / guest の 3 つの repo を作る。host の利用者は
// hostKey で署名し、guest (VM) は markKey で署名する。利用者の設定は読まない。
func newFixture(t *testing.T) fixture {
	dir := t.TempDir()
	f := fixture{
		origin:  filepath.Join(dir, "origin.git"),
		host:    filepath.Join(dir, "host"),
		guest:   filepath.Join(dir, "guest"),
		hostKey: filepath.Join(dir, "hostkey"),
		markKey: filepath.Join(dir, "markkey"),
		signers: filepath.Join(dir, "signers"),
	}
	keygen(t, f.hostKey)
	keygen(t, f.markKey)
	cfg := filepath.Join(dir, "gitconfig")
	content := "[user]\n\tname = Host User\n\temail = host@example.com\n\tsigningkey = " + f.hostKey + ".pub\n" +
		"[gpg]\n\tformat = ssh\n[commit]\n\tgpgsign = true\n[init]\n\tdefaultBranch = main\n" +
		// git 2.54 以降は fetch / commit / merge の後に detach した maintenance が
		// objects/pack を書き、t.TempDir の掃除と競合して稀に失敗する。止めておく。
		"[maintenance]\n\tauto = false\n"
	if err := os.WriteFile(cfg, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	var sig strings.Builder
	for _, k := range []string{f.hostKey, f.markKey} {
		b, _ := os.ReadFile(k + ".pub")
		sig.WriteString("* " + strings.TrimSpace(string(b)) + "\n")
	}
	if err := os.WriteFile(f.signers, []byte(sig.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	run(t, dir, "git", "init", "-q", "--bare", f.origin)
	run(t, dir, "git", "init", "-q", f.host)
	commit(t, f.host, "README", "hello\n")
	run(t, f.host, "git", "remote", "add", "origin", f.origin)
	run(t, f.host, "git", "push", "-q", "origin", "main")
	run(t, f.host, "git", "remote", "set-head", "origin", "main")
	run(t, dir, "git", "clone", "-q", f.host, f.guest)
	// VM と同じく、guest のコミットは捨て鍵で署名する
	run(t, f.guest, "git", "config", "user.signingkey", f.markKey+".pub")

	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	mark, _ := os.ReadFile(f.markKey + ".pub")
	f.p = &Publisher{Repo: f.host, Work: work, GuestURL: f.guest, Protected: DefaultProtected,
		MarkPub: strings.TrimSpace(string(mark))}
	return f
}

func TestPublishResignsVMCommitsIncrementally(t *testing.T) {
	f := newFixture(t)
	run(t, f.guest, "git", "switch", "-q", "-c", "feature")
	commit(t, f.guest, "a.txt", "a\n")
	commit(t, f.guest, "b.txt", "b\n")

	res, err := f.p.Publish(Request{Branch: "feature", Title: "t", Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Signed != 2 || res.Base != "main" {
		t.Fatalf("unexpected %+v", res)
	}
	if run(t, f.origin, "git", "rev-parse", "refs/heads/feature") != res.Head {
		t.Fatal("push された先端が結果と違う")
	}
	hostFP := fingerprint(t, f.hostKey+".pub")
	for _, rev := range []string{"feature", "feature~1"} {
		if got := sigFP(t, f.origin, rev, f.signers); got != hostFP {
			t.Fatalf("%s が利用者の鍵で署名されていない: %q", rev, got)
		}
	}
	if run(t, f.origin, "git", "rev-parse", "feature~2") != run(t, f.host, "git", "rev-parse", "main") {
		t.Fatal("base のコミットが書き換わった")
	}
	if run(t, f.origin, "git", "rev-parse", "feature^{tree}") != run(t, f.guest, "git", "rev-parse", "feature^{tree}") {
		t.Fatal("中身が変わった")
	}
	if got := run(t, f.origin, "git", "log", "-1", "--format=%s|%an|%cn", "feature"); got != "edit b.txt|Host User|Host User" {
		t.Fatalf("メッセージ・author・committer が違う: %q", got)
	}

	// 追加のコミットだけが署名され、既に push したコミットは書き換わらない
	commit(t, f.guest, "c.txt", "c\n")
	res2, err := f.p.Publish(Request{Branch: "feature", Title: "t", Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Signed != 1 || run(t, f.origin, "git", "rev-parse", "feature~1") != res.Head {
		t.Fatalf("追加分だけの署名になっていない: %+v", res2)
	}

	// 変化がなければ何もしない
	res3, err := f.p.Publish(Request{Branch: "feature", Title: "t", Body: "b"})
	if err != nil || res3.Signed != 0 || res3.Head != res2.Head {
		t.Fatalf("変化なしで何かした: %+v %v", res3, err)
	}
}

// Work がまだ無い複数リポジトリ構成 (work/pr/<名前>) でも、承認前の
// ブランチ名確認が通って PR を作れる。
func TestPublishCreatesMissingWorkDir(t *testing.T) {
	f := newFixture(t)
	f.p.Work = filepath.Join(t.TempDir(), "pr", "misskey")
	run(t, f.guest, "git", "switch", "-q", "-c", "feature")
	commit(t, f.guest, "a.txt", "a\n")

	res, err := f.p.Publish(Request{Branch: "feature", Title: "t", Body: "b"})
	if err != nil {
		t.Fatalf("Work が無いときの Publish = %v", err)
	}
	if res.Signed != 1 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if fi, err := os.Stat(f.p.Work); err != nil || !fi.IsDir() {
		t.Fatalf("Work が作られていない: %v", err)
	}
}

// host の repo だけに書いた署名の設定 (.git/config や includeIf) で署名し直す。
func TestPublishUsesRepoSigningConfig(t *testing.T) {
	f := newFixture(t)
	repoKey := filepath.Join(t.TempDir(), "repokey")
	keygen(t, repoKey)
	run(t, f.host, "git", "config", "user.signingkey", repoKey+".pub")
	run(t, f.host, "git", "config", "gpg.ssh.allowedSignersFile", "/nonexistent") // bare repo の設定を上書きしない
	run(t, f.guest, "git", "switch", "-q", "-c", "feature")
	commit(t, f.guest, "a.txt", "a\n")

	if _, err := f.p.Publish(Request{Branch: "feature", Title: "t", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(repoKey + ".pub")
	signers := filepath.Join(t.TempDir(), "signers")
	if err := os.WriteFile(signers, []byte("* "+strings.TrimSpace(string(b))+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, want := sigFP(t, f.origin, "feature", signers), fingerprint(t, repoKey+".pub"); got != want {
		t.Fatalf("repo の鍵で署名されていない: %q (want %q)", got, want)
	}
}

// setupExistingRemoteBranch は origin に第三者の既存ブランチ existing-pr を作り、
// guest がそれを取り込んで別名ブランチ based-on-existing-pr に印付きコミットを積む。
// 第三者のコミットは host の repo には無い。
func setupExistingRemoteBranch(t *testing.T) (fixture, string, string) {
	t.Helper()
	f := newFixture(t)
	const remoteBranch = "existing-pr"
	const branch = "based-on-existing-pr"

	dir := t.TempDir()
	third := filepath.Join(dir, "third")
	otherKey := filepath.Join(dir, "otherkey")
	keygen(t, otherKey)
	run(t, dir, "git", "clone", "-q", f.origin, third)
	run(t, third, "git", "switch", "-q", "-c", remoteBranch, "main")
	commit(t, third, "third1.txt", "1\n",
		"-c", "user.name=Third Party", "-c", "user.email=third@example.com", "-c", "commit.gpgsign=false")
	commit(t, third, "third2.txt", "2\n",
		"-c", "user.name=Third Party", "-c", "user.email=third@example.com",
		"-c", "user.signingkey="+otherKey+".pub")
	run(t, third, "git", "push", "-q", "origin", remoteBranch)
	thirdTip := run(t, third, "git", "rev-parse", remoteBranch)
	if err := exec.Command("git", "-C", f.host, "cat-file", "-e", thirdTip+"^{commit}").Run(); err == nil {
		t.Fatal("前提が崩れている: host の repo に第三者のコミットがある")
	}

	run(t, f.guest, "git", "fetch", "-q", f.origin, remoteBranch)
	run(t, f.guest, "git", "switch", "-q", "-c", branch, "FETCH_HEAD")
	commit(t, f.guest, "mine.txt", "m\n")
	return f, branch, thirdTip
}

// 既に PR が出ている origin のブランチを基盤にし、その上に VM で印付きの
// コミットを積んで別名ブランチとして Publish する。FromBranch を指定すると、
// そのブランチから到達可能なリモート由来コミットは署名し直さず元の hash の
// まま受け入れ、印付きコミットだけを利用者の鍵で署名し直す。
func TestPublishAcceptsExistingRemoteBranchCommits(t *testing.T) {
	f, branch, thirdTip := setupExistingRemoteBranch(t)
	const remoteBranch = "existing-pr"
	third1 := run(t, f.origin, "git", "rev-parse", remoteBranch+"~1")
	sigBefore := run(t, f.origin, "git", "cat-file", "commit", thirdTip)

	res, err := f.p.Publish(Request{Branch: branch, FromBranch: remoteBranch, Title: "t", Body: "b"})
	if err != nil {
		t.Fatalf("既存リモートブランチを基盤にした Publish = %v", err)
	}
	if res.Signed != 1 {
		t.Fatalf("印付きコミットだけを署名し直すはず: %+v", res)
	}
	if got := run(t, f.origin, "git", "rev-parse", "refs/heads/"+branch); got != res.Head {
		t.Fatalf("push された先端が結果と違う: %s (want %s)", got, res.Head)
	}
	if got := run(t, f.origin, "git", "rev-parse", branch+"~1"); got != thirdTip {
		t.Fatalf("リモート由来コミットの hash が変わった: %s (want %s)", got, thirdTip)
	}
	if got := run(t, f.origin, "git", "rev-parse", branch+"~2"); got != third1 {
		t.Fatalf("リモート由来の親コミットの hash が変わった: %s (want %s)", got, third1)
	}
	if got := run(t, f.origin, "git", "cat-file", "commit", thirdTip); got != sigBefore {
		t.Fatal("リモート由来コミットの署名が書き換わった")
	}
	if got := sigFP(t, f.origin, branch, f.signers); got != fingerprint(t, f.hostKey+".pub") {
		t.Fatalf("印付きコミットが利用者の鍵で署名されていない: %q", got)
	}
}

// FromBranch を付けない古い guest は従来どおり、リモート由来の印なしコミットを
// 受け入れず拒否する。
func TestPublishRejectsRemoteCommitsWithoutFromBranch(t *testing.T) {
	f, branch, _ := setupExistingRemoteBranch(t)
	_, err := f.p.Publish(Request{Branch: branch, Title: "t", Body: "b"})
	if err == nil {
		t.Fatal("FromBranch なしでリモート由来コミットが通った")
	}
	if !strings.Contains(err.Error(), "VM の署名 (捨て鍵) が無く、host の repo にも無い") {
		t.Fatalf("rewrite の検査で拒否されるはず: %v", err)
	}
	if out, _ := exec.Command("git", "-C", f.origin, "rev-parse", "--verify", "-q", "refs/heads/"+branch).Output(); len(out) > 0 {
		t.Fatal("push されてしまった")
	}
}

// origin に無い起動元ブランチを指定するとエラーになり、push しない。
func TestPublishRejectsMissingFromBranch(t *testing.T) {
	f, branch, _ := setupExistingRemoteBranch(t)
	_, err := f.p.Publish(Request{Branch: branch, FromBranch: "no-such-branch", Title: "t", Body: "b"})
	if err == nil {
		t.Fatal("origin に無い起動元ブランチが通った")
	}
	if !strings.Contains(err.Error(), "起動元ブランチ") || !strings.Contains(err.Error(), "無い") {
		t.Fatalf("起動元ブランチが無いエラーになっていない: %v", err)
	}
	if out, _ := exec.Command("git", "-C", f.origin, "rev-parse", "--verify", "-q", "refs/heads/"+branch).Output(); len(out) > 0 {
		t.Fatal("push されてしまった")
	}
}

// 起動元ブランチに指定しても、guest の印なしコミットがそのブランチから
// 到達可能でなければ従来どおり拒否する。
func TestPublishRejectsUnrelatedFromBranch(t *testing.T) {
	f, branch, _ := setupExistingRemoteBranch(t)
	run(t, f.host, "git", "push", "-q", "origin", "main:refs/heads/unrelated")
	_, err := f.p.Publish(Request{Branch: branch, FromBranch: "unrelated", Title: "t", Body: "b"})
	if err == nil {
		t.Fatal("到達可能でない印なしコミットが通った")
	}
	if !strings.Contains(err.Error(), "VM の署名 (捨て鍵) が無く、host の repo にも無い") {
		t.Fatalf("rewrite の検査で拒否されるはず: %v", err)
	}
	if out, _ := exec.Command("git", "-C", f.origin, "rev-parse", "--verify", "-q", "refs/heads/"+branch).Output(); len(out) > 0 {
		t.Fatal("push されてしまった")
	}
}

// 起動元ブランチとの照合は hash の一致だけで行い、cherry-pick で作った
// 内容の同じコピーは受け入れない。
func TestPublishFromBranchMatchesExactCommitsOnly(t *testing.T) {
	f, _, thirdTip := setupExistingRemoteBranch(t)
	third1 := run(t, f.origin, "git", "rev-parse", thirdTip+"~1")
	run(t, f.guest, "git", "switch", "-q", "-c", "copied", "main")
	run(t, f.guest, "git", "cherry-pick", "--no-gpg-sign", third1)
	if copyTip := run(t, f.guest, "git", "rev-parse", "copied"); copyTip == third1 {
		t.Fatal("前提が崩れている: cherry-pick のコピーが元と同じ hash")
	}
	_, err := f.p.Publish(Request{Branch: "copied", FromBranch: "existing-pr", Title: "t", Body: "b"})
	if err == nil {
		t.Fatal("起動元ブランチのコピー (hash が違う) が通った")
	}
	if !strings.Contains(err.Error(), "VM の署名 (捨て鍵) が無く、host の repo にも無い") {
		t.Fatalf("rewrite の検査で拒否されるはず: %v", err)
	}
	if out, _ := exec.Command("git", "-C", f.origin, "rev-parse", "--verify", "-q", "refs/heads/copied").Output(); len(out) > 0 {
		t.Fatal("push されてしまった")
	}
}

// 起動元ブランチ名に ":" や ".." を含む不正な値を指定するとエラーになり、
// refspec を汚染したり push したりしない。
func TestPublishRejectsInvalidFromBranch(t *testing.T) {
	for _, bad := range []string{
		"existing-pr:refs/heads/evil",
		"existing-pr..main",
		"-existing-pr",
		"existing pr",
		"@{-1}",
	} {
		t.Run(bad, func(t *testing.T) {
			f, branch, _ := setupExistingRemoteBranch(t)
			_, err := f.p.Publish(Request{Branch: branch, FromBranch: bad, Title: "t", Body: "b"})
			if err == nil {
				t.Fatalf("不正な起動元ブランチ %q が通った", bad)
			}
			if !strings.Contains(err.Error(), "起動元ブランチ") {
				t.Fatalf("不正な起動元ブランチのエラーになっていない: %v", err)
			}
			if out, _ := exec.Command("git", "-C", f.origin, "rev-parse", "--verify", "-q", "refs/heads/"+branch).Output(); len(out) > 0 {
				t.Fatal("push されてしまった")
			}
			if out, _ := exec.Command("git", "-C", f.origin, "rev-parse", "--verify", "-q", "refs/heads/evil").Output(); len(out) > 0 {
				t.Fatal("refspec 汚染で別 ref が作られた")
			}
		})
	}
}

// FromBranch に同名ブランチを指定しても、origin 側で進んだ既存ブランチの
// 保護 (reuseRemote の検査と lease) を迂回できない。
func TestPublishFromBranchDoesNotBypassExistingBranchProtection(t *testing.T) {
	f := newFixture(t)
	const branch = "existing-pr"

	dir := t.TempDir()
	third := filepath.Join(dir, "third")
	run(t, dir, "git", "clone", "-q", f.origin, third)
	run(t, third, "git", "switch", "-q", "-c", branch, "main")
	commit(t, third, "third1.txt", "1\n",
		"-c", "user.name=Third Party", "-c", "user.email=third@example.com", "-c", "commit.gpgsign=false")
	run(t, third, "git", "push", "-q", "origin", branch)
	run(t, f.guest, "git", "fetch", "-q", f.origin, branch)
	run(t, f.guest, "git", "switch", "-q", "-c", branch, "FETCH_HEAD")
	commit(t, f.guest, "mine.txt", "m\n")
	commit(t, third, "third2.txt", "2\n",
		"-c", "user.name=Third Party", "-c", "user.email=third@example.com", "-c", "commit.gpgsign=false")
	run(t, third, "git", "push", "-q", "origin", branch)
	before := run(t, f.origin, "git", "rev-parse", branch)

	_, err := f.p.Publish(Request{Branch: branch, FromBranch: branch, Title: "t", Body: "b"})
	if err == nil {
		t.Fatal("FromBranch 指定で origin 側が進んだ既存ブランチの上書きが通った")
	}
	if !strings.Contains(err.Error(), "リモートのブランチは guest のコミットと対応していない") {
		t.Fatalf("reuseRemote の検査で拒否されるはず: %v", err)
	}
	if got := run(t, f.origin, "git", "rev-parse", branch); got != before {
		t.Fatalf("origin の既存ブランチが変わった: %s (before %s)", got, before)
	}
}

// 同名ブランチ existing-pr で、guest が取り込んだ後に origin 側のブランチが
// 印なしコミット A2 で進んだ場合。guest のコミットは A の上に印付きコミット C を
// 積んだ状態なので、origin の先端 A2 と対応しない。他人のブランチを書き換えない
// 保護により、reuseRemote の検査で拒否されるのが正しい。
func TestPublishExistingBranchMovedOnOrigin(t *testing.T) {
	f := newFixture(t)
	const branch = "existing-pr"

	dir := t.TempDir()
	third := filepath.Join(dir, "third")
	run(t, dir, "git", "clone", "-q", f.origin, third)
	run(t, third, "git", "switch", "-q", "-c", branch, "main")

	// 第三者クローンが A を積んで origin へ push する。
	commit(t, third, "third1.txt", "1\n",
		"-c", "user.name=Third Party", "-c", "user.email=third@example.com", "-c", "commit.gpgsign=false")
	run(t, third, "git", "push", "-q", "origin", branch)

	// guest は A の状態を取り込み、その上に印付きコミット C を積む。
	run(t, f.guest, "git", "fetch", "-q", f.origin, branch)
	run(t, f.guest, "git", "switch", "-q", "-c", branch, "FETCH_HEAD")
	commit(t, f.guest, "mine.txt", "m\n")

	// その後、第三者クローンが同じ origin ブランチに A2 を積んで push する。
	commit(t, third, "third2.txt", "2\n",
		"-c", "user.name=Third Party", "-c", "user.email=third@example.com", "-c", "commit.gpgsign=false")
	run(t, third, "git", "push", "-q", "origin", branch)
	before := run(t, f.origin, "git", "rev-parse", branch)

	// guest の基盤は A のままなので、同名ブランチの Publish は拒否されるべき。
	_, err := f.p.Publish(Request{Branch: branch, Title: "t", Body: "b"})
	if err == nil {
		t.Fatal("origin 側が進んだ既存ブランチの上書きが通った")
	}
	if !strings.Contains(err.Error(), "リモートのブランチは guest のコミットと対応していない") {
		t.Fatalf("reuseRemote の検査で拒否されるはず: %v", err)
	}
	t.Logf("Publish error: %v", err)
	if got := run(t, f.origin, "git", "rev-parse", branch); got != before {
		t.Fatalf("origin の既存ブランチが変わった: %s (before %s)", got, before)
	}
}

func TestPublishKeepsOthersCommits(t *testing.T) {
	f := newFixture(t)
	// 同僚のブランチ: 別の鍵で署名されたコミットと、署名の無いコミット (host にある)
	colleague := filepath.Join(t.TempDir(), "colleague")
	keygen(t, colleague)
	run(t, f.host, "git", "switch", "-q", "-c", "colleague")
	commit(t, f.host, "c1.txt", "1\n", "-c", "user.name=Colleague", "-c", "user.signingkey="+colleague+".pub")
	commit(t, f.host, "c2.txt", "2\n", "-c", "user.name=Colleague", "-c", "commit.gpgsign=false")
	colleagueTip := run(t, f.host, "git", "rev-parse", "colleague")
	colleagueSig := run(t, f.host, "git", "cat-file", "commit", "colleague~1")

	// VM は同僚のブランチの上に積む
	run(t, f.guest, "git", "fetch", "-q", "origin", "colleague:colleague")
	run(t, f.guest, "git", "switch", "-q", "-c", "on-colleague", "colleague")
	commit(t, f.guest, "mine.txt", "m\n")

	res, err := f.p.Publish(Request{Branch: "on-colleague", Title: "t", Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Signed != 1 {
		t.Fatalf("VM のコミットだけを署名し直すはず: %+v", res)
	}
	if run(t, f.origin, "git", "rev-parse", "on-colleague~1") != colleagueTip {
		t.Fatal("同僚のコミットのハッシュが変わった")
	}
	if run(t, f.origin, "git", "cat-file", "commit", "on-colleague~2") != colleagueSig {
		t.Fatal("同僚のコミットの署名が書き換わった")
	}
}

func TestPublishRejectsUnmarkedVMCommit(t *testing.T) {
	f := newFixture(t)
	run(t, f.guest, "git", "switch", "-q", "-c", "feature")
	commit(t, f.guest, "a.txt", "a\n", "-c", "commit.gpgsign=false") // VM で署名を切った
	if _, err := f.p.Publish(Request{Branch: "feature", Title: "t", Body: "b"}); err == nil {
		t.Fatal("印の無い VM のコミットが通った")
	}
	if out, _ := exec.Command("git", "-C", f.origin, "rev-parse", "--verify", "-q", "feature").Output(); len(out) > 0 {
		t.Fatal("push されてしまった")
	}

	// 別の鍵 (捨て鍵でも利用者の鍵でもない) で署名されたものも VM の印とはみなさない
	other := filepath.Join(t.TempDir(), "other")
	keygen(t, other)
	run(t, f.guest, "git", "switch", "-q", "-c", "feature2", "main")
	commit(t, f.guest, "b.txt", "b\n", "-c", "user.signingkey="+other+".pub")
	if _, err := f.p.Publish(Request{Branch: "feature2", Title: "t", Body: "b"}); err == nil {
		t.Fatal("別の鍵の署名を VM の印とみなした")
	}
}

func TestPublishRejectsProtectedAndExistingBranches(t *testing.T) {
	f := newFixture(t)
	commit(t, f.guest, "x.txt", "x\n")
	if _, err := f.p.Publish(Request{Branch: "main", Title: "t", Body: "b"}); err == nil {
		t.Fatal("保護ブランチへの push が通った")
	}
	if _, err := f.p.Publish(Request{Branch: "--force", Title: "t", Body: "b"}); err == nil {
		t.Fatal("オプションに見えるブランチ名が通った")
	}

	// 利用者が作った同名のブランチを上書きしない
	run(t, f.host, "git", "push", "-q", "origin", "main:refs/heads/users-branch")
	before := run(t, f.origin, "git", "rev-parse", "users-branch")
	run(t, f.guest, "git", "switch", "-q", "-c", "users-branch")
	commit(t, f.guest, "y.txt", "y\n")
	if _, err := f.p.Publish(Request{Branch: "users-branch", Title: "t", Body: "b"}); err == nil {
		t.Fatal("既存のリモートブランチを上書きした")
	}
	if run(t, f.origin, "git", "rev-parse", "users-branch") != before {
		t.Fatal("既存のリモートブランチが変わった")
	}
}

func TestPublishIgnoresGuestHooks(t *testing.T) {
	f := newFixture(t)
	marker := filepath.Join(t.TempDir(), "pwned")
	hook := filepath.Join(f.guest, ".git", "hooks", "post-checkout")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, f.guest, "git", "switch", "-q", "-c", "feature")
	_ = os.Remove(marker) // guest 自身の switch で作られた分は消す
	commit(t, f.guest, "a.txt", "a\n")
	if _, err := f.p.Publish(Request{Branch: "feature", Title: "t", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("guest の hook が host で実行された")
	}
}

func TestPublishRejectsEmptyBody(t *testing.T) {
	f := newFixture(t)
	run(t, f.guest, "git", "switch", "-q", "-c", "feature")
	commit(t, f.guest, "a.txt", "a\n")
	// 弾いた依頼で間隔や回数を消費しないことも見る
	f.p.MinInterval = time.Hour
	for _, body := range []string{"", " \n\t"} {
		if _, err := f.p.Publish(Request{Branch: "feature", Title: "t", Body: body}); err == nil {
			t.Fatalf("空の本文 (%q) が通った", body)
		}
	}
	if _, err := f.p.Publish(Request{Branch: "feature", Title: "t", Body: "本文"}); err != nil {
		t.Fatal(err)
	}
}

func TestPublishLimits(t *testing.T) {
	f := newFixture(t)
	run(t, f.guest, "git", "switch", "-q", "-c", "feature")
	commit(t, f.guest, "a.txt", "a\n")
	if _, err := f.p.Publish(Request{Branch: "feature", Title: strings.Repeat("あ", maxTitleRunes+1), Body: "b"}); err == nil {
		t.Fatal("長すぎるタイトルが通った")
	}
	f.p.MinInterval = time.Hour
	if _, err := f.p.Publish(Request{Branch: "feature", Title: "t", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.p.Publish(Request{Branch: "feature", Title: "t", Body: "b"}); err == nil {
		t.Fatal("間隔の制限が効かない")
	}
	f.p.MinInterval = 0
	for i := range maxBranches + 1 {
		b := fmt.Sprintf("b%d", i)
		run(t, f.guest, "git", "switch", "-q", "-c", b, "feature")
		_, err := f.p.Publish(Request{Branch: b, Title: "t", Body: "b"})
		if i+1 < maxBranches && err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if i+1 > maxBranches && err == nil {
			t.Fatal("ブランチ数の上限が効かない")
		}
	}
}

// 承認制のときは、承認が拒否された依頼では push も PR の作成もしない。
func TestPublishApprovalGatesPush(t *testing.T) {
	f := newFixture(t)
	run(t, f.guest, "git", "switch", "-q", "-c", "feature")
	commit(t, f.guest, "a.txt", "a\n")

	var got Request
	calls := 0
	f.p.Approve = func(req Request) error {
		calls++
		got = req
		return fmt.Errorf("承認されなかった")
	}
	if _, err := f.p.Publish(Request{Branch: "feature", Title: "t", Body: "b"}); err == nil {
		t.Fatal("承認が拒否されたのに push された")
	}
	if calls != 1 {
		t.Fatalf("承認は 1 回のはず: %d", calls)
	}
	if got.Branch != "feature" || got.Base != "main" || got.Body != "b" {
		t.Fatalf("承認に渡す内容が違う: %+v", got)
	}
	if out, _ := exec.Command("git", "-C", f.origin, "rev-parse", "--verify", "-q", "feature").Output(); len(out) > 0 {
		t.Fatal("承認の前に push された")
	}

	// 承認すれば push される
	f.p.Approve = func(Request) error { return nil }
	res, err := f.p.Publish(Request{Branch: "feature", Title: "t", Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Signed != 1 {
		t.Fatalf("承認後の push がおかしい: %+v", res)
	}
}

type testApprovalQuestion string

func (e testApprovalQuestion) Error() string            { return "question: " + string(e) }
func (e testApprovalQuestion) ApprovalQuestion() string { return string(e) }

// 質問で差し戻された依頼は push せず状態つきの結果で返り、質問への回答
// (Note) を添えた再申請を依頼間隔に邪魔されず何度でも出せる。
func TestPublishApprovalQuestion(t *testing.T) {
	f := newFixture(t)
	run(t, f.guest, "git", "switch", "-q", "-c", "feature")
	commit(t, f.guest, "a.txt", "a\n")

	f.p.MinInterval = time.Hour
	var got Request
	calls := 0
	f.p.Approve = func(req Request) error {
		calls++
		got = req
		if calls <= 2 {
			return testApprovalQuestion(fmt.Sprintf("確認 %d", calls))
		}
		return nil
	}

	for i, want := range []string{"確認 1", "確認 2"} {
		res, err := f.p.Publish(Request{Branch: "feature", Title: "t", Body: "b", Note: fmt.Sprintf(" 回答 %d ", i+1)})
		if err != nil {
			t.Fatalf("%d 回目の質問: %v", i+1, err)
		}
		if res.Status != StatusQuestion || res.Question != want || res.URL != "" || res.Created || res.Signed != 0 {
			t.Fatalf("%d 回目の質問結果 = %+v", i+1, res)
		}
		if got.Note != fmt.Sprintf("回答 %d", i+1) || got.Base != "main" {
			t.Fatalf("%d 回目の承認内容 = %+v", i+1, got)
		}
		if out, _ := exec.Command("git", "-C", f.origin, "rev-parse", "--verify", "-q", "feature").Output(); len(out) > 0 {
			t.Fatal("質問で差し戻されたのに push された")
		}
	}

	res, err := f.p.Publish(Request{Branch: "feature", Title: "t", Body: "b", Note: "直しました"})
	if err != nil {
		t.Fatalf("回答後の再申請: %v", err)
	}
	if res.Status != "" || res.Question != "" || res.Signed != 1 {
		t.Fatalf("再申請の結果 = %+v", res)
	}
	if calls != 3 {
		t.Fatalf("承認呼び出し = %d, want 3", calls)
	}
}

// 別の run でも、quagent が前に push したブランチに追加コミットを積める。
// 前に push したコミットは内容で照合して再利用するので履歴は書き換わらない。
func TestPublishUpdatesExistingBranch(t *testing.T) {
	f := newFixture(t)
	run(t, f.guest, "git", "switch", "-q", "-c", "feature")
	commit(t, f.guest, "a.txt", "a\n")
	res1, err := f.p.Publish(Request{Branch: "feature", Title: "t", Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if res1.Signed != 1 {
		t.Fatalf("1 回目: %+v", res1)
	}

	// 新しい run (bare repo も別) から同じ guest ブランチに積む
	p2 := &Publisher{Repo: f.host, Work: t.TempDir(), GuestURL: f.guest,
		Protected: DefaultProtected, MarkPub: f.p.MarkPub}
	commit(t, f.guest, "b.txt", "b\n")
	res2, err := p2.Publish(Request{Branch: "feature", Title: "t", Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Signed != 1 {
		t.Fatalf("追加分だけのはず: %+v", res2)
	}
	if run(t, f.origin, "git", "rev-parse", "feature~1") != res1.Head {
		t.Fatal("既に push したコミットが書き換わった")
	}
	if run(t, f.origin, "git", "rev-parse", "feature") != res2.Head {
		t.Fatal("push された先端が結果と違う")
	}

	// 変化がなければ何もしない
	res3, err := p2.Publish(Request{Branch: "feature", Title: "t", Body: "b"})
	if err != nil || res3.Signed != 0 || res3.Head != res2.Head {
		t.Fatalf("変化なしで何かした: %+v %v", res3, err)
	}
}

// guest と対応しないコミットがある既存ブランチは書き換えない。
func TestPublishRejectsForeignExistingBranch(t *testing.T) {
	f := newFixture(t)
	// 利用者が other ブランチにコミットして push 済み
	run(t, f.host, "git", "switch", "-q", "-c", "other", "main")
	commit(t, f.host, "o.txt", "o\n")
	run(t, f.host, "git", "push", "-q", "origin", "other")
	before := run(t, f.origin, "git", "rev-parse", "other")

	// guest は別の中身で同名のブランチを作る
	run(t, f.guest, "git", "switch", "-q", "-c", "other", "main")
	commit(t, f.guest, "z.txt", "z\n")
	if _, err := f.p.Publish(Request{Branch: "other", Title: "t", Body: "b"}); err == nil {
		t.Fatal("対応しないコミットがあるブランチを書き換えた")
	}
	if run(t, f.origin, "git", "rev-parse", "other") != before {
		t.Fatal("他人のブランチが変わった")
	}
}

func TestCheckBranch(t *testing.T) {
	p := &Publisher{
		Work:      t.TempDir(),
		Protected: []string{"main", "master"},
	}
	// 正常系
	if err := p.CheckBranch("feature/branch-1"); err != nil {
		t.Errorf("CheckBranch(feature/branch-1) = %v", err)
	}

	// 空文字
	if err := p.CheckBranch(""); err == nil {
		t.Error("expected error for empty branch name")
	}

	// - 始まり
	if err := p.CheckBranch("-b"); err == nil {
		t.Error("expected error for branch starting with -")
	}

	// 保護ブランチ
	if err := p.CheckBranch("main"); err == nil {
		t.Error("expected error for protected branch main")
	}
}

func TestLastLine(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"single line", "single line"},
		{"line1\nline2", "line2"},
		{"line1\nline2\n", "line2"},
		{"line1\n  line2", "  line2"},
	}
	for _, c := range cases {
		if got := lastLine(c.in); got != c.want {
			t.Errorf("lastLine(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestFinishWithGH(t *testing.T) {
	p := &Publisher{
		Repo: t.TempDir(),
	}
	const url = "https://github.com/org/repo/pull/123"
	viewJSON := func(state, title, body string) []byte {
		b, err := json.Marshal(map[string]any{
			"url": url, "state": state, "title": title, "body": body, "number": 123,
		})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	var calls []string
	record := func(args ...string) { calls = append(calls, strings.Join(args, " ")) }

	// 1. 既存の OPEN な PR があり、依頼と同じタイトル・本文なら編集しない
	calls = nil
	p.Forge = &GHForge{Dir: p.Repo, Run: func(dir string, args ...string) ([]byte, error) {
		record(args...)
		if args[0] == "pr" && args[1] == "view" {
			return viewJSON("OPEN", "title", "body"), nil
		}
		return nil, fmt.Errorf("unexpected args: %v", args)
	}}
	res, err := p.finish(Request{Branch: "feature", Title: "title", Body: "body"}, "main", "commit1", 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.URL != url || res.Created {
		t.Fatalf("unexpected res: %+v", res)
	}
	if len(calls) != 1 {
		t.Fatalf("同じ内容なのに編集した: %v", calls)
	}

	// 2. 既存の OPEN な PR でも、タイトル・本文が違えば gh api で入れ直す
	calls = nil
	p.Forge = &GHForge{Dir: p.Repo, Run: func(dir string, args ...string) ([]byte, error) {
		record(args...)
		if args[0] == "api" {
			return []byte("{}"), nil
		}
		switch args[1] {
		case "view":
			return viewJSON("OPEN", "title", ""), nil
		}
		return nil, fmt.Errorf("unexpected args: %v", args)
	}}
	res, err = p.finish(Request{Branch: "feature", Title: "title", Body: "body"}, "main", "commit1", 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.URL != url || res.Created {
		t.Fatalf("unexpected res: %+v", res)
	}
	if len(calls) != 2 || calls[1] != "api --method PATCH repos/org/repo/pulls/123 --raw-field title=title --raw-field body=body" {
		t.Fatalf("本文を入れ直していない: %v", calls)
	}

	// 3. 閉じた・マージ済みの PR は使い回さず、新しく作る
	calls = nil
	p.Forge = &GHForge{Dir: p.Repo, Run: func(dir string, args ...string) ([]byte, error) {
		record(args...)
		switch args[1] {
		case "view":
			return viewJSON("CLOSED", "title", "body"), nil
		case "create":
			return []byte("Creating pull request...\nhttps://github.com/org/repo/pull/456\n"), nil
		}
		return nil, fmt.Errorf("unexpected args: %v", args)
	}}
	res2, err := p.finish(Request{Branch: "new-feature", Title: "title", Body: "body"}, "main", "commit2", 1)
	if err != nil {
		t.Fatal(err)
	}
	if res2.URL != "https://github.com/org/repo/pull/456" || !res2.Created {
		t.Fatalf("unexpected res: %+v", res2)
	}
	if len(calls) != 2 || !strings.HasPrefix(calls[1], "pr create ") {
		t.Fatalf("新しい PR を作っていない: %v", calls)
	}

	// 4. 既存のドラフト PR に draft=false を渡すと通常の PR に戻す
	boolPtr := func(b bool) *bool { return &b }
	calls = nil
	p.Forge = &GHForge{Dir: p.Repo, Run: func(dir string, args ...string) ([]byte, error) {
		record(args...)
		viewJSON := func(draft bool) []byte {
			b, _ := json.Marshal(map[string]any{
				"url": url, "state": "OPEN", "title": "title", "body": "body", "number": 123, "isDraft": draft,
			})
			return b
		}
		switch args[1] {
		case "view":
			return viewJSON(true), nil
		case "ready":
			return nil, nil
		}
		return nil, fmt.Errorf("unexpected args: %v", args)
	}}
	res, err = p.finish(Request{Branch: "feature", Title: "title", Body: "body", Draft: boolPtr(false)}, "main", "commit1", 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Draft {
		t.Fatalf("ドラフトのまま: %+v", res)
	}
	if len(calls) != 2 || calls[1] != "pr ready "+url {
		t.Fatalf("ドラフトを解除していない: %v", calls)
	}

	// 5. 既存の通常 PR に draft=true を渡すとドラフトに戻す
	calls = nil
	p.Forge = &GHForge{Dir: p.Repo, Run: func(dir string, args ...string) ([]byte, error) {
		record(args...)
		viewJSON := func(draft bool) []byte {
			b, _ := json.Marshal(map[string]any{
				"url": url, "state": "OPEN", "title": "title", "body": "body", "number": 123, "isDraft": draft,
			})
			return b
		}
		switch args[1] {
		case "view":
			return viewJSON(false), nil
		case "ready":
			return nil, nil
		}
		return nil, fmt.Errorf("unexpected args: %v", args)
	}}
	res, err = p.finish(Request{Branch: "feature", Title: "title", Body: "body", Draft: boolPtr(true)}, "main", "commit1", 1)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Draft {
		t.Fatalf("ドラフトになっていない: %+v", res)
	}
	if len(calls) != 2 || calls[1] != "pr ready "+url+" --undo" {
		t.Fatalf("ドラフトに戻していない: %v", calls)
	}

	// 6. 新規 PR は draft=true なら --draft 付きで作る
	calls = nil
	p.Forge = &GHForge{Dir: p.Repo, Run: func(dir string, args ...string) ([]byte, error) {
		record(args...)
		switch args[1] {
		case "view":
			return viewJSON("CLOSED", "title", "body"), nil
		case "create":
			return []byte("https://github.com/org/repo/pull/789\n"), nil
		}
		return nil, fmt.Errorf("unexpected args: %v", args)
	}}
	res3, err := p.finish(Request{Branch: "draft-feature", Title: "title", Body: "body", Draft: boolPtr(true)}, "main", "commit3", 1)
	if err != nil {
		t.Fatal(err)
	}
	if !res3.Created || !res3.Draft {
		t.Fatalf("unexpected res: %+v", res3)
	}
	if len(calls) != 2 || !strings.Contains(calls[1], "--draft") {
		t.Fatalf("--draft を付けていない: %v", calls)
	}
}

func TestParsePullRequestURL(t *testing.T) {
	valid := []struct {
		raw    string
		owner  string
		repo   string
		number int
	}{
		{"https://github.com/org/repo/pull/123", "org", "repo", 123},
		{"https://ghe.example.com/org/repo/pull/7", "org", "repo", 7},
	}
	for _, c := range valid {
		owner, repo, number, err := parsePullRequestURL(c.raw)
		if err != nil {
			t.Errorf("parsePullRequestURL(%q): %v", c.raw, err)
			continue
		}
		if owner != c.owner || repo != c.repo || number != c.number {
			t.Errorf("parsePullRequestURL(%q) = %s/%s/%d, want %s/%s/%d",
				c.raw, owner, repo, number, c.owner, c.repo, c.number)
		}
	}
	invalid := []string{
		"",
		"not a url",
		"http://github.com/org/repo/pull/1",
		"https://github.com/org/repo/issues/1",
		"https://github.com/org/repo/pull/abc",
		"https://github.com/org/repo/pull/0",
		"https://github.com/org/repo/pull/-1",
		"https://github.com/org/repo/pull/",
		"https://github.com/org/repo/pull/1/files",
		"https://github.com/org/pull/1",
		"https://github.com//repo/pull/1",
		"https://github.com/org/repo/pull/1?x=1",
	}
	for _, raw := range invalid {
		if _, _, _, err := parsePullRequestURL(raw); err == nil {
			t.Errorf("parsePullRequestURL(%q) が通った", raw)
		}
	}
}

func TestGHForgeEditPR(t *testing.T) {
	var got []string
	f := &GHForge{Run: func(dir string, args ...string) ([]byte, error) {
		got = args
		return []byte("{}"), nil
	}}
	if err := f.EditPR(PullRequest{URL: "https://github.com/org/repo/pull/123"}, "title", "body"); err != nil {
		t.Fatal(err)
	}
	want := "api --method PATCH repos/org/repo/pulls/123 --raw-field title=title --raw-field body=body"
	if strings.Join(got, " ") != want {
		t.Fatalf("呼び出しが違う: %v", got)
	}

	// URL を分解できないときは gh を呼ばずにエラーにする
	called := false
	f2 := &GHForge{Run: func(dir string, args ...string) ([]byte, error) {
		called = true
		return nil, nil
	}}
	if err := f2.EditPR(PullRequest{URL: "https://github.com/org/repo/issues/1"}, "t", "b"); err == nil {
		t.Fatal("分解できない URL でエラーにならない")
	}
	if called {
		t.Fatal("分解できない URL で gh を呼んだ")
	}
}

// git 呼び出し時に transfer.fsckObjects=true が有効になっていることを確かめる。
func TestGitIOTransferFsckObjects(t *testing.T) {
	p := &Publisher{}
	dir := t.TempDir()
	out, err := p.git(dir, "config", "transfer.fsckObjects")
	if err != nil {
		t.Fatalf("git config transfer.fsckObjects: %v", err)
	}
	if out != "true" {
		t.Fatalf("transfer.fsckObjects = %q, want true", out)
	}
}

// GitConfig に同じキーがあっても、安全側の設定 (hooks 無効・fsck・maintenance 無効) が勝つ。
func TestGitIOSafetyConfigWinsOverGitConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "gitconfig")
	if err := os.WriteFile(cfg, []byte("[maintenance]\n\tauto = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	p := &Publisher{GitConfig: []string{
		"maintenance.auto=true",
		"core.hooksPath=/tmp/evil-hooks",
		"transfer.fsckObjects=false",
	}}
	for key, want := range map[string]string{
		"maintenance.auto":     "false",
		"core.hooksPath":       "/dev/null",
		"transfer.fsckObjects": "true",
	} {
		got, err := p.git(dir, "config", "--get", key)
		if err != nil {
			t.Fatalf("git config %s: %v", key, err)
		}
		if got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

// TestPublishBranchUsage は結果にブランチの使用状況 (使った数・上限・残り)
// が入り、上限到達時は専用のエラーと残り 0 が返ることを確かめる。
func TestPublishBranchUsage(t *testing.T) {
	f := newFixture(t)
	run(t, f.guest, "git", "switch", "-q", "-c", "feature")
	commit(t, f.guest, "a.txt", "a\n")

	// 失敗した依頼でも使用状況が返る (まだ 0 本)。
	res, err := f.p.Publish(Request{Branch: "feature", Title: "t", Body: ""})
	if err == nil {
		t.Fatal("空の本文が通った")
	}
	if res.BranchesUsed != 0 || res.BranchesLimit != maxBranches || res.BranchesRemaining != maxBranches {
		t.Errorf("失敗時の使用状況 = used %d, limit %d, remaining %d", res.BranchesUsed, res.BranchesLimit, res.BranchesRemaining)
	}

	// 1 本目。
	res, err = f.p.Publish(Request{Branch: "feature", Title: "t", Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if res.BranchesUsed != 1 || res.BranchesRemaining != maxBranches-1 {
		t.Errorf("1 本目の使用状況 = used %d, remaining %d", res.BranchesUsed, res.BranchesRemaining)
	}

	// 同じブランチの更新では増えない。
	res, err = f.p.Publish(Request{Branch: "feature", Title: "t", Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if res.BranchesUsed != 1 {
		t.Errorf("更新で使用数が増えた: %d", res.BranchesUsed)
	}

	// 上限まで埋める。
	for i := 1; i < maxBranches; i++ {
		b := fmt.Sprintf("b%d", i)
		run(t, f.guest, "git", "switch", "-q", "-c", b, "feature")
		res, err = f.p.Publish(Request{Branch: b, Title: "t", Body: "b"})
		if err != nil {
			t.Fatalf("%s: %v", b, err)
		}
	}
	if res.BranchesUsed != maxBranches || res.BranchesRemaining != 0 {
		t.Errorf("上限到達時の使用状況 = used %d, remaining %d", res.BranchesUsed, res.BranchesRemaining)
	}

	// 上限を超える新しいブランチは専用のエラーで、残り 0 が一緒に返る。
	run(t, f.guest, "git", "switch", "-q", "-c", "overflow", "feature")
	res, err = f.p.Publish(Request{Branch: "overflow", Title: "t", Body: "b"})
	var limitErr *BranchLimitError
	if !errors.As(err, &limitErr) {
		t.Fatalf("上限エラーが BranchLimitError でない: %v", err)
	}
	if res.BranchesUsed != maxBranches || res.BranchesRemaining != 0 {
		t.Errorf("上限エラー時の使用状況 = used %d, remaining %d", res.BranchesUsed, res.BranchesRemaining)
	}

	// 上限に達していても既存ブランチの更新はできる。
	if _, err := f.p.Publish(Request{Branch: "feature", Title: "t", Body: "b"}); err != nil {
		t.Errorf("上限後の既存ブランチ更新が失敗: %v", err)
	}
}

func TestParsePullRequestURLStrict(t *testing.T) {
	valid := []struct {
		raw    string
		owner  string
		repo   string
		number int
	}{
		{"https://github.com/my-org/my_repo.js/pull/42", "my-org", "my_repo.js", 42},
		{"https://github.com/a/b-c.d_e/pull/1", "a", "b-c.d_e", 1},
	}
	for _, c := range valid {
		owner, repo, number, err := parsePullRequestURL(c.raw)
		if err != nil {
			t.Errorf("parsePullRequestURL(%q): %v", c.raw, err)
			continue
		}
		if owner != c.owner || repo != c.repo || number != c.number {
			t.Errorf("parsePullRequestURL(%q) = %s/%s/%d, want %s/%s/%d",
				c.raw, owner, repo, number, c.owner, c.repo, c.number)
		}
	}
	invalid := []string{
		// ポート付きのホストは gh が返す URL には現れない
		"https://github.com:443/org/repo/pull/1",
		// 末尾のスラッシュで要素が増える
		"https://github.com/org/repo/pull/1/",
		// pull の複数形は受け付けない
		"https://github.com/org/repo/pulls/1",
		// エンコードされた区切りは、デコード後のパスで要素が増える
		"https://github.com/org%2Fevil/repo/pull/1",
		"https://github.com/org/repo%2Fevil/pull/1",
		// int に収まらない番号
		"https://github.com/org/repo/pull/99999999999999999999999999999",
		// 符号や空白の付いた番号
		"https://github.com/org/repo/pull/+12",
		"https://github.com/org/repo/pull/ 12",
		"https://github.com/org/repo/pull/12 ",
		// 制御文字を含む owner / repo (デコード後に紛れ込む)
		"https://github.com/or%0Ag/repo/pull/1",
		"https://github.com/org/re%0Apo/pull/1",
		"https://github.com/org/re%00po/pull/1",
		// GitHub の名前に現れない文字
		"https://github.com/or_g/repo/pull/1",
		"https://github.com/org/re po/pull/1",
		"https://github.com/org/re?po/pull/1",
		// フラグメントと空のクエリ
		"https://github.com/org/repo/pull/1#files",
		"https://github.com/org/repo/pull/1?",
		// ユーザー情報と空のホスト
		"https://user@github.com/org/repo/pull/1",
		"https:///org/repo/pull/1",
		// "." と ".." の owner / repo
		"https://github.com/../repo/pull/1",
		"https://github.com/org/./pull/1",
		// 不正なパーセントエンコードは url.Parse のエラーになる
		"https://github.com/org/re%zz/pull/1",
	}
	for _, raw := range invalid {
		if _, _, _, err := parsePullRequestURL(raw); err == nil {
			t.Errorf("parsePullRequestURL(%q) が通った", raw)
		}
	}
}

func TestGHForgeEditPRCalls(t *testing.T) {
	const prURL = "https://github.com/org/repo/pull/123"
	cases := []struct {
		name  string
		title string
		body  string
	}{
		{"先頭がハイフンのタイトル", "--method DELETE", "body"},
		{"フラグに見える本文", "title", "--raw-field title=hacked"},
		{"イコールを含む値", "a=b", "x=y=z"},
		{"空のタイトルと本文", "", ""},
		{"改行を含む本文", "title", "1行目\n2行目\n"},
		{"非常に長い本文", "title", strings.Repeat("あ", 50000)},
		{"日本語", "日本語のタイトル", "日本語の本文です"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var calls [][]string
			var gotDir string
			f := &GHForge{Dir: "workdir", Run: func(dir string, args ...string) ([]byte, error) {
				gotDir = dir
				calls = append(calls, append([]string(nil), args...))
				return []byte("{}"), nil
			}}
			if err := f.EditPR(PullRequest{URL: prURL}, c.title, c.body); err != nil {
				t.Fatal(err)
			}
			if gotDir != "workdir" {
				t.Errorf("dir = %q, want workdir", gotDir)
			}
			if len(calls) != 1 {
				t.Fatalf("呼び出しは %d 回, want 1 回: %v", len(calls), calls)
			}
			want := []string{"api", "--method", "PATCH", "repos/org/repo/pulls/123",
				"--raw-field", "title=" + c.title, "--raw-field", "body=" + c.body}
			if !reflect.DeepEqual(calls[0], want) {
				t.Errorf("引数が違う: got %q, want %q", calls[0], want)
			}
		})
	}
}

func TestGHForgeEditPRErrors(t *testing.T) {
	// URL が無いときは gh を呼ばない
	called := false
	f := &GHForge{Run: func(dir string, args ...string) ([]byte, error) {
		called = true
		return nil, nil
	}}
	if err := f.EditPR(PullRequest{}, "t", "b"); err == nil {
		t.Fatal("URL が無いのにエラーにならない")
	}
	if called {
		t.Fatal("URL が無いのに gh を呼んだ")
	}

	// gh が失敗したら、向き先のエンドポイントと gh の出力を含むエラーを返す
	f2 := &GHForge{Run: func(dir string, args ...string) ([]byte, error) {
		return []byte("boom"), errors.New("exit status 1")
	}}
	err := f2.EditPR(PullRequest{URL: "https://github.com/org/repo/pull/123"}, "t", "b")
	if err == nil {
		t.Fatal("gh の失敗がエラーにならない")
	}
	if !strings.Contains(err.Error(), "gh api (PATCH repos/org/repo/pulls/123)") {
		t.Errorf("エラーにエンドポイントが無い: %v", err)
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Errorf("エラーに gh の出力が無い: %v", err)
	}
}
