package access

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/headerpolicy"
	"github.com/nananek/quagent/internal/netns"
)

type fakeApplier struct {
	last      []netns.Grant
	lastRelax map[string]headerpolicy.HostRule
}

func (f *fakeApplier) SetGrants(gs []netns.Grant) error { f.last = gs; return nil }
func (f *fakeApplier) SetRelaxations(rules map[string]headerpolicy.HostRule) error {
	f.lastRelax = rules
	return nil
}

func (f *fakeApplier) has(pattern string) (netns.Grant, bool) {
	for _, g := range f.last {
		if g.Pattern == pattern {
			return g, true
		}
	}
	return netns.Grant{}, false
}

func newTestManager(t *testing.T) (*Manager, *fakeApplier) {
	t.Helper()
	f := &fakeApplier{}
	m, err := NewManager(f, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	return m, f
}

func TestNormalizeDomains(t *testing.T) {
	got, err := NormalizeDomains([]string{"PyPI.org.", "files.pythonhosted.org", "pypi.org", "*.githubusercontent.com"})
	if err != nil {
		t.Fatal(err)
	}
	want := "*.githubusercontent.com,files.pythonhosted.org,pypi.org"
	if strings.Join(got, ",") != want {
		t.Fatalf("got %v", got)
	}
	for _, bad := range []string{"", "localhost", "1.2.3.4", "*", "a..b", "exa mple.com", "*.*.com", "-a.com"} {
		if _, err := NormalizeDomains([]string{bad}); err == nil {
			t.Errorf("%q が通ってしまう", bad)
		}
	}
}

func TestOnceApproval(t *testing.T) {
	m, f := newTestManager(t)
	r, err := m.Submit([]string{"pypi.org", "files.pythonhosted.org"}, "依存の取得")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Pending()) != 1 {
		t.Fatal("承認待ちに積まれていない")
	}
	res, _ := m.Wait(context.Background(), r.ID, 10*time.Millisecond)
	if res.Status != Pending {
		t.Fatalf("決まる前に %s になった", res.Status)
	}
	if err := m.Decide(r.ID, Decision{Status: Approved, Kind: Once}); err != nil {
		t.Fatal(err)
	}
	res, _ = m.Wait(context.Background(), r.ID, time.Second)
	if res.Status != Approved || res.ExpiresAt == "" {
		t.Fatalf("unexpected %+v", res)
	}
	g, ok := f.has("pypi.org")
	if !ok || g.Expires == 0 {
		t.Fatalf("時限付きで反映されていない: %+v", f.last)
	}
	if len(m.Pending()) != 0 {
		t.Fatal("決着後も承認待ちに残っている")
	}
	// Once は次の申請で再確認される
	r2, _ := m.Submit([]string{"pypi.org"}, "再度")
	if len(m.Pending()) != 1 {
		t.Fatalf("Once 承認後の再申請が確認なしで通った: %+v", r2)
	}
}

func TestSessionApprovalSkipsLaterRequests(t *testing.T) {
	m, f := newTestManager(t)
	r, _ := m.Submit([]string{"registry.npmjs.org"}, "npm install")
	_ = m.Decide(r.ID, Decision{Status: Approved, Kind: Session})
	if g, ok := f.has("registry.npmjs.org"); !ok || g.Expires != 0 {
		t.Fatal("期限なしで反映されていない")
	}
	if _, err := m.Release([]string{"registry.npmjs.org"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.has("registry.npmjs.org"); ok {
		t.Fatal("放棄しても許可が残っている")
	}
	r2, _ := m.Submit([]string{"registry.npmjs.org"}, "もう一度")
	res, _ := m.Wait(context.Background(), r2.ID, time.Second)
	if res.Status != Approved || !res.Auto {
		t.Fatalf("セッション中の再申請が自動で通らない: %+v", res)
	}
	// 一部でも未確認のドメインが混じれば確認に回る
	_, _ = m.Submit([]string{"registry.npmjs.org", "example.com"}, "混在")
	if len(m.Pending()) != 1 {
		t.Fatal("未確認ドメイン混じりの申請が自動で通った")
	}
}

func TestAlwaysPersists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "always.json")
	m, _ := NewManager(&fakeApplier{}, path)
	r, _ := m.Submit([]string{"pypi.org"}, "pip")
	if err := m.Decide(r.ID, Decision{Status: Approved, Kind: Always}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("保存されていない")
	}
	m2, err := NewManager(&fakeApplier{}, path)
	if err != nil {
		t.Fatal(err)
	}
	r2, _ := m2.Submit([]string{"pypi.org"}, "別プロジェクト")
	res, _ := m2.Wait(context.Background(), r2.ID, time.Second)
	if res.Status != Approved || !res.Auto {
		t.Fatalf("以後確認しないが効いていない: %+v", res)
	}
}

func TestDeniedAndQuestion(t *testing.T) {
	m, f := newTestManager(t)
	r, _ := m.Submit([]string{"example.com"}, "x")
	_ = m.Decide(r.ID, Decision{Status: Denied})
	res, _ := m.Wait(context.Background(), r.ID, time.Second)
	if res.Status != Denied || len(f.last) != 0 {
		t.Fatalf("%+v %+v", res, f.last)
	}
	r2, _ := m.Submit([]string{"example.org"}, "y")
	_ = m.Decide(r2.ID, Decision{Status: Question, Question: "何に使う?"})
	res, _ = m.Wait(context.Background(), r2.ID, time.Second)
	if res.Status != Question || res.Question != "何に使う?" {
		t.Fatalf("%+v", res)
	}
}

func TestTimeout(t *testing.T) {
	m, f := newTestManager(t)
	r, _ := m.Submit([]string{"example.com"}, "x")
	r.Created = time.Now().Add(-DecisionTimeout - time.Second)
	res, _ := m.Wait(context.Background(), r.ID, time.Second)
	if res.Status != TimedOut {
		t.Fatalf("時間切れにならない: %+v", res)
	}
	if len(m.Pending()) != 0 {
		t.Fatal("時間切れ後も承認待ちに残っている")
	}
	// 時間切れ後の承認は効かない
	if err := m.Decide(r.ID, Decision{Status: Approved, Kind: Once}); err == nil {
		t.Fatal("時間切れ後の承認がエラーにならない")
	}
	res, _ = m.Wait(context.Background(), r.ID, time.Second)
	if res.Status != TimedOut {
		t.Fatalf("時間切れ後に結果が変わった: %+v", res)
	}
	if _, ok := f.has("example.com"); ok {
		t.Fatal("時間切れ後の承認で許可が入った")
	}
}

func TestRemoveAlways(t *testing.T) {
	path := filepath.Join(t.TempDir(), "always.json")
	m, _ := NewManager(&fakeApplier{}, path)
	r, _ := m.Submit([]string{"pypi.org", "registry.npmjs.org"}, "x")
	if err := m.Decide(r.ID, Decision{Status: Approved, Kind: Always}); err != nil {
		t.Fatal(err)
	}
	removed, err := RemoveAlways(path, []string{"pypi.org", "nothere.example"})
	if err != nil || len(removed) != 1 || removed[0] != "pypi.org" {
		t.Fatalf("removed=%v err=%v", removed, err)
	}
	list, _ := LoadAlways(path)
	if len(list) != 1 || list[0] != "registry.npmjs.org" {
		t.Fatalf("残りが違う: %v", list)
	}
	// 取り消したものは次の Manager で再び確認に回る
	m2, _ := NewManager(&fakeApplier{}, path)
	_, _ = m2.Submit([]string{"pypi.org"}, "y")
	if len(m2.Pending()) != 1 {
		t.Fatal("取り消したドメインが確認なしで通った")
	}
}

func TestOnlyOnePending(t *testing.T) {
	m, _ := newTestManager(t)
	r, err := m.Submit([]string{"a.example"}, "x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Submit([]string{"b.example"}, "y"); err == nil {
		t.Fatal("承認待ちがあるのに次の申請が通った")
	}
	if len(m.Pending()) != 1 {
		t.Fatal("承認待ちが増えた")
	}
	_ = m.Decide(r.ID, Decision{Status: Question, Question: "?"})
	if _, err := m.Submit([]string{"b.example"}, "y"); err != nil {
		t.Fatalf("決着後の申請が通らない: %v", err)
	}
}

func TestDenyCooldown(t *testing.T) {
	m, _ := newTestManager(t)
	now := time.Now()
	m.now = func() time.Time { return now }
	r, _ := m.Submit([]string{"a.example", "b.example"}, "x")
	_ = m.Decide(r.ID, Decision{Status: Denied})
	if _, err := m.Submit([]string{"b.example"}, "言い換え"); err == nil {
		t.Fatal("拒否直後の再申請が通った")
	}
	if _, err := m.Submit([]string{"c.example"}, "別件"); err != nil {
		t.Fatalf("無関係なドメインまで止まった: %v", err)
	}
	r3 := m.Pending()[0]
	_ = m.Decide(r3.ID, Decision{Status: Denied})
	now = now.Add(DenyCooldown + time.Second)
	if _, err := m.Submit([]string{"b.example"}, "時間が経った"); err != nil {
		t.Fatalf("待ち時間の後も再申請できない: %v", err)
	}
}

func TestDeniedForgetsExpired(t *testing.T) {
	m, _ := newTestManager(t)
	now := time.Now()
	m.now = func() time.Time { return now }
	r, _ := m.Submit([]string{"a.example"}, "x")
	_ = m.Decide(r.ID, Decision{Status: Denied})
	now = now.Add(DenyCooldown + time.Second)
	r, _ = m.Submit([]string{"b.example"}, "y")
	_ = m.Decide(r.ID, Decision{Status: Denied})
	if _, ok := m.denied["a.example"]; ok || len(m.denied) != 1 {
		t.Fatalf("再申請できるようになった記録が残っている: %v", m.denied)
	}
}

func TestAlwaysFileIsPrivate(t *testing.T) {
	m, _ := newTestManager(t)
	r, _ := m.Submit([]string{"pypi.org"}, "x")
	if err := m.Decide(r.ID, Decision{Status: Approved, Kind: Always}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(m.alwaysPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("権限が %o", perm)
	}
}

func TestTimeoutAlsoCoolsDown(t *testing.T) {
	m, _ := newTestManager(t)
	r, _ := m.Submit([]string{"a.example"}, "x")
	r.Created = time.Now().Add(-DecisionTimeout - time.Second)
	_, _ = m.Wait(context.Background(), r.ID, time.Second)
	if _, err := m.Submit([]string{"a.example"}, "again"); err == nil {
		t.Fatal("時間切れ直後の再申請が通った")
	}
}

func TestLimits(t *testing.T) {
	m, _ := newTestManager(t)
	var many []string
	for i := range MaxDomains + 1 {
		many = append(many, fmt.Sprintf("d%d.example", i))
	}
	if _, err := m.Submit(many, "x"); err == nil {
		t.Fatal("ドメイン数の上限が効かない")
	}
	if _, err := m.Submit([]string{"a.example"}, strings.Repeat("あ", MaxReasonRunes+1)); err == nil {
		t.Fatal("理由の長さの上限が効かない")
	}
}

func TestSettledAreForgotten(t *testing.T) {
	m, _ := newTestManager(t)
	_ = m.Preallow([]string{"a.example"})
	first, _ := m.Submit([]string{"a.example"}, "x")
	for range keepSettled + 5 {
		if _, err := m.Submit([]string{"a.example"}, "x"); err != nil {
			t.Fatal(err)
		}
	}
	if len(m.byID) > keepSettled {
		t.Fatalf("決着済みの申請が溜まり続ける: %d", len(m.byID))
	}
	if _, ok := m.Settled(first.ID); ok {
		t.Fatal("古い申請を忘れていない")
	}
}

func TestRevokeClosesTempGrant(t *testing.T) {
	m, _ := newTestManager(t)
	if err := m.Preallow([]string{"tmp.example", "keep.example"}); err != nil {
		t.Fatal(err)
	}
	// 放棄ではなく取り消し: session 扱いも外れる
	if _, err := m.Release([]string{"tmp.example"}); err != nil {
		t.Fatal(err)
	}
	r, err := m.Submit([]string{"tmp.example"}, "再申請")
	if err != nil {
		t.Fatal(err)
	}
	if !r.result.Auto {
		t.Fatal("Release 後も自動で通るはず (session が残る)")
	}
	revoked, err := m.Revoke([]string{"tmp.example"})
	if err != nil {
		t.Fatal(err)
	}
	// Submit の自動許可で grant し直されているので取り消し対象になる
	if len(revoked) != 1 || revoked[0] != "tmp.example" {
		t.Fatalf("取り消しが効かない: %v", revoked)
	}
	if _, ok := m.Grants()["tmp.example"]; ok {
		t.Fatal("grants に残っている")
	}
	// 取り消し後は通常の申請に戻る (確認なしでは通らない)
	r2, err := m.Submit([]string{"tmp.example"}, "再申請")
	if err != nil {
		t.Fatal(err)
	}
	if r2.result.Auto {
		t.Fatal("取り消し後も自動で通ってしまう")
	}
	// 触っていない方は残る
	if _, ok := m.Grants()["keep.example"]; !ok {
		t.Fatal("関係ない許可まで消えた")
	}
}

func TestRelaxationLifecycle(t *testing.T) {
	m, f := newTestManager(t)

	// 1. バリデーションエラー
	if _, err := m.SubmitRelaxation(Relaxation{Host: ""}, "reason"); err == nil {
		t.Fatal("空のホスト名が通った")
	}
	if _, err := m.SubmitRelaxation(Relaxation{Host: "api.example.com"}, ""); err == nil {
		t.Fatal("空の理由が通った")
	}

	// 2. 申請提出
	req, err := m.SubmitRelaxation(Relaxation{
		Host:      "api.github.com",
		Headers:   []string{"Authorization", "X-Custom-*"},
		Methods:   []string{"POST", "PUT"},
		AllowBody: true,
	}, "PR 作成のため")
	if err != nil {
		t.Fatal(err)
	}

	pending := m.PendingRelaxations()
	if len(pending) != 1 || pending[0].ID != req.ID {
		t.Fatalf("pendingRelaxations = %+v", pending)
	}

	// 3. 待機 (pending 状態)
	res, err := m.WaitRelaxation(context.Background(), req.ID, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != Pending {
		t.Fatalf("status = %s, want pending", res.Status)
	}

	// 4. Once 承認
	if err := m.DecideRelaxation(req.ID, Decision{Status: Approved, Kind: Once}); err != nil {
		t.Fatal(err)
	}

	res, err = m.WaitRelaxation(context.Background(), req.ID, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != Approved || res.Kind != Once || res.ExpiresAt == "" {
		t.Fatalf("unexpected result: %+v", res)
	}

	active := m.Relaxations()
	rule, ok := active["api.github.com"]
	if !ok || !rule.AllowRequestBody || len(rule.AllowedMethods) != 2 {
		t.Fatalf("active relaxations mismatch: %+v", active)
	}
	if f.lastRelax["api.github.com"].AllowRequestBody != true {
		t.Fatalf("applier did not receive relaxation: %+v", f.lastRelax)
	}

	// 5. 放棄 (Release)
	if err := m.ReleaseRelaxation("api.github.com"); err != nil {
		t.Fatal(err)
	}
	if len(m.Relaxations()) != 0 {
		t.Fatalf("relaxations not empty after release: %+v", m.Relaxations())
	}

	// 6. Session 承認と自動再承認
	req2, err := m.SubmitRelaxation(Relaxation{
		Host:      "registry.example.org",
		Methods:   []string{"POST"},
		AllowBody: true,
	}, "Docker push")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.DecideRelaxation(req2.ID, Decision{Status: Approved, Kind: Session}); err != nil {
		t.Fatal(err)
	}

	// 解放後、再申請すると session 記憶により即時自動承認 (Auto: true)
	_ = m.ReleaseRelaxation("registry.example.org")
	req3, err := m.SubmitRelaxation(Relaxation{Host: "registry.example.org"}, "再プッシュ")
	if err != nil {
		t.Fatal(err)
	}
	res3, _ := m.WaitRelaxation(context.Background(), req3.ID, 10*time.Millisecond)
	if res3.Status != Approved || !res3.Auto {
		t.Fatalf("expected auto approved session relaxation, got %+v", res3)
	}

	// 7. 拒否 (Denied)
	req4, _ := m.SubmitRelaxation(Relaxation{Host: "denied.example.com"}, "test")
	if err := m.DecideRelaxation(req4.ID, Decision{Status: Denied}); err != nil {
		t.Fatal(err)
	}
	res4, _ := m.WaitRelaxation(context.Background(), req4.ID, 10*time.Millisecond)
	if res4.Status != Denied {
		t.Fatalf("status = %s, want denied", res4.Status)
	}
}

// TestPruneRelaxationsExpiresOnce は、Once 承認の動的緩和が期限どおりに失効し、
// プロキシ (Applier) へ反映されることを確かめる。子側は緩和の期限を知らないので、
// 親が PruneRelaxations を呼ばないと失効しない。
func TestPruneRelaxationsExpiresOnce(t *testing.T) {
	m, f := newTestManager(t)
	base := time.Now()
	m.now = func() time.Time { return base }

	req, err := m.SubmitRelaxation(Relaxation{Host: "api.example.com", Methods: []string{"POST"}}, "理由")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.DecideRelaxation(req.ID, Decision{Status: Approved, Kind: Once}); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Relaxations()["api.example.com"]; !ok {
		t.Fatal("Once 承認直後に緩和が有効でない")
	}

	// 期限内は失効しない
	m.PruneRelaxations()
	if _, ok := f.lastRelax["api.example.com"]; !ok {
		t.Fatal("期限前に失効した")
	}

	// 期限を過ぎると失効し、プロキシへも反映される
	m.now = func() time.Time { return base.Add(OnceTTL + time.Minute) }
	m.PruneRelaxations()
	if _, ok := m.Relaxations()["api.example.com"]; ok {
		t.Fatal("期限切れの緩和が有効なまま")
	}
	if _, ok := f.lastRelax["api.example.com"]; ok {
		t.Fatalf("期限切れの緩和がプロキシに残る: %+v", f.lastRelax)
	}
}

// errApplier は SetRelaxations を必ず失敗させる Applier (反映失敗時の挙動用)。
type errApplier struct{ err error }

func (e errApplier) SetGrants([]netns.Grant) error { return nil }
func (e errApplier) SetRelaxations(map[string]headerpolicy.HostRule) error {
	return e.err
}

// TestDecideRelaxationValidatesKind は、不正な種別を claim の前に弾き、
// 申請が宙に浮かないことを確かめる。
func TestDecideRelaxationValidatesKind(t *testing.T) {
	m, _ := newTestManager(t)
	req, err := m.SubmitRelaxation(Relaxation{Host: "api.example.com", Methods: []string{"POST"}}, "理由")
	if err != nil {
		t.Fatal(err)
	}

	if err := m.DecideRelaxation(req.ID, Decision{Status: Approved, Kind: Kind("bogus")}); err == nil {
		t.Fatal("不正な種別が通った")
	}
	// claim していないので、まだ pending のまま
	res, err := m.WaitRelaxation(context.Background(), req.ID, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != Pending {
		t.Fatalf("status = %s, want pending", res.Status)
	}

	// 正しい種別なら承認して決着する
	if err := m.DecideRelaxation(req.ID, Decision{Status: Approved, Kind: Once}); err != nil {
		t.Fatal(err)
	}
	res, err = m.WaitRelaxation(context.Background(), req.ID, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != Approved {
		t.Fatalf("status = %s, want approved", res.Status)
	}
}

// TestDecideRelaxationSettlesOnApplyError は、反映に失敗しても待機側が
// 止まらない (Denied で決着する) ことを確かめる。
func TestDecideRelaxationSettlesOnApplyError(t *testing.T) {
	m, err := NewManager(errApplier{err: errors.New("boom")}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	req, err := m.SubmitRelaxation(Relaxation{Host: "api.example.com", Methods: []string{"POST"}}, "理由")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.DecideRelaxation(req.ID, Decision{Status: Approved, Kind: Once}); err == nil {
		t.Fatal("反映失敗なのにエラーにならない")
	}
	res, err := m.WaitRelaxation(context.Background(), req.ID, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != Denied {
		t.Fatalf("status = %s, want denied", res.Status)
	}
}

// TestManagerDefaultTimeouts は構築時オプション無しの既定値が従来どおり
// 10 分であることを確かめる。
func TestManagerDefaultTimeouts(t *testing.T) {
	m, _ := newTestManager(t)
	if got := m.DecisionTimeout(); got != DecisionTimeout {
		t.Errorf("DecisionTimeout = %s, want %s", got, DecisionTimeout)
	}
	if got := m.DecisionTimeout(); got != 10*time.Minute {
		t.Errorf("DecisionTimeout = %s, want 10m", got)
	}
	if got := m.DenyCooldown(); got != DenyCooldown {
		t.Errorf("DenyCooldown = %s, want %s", got, DenyCooldown)
	}
	if got := m.DenyCooldown(); got != 10*time.Minute {
		t.Errorf("DenyCooldown = %s, want 10m", got)
	}
}

func TestCustomDecisionTimeout(t *testing.T) {
	const custom = 2 * time.Minute
	m, err := NewManager(&fakeApplier{}, filepath.Join(t.TempDir(), "always.json"), WithTimeouts(custom, DenyCooldown))
	if err != nil {
		t.Fatal(err)
	}
	if got := m.DecisionTimeout(); got != custom {
		t.Fatalf("DecisionTimeout = %s, want %s", got, custom)
	}
	r, err := m.Submit([]string{"custom.example"}, "x")
	if err != nil {
		t.Fatal(err)
	}
	res, err := m.Wait(context.Background(), r.ID, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != Pending {
		t.Fatalf("期限内なのに %s になった", res.Status)
	}
	// 既定の 10 分ではなく、設定した 2 分を過ぎた時点で時間切れになる。
	r.Created = time.Now().Add(-custom - time.Second)
	res, err = m.Wait(context.Background(), r.ID, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != TimedOut {
		t.Fatalf("custom timeout を過ぎたのに %s になった", res.Status)
	}
}

func TestCustomDenyCooldown(t *testing.T) {
	const custom = 3 * time.Second
	m, err := NewManager(&fakeApplier{}, filepath.Join(t.TempDir(), "always.json"), WithTimeouts(DecisionTimeout, custom))
	if err != nil {
		t.Fatal(err)
	}
	if got := m.DenyCooldown(); got != custom {
		t.Fatalf("DenyCooldown = %s, want %s", got, custom)
	}
	now := time.Now()
	m.now = func() time.Time { return now }
	r, err := m.Submit([]string{"cooldown.example"}, "x")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Decide(r.ID, Decision{Status: Denied}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Submit([]string{"cooldown.example"}, "again"); err == nil {
		t.Fatal("クールダウン中の再申請が通った")
	}
	// 既定の 10 分ではなく、設定した 3 秒を過ぎれば再申請できる。
	now = now.Add(custom + time.Second)
	if _, err := m.Submit([]string{"cooldown.example"}, "after"); err != nil {
		t.Fatalf("設定したクールダウン後の再申請が通らない: %v", err)
	}
}

func TestZeroDenyCooldownDisablesCooldown(t *testing.T) {
	f := &fakeApplier{}
	m, err := NewManager(f, filepath.Join(t.TempDir(), "always.json"), WithTimeouts(DecisionTimeout, 0))
	if err != nil {
		t.Fatal(err)
	}
	if got := m.DenyCooldown(); got != 0 {
		t.Fatalf("DenyCooldown = %s, want 0", got)
	}
	r, err := m.Submit([]string{"no-cooldown.example"}, "x")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Decide(r.ID, Decision{Status: Denied}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.has("no-cooldown.example"); ok {
		t.Fatal("拒否したのに許可が入った")
	}
	r2, err := m.Submit([]string{"no-cooldown.example"}, "again")
	if err != nil {
		t.Fatalf("0s クールダウンなのに再申請が拒否された: %v", err)
	}
	if res, settled := m.Settled(r2.ID); settled {
		t.Fatalf("拒否後の再申請が確認なしで通った: %+v", res)
	}
	if len(m.Pending()) != 1 {
		t.Fatalf("再申請が承認待ちになっていない: pending=%d", len(m.Pending()))
	}
	if _, ok := f.has("no-cooldown.example"); ok {
		t.Fatal("再申請が承認される前に許可が入った")
	}
	if err := m.Decide(r2.ID, Decision{Status: Denied}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.has("no-cooldown.example"); ok {
		t.Fatal("再申請を拒否したのに許可が入った")
	}
}

func TestWithTimeoutsRejectsOutOfRange(t *testing.T) {
	cases := []struct {
		name         string
		decision     time.Duration
		cooldown     time.Duration
		wantDecision time.Duration
		wantCooldown time.Duration
	}{
		{"負値は既定のまま", -time.Minute, -time.Second, DecisionTimeout, DenyCooldown},
		{"下限未満は既定のまま", 30 * time.Second, -time.Second, DecisionTimeout, DenyCooldown},
		{"上限超過は既定のまま", 25 * time.Hour, 25 * time.Hour, DecisionTimeout, DenyCooldown},
		{"0 の decision は既定のまま", 0, 0, DecisionTimeout, 0},
		{"境界の下限", MinDecisionTimeout, MinDenyCooldown, MinDecisionTimeout, MinDenyCooldown},
		{"境界の上限", MaxDecisionTimeout, MaxDenyCooldown, MaxDecisionTimeout, MaxDenyCooldown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := NewManager(&fakeApplier{}, filepath.Join(t.TempDir(), "always.json"), WithTimeouts(tc.decision, tc.cooldown))
			if err != nil {
				t.Fatal(err)
			}
			if got := m.DecisionTimeout(); got != tc.wantDecision {
				t.Errorf("DecisionTimeout = %s, want %s", got, tc.wantDecision)
			}
			if got := m.DenyCooldown(); got != tc.wantCooldown {
				t.Errorf("DenyCooldown = %s, want %s", got, tc.wantCooldown)
			}
		})
	}
}

func TestMaxDecisionTimeoutPendingBounded(t *testing.T) {
	m, err := NewManager(&fakeApplier{}, filepath.Join(t.TempDir(), "always.json"), WithTimeouts(MaxDecisionTimeout, DenyCooldown))
	if err != nil {
		t.Fatal(err)
	}
	r, err := m.Submit([]string{"max-timeout.example"}, "x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Submit([]string{"other.example"}, "y"); err == nil {
		t.Fatal("上限タイムアウトでも承認待ち 1 件制限が効かない")
	}
	res, err := m.Wait(context.Background(), r.ID, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != Pending || len(m.Pending()) != 1 {
		t.Fatalf("上限タイムアウトで滞留状態が壊れた: result=%+v pending=%d", res, len(m.Pending()))
	}
	if _, ok := m.Settled(r.ID); ok {
		t.Fatal("期限内なのに決着した")
	}
	// 上限 24h を過ぎた時点で時間切れになり、承認待ちが残らない。
	r.Created = time.Now().Add(-MaxDecisionTimeout - time.Second)
	res, err = m.Wait(context.Background(), r.ID, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != TimedOut {
		t.Fatalf("上限経過後に時間切れにならない: %+v", res)
	}
	if len(m.Pending()) != 0 {
		t.Fatalf("時間切れ後も承認待ちが残っている: %d", len(m.Pending()))
	}
}

func TestCustomRelaxationTimeout(t *testing.T) {
	m, err := NewManager(&fakeApplier{}, filepath.Join(t.TempDir(), "always.json"), WithTimeouts(MinDecisionTimeout, time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	// タイマーの実時間を短くするため、テスト内で解決値だけ短縮する。
	m.decisionTimeout = 80 * time.Millisecond
	req, err := m.SubmitRelaxation(Relaxation{Host: "api.example.com"}, "理由")
	if err != nil {
		t.Fatal(err)
	}
	res, err := m.WaitRelaxation(context.Background(), req.ID, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != TimedOut {
		t.Fatalf("設定した緩和タイムアウトで時間切れにならない: %+v", res)
	}
}

// TestRelaxationSessionScopeIsNotWidened は、このセッション中の承認がホスト単位では
// なくスコープ単位で効くことを確かめる。狭い承認で広い緩和が無審査に通ってはならない。
func TestRelaxationSessionScopeIsNotWidened(t *testing.T) {
	m, _ := newTestManager(t)

	// 「GET だけ」をこのセッション中に許可する。
	req1, err := m.SubmitRelaxation(Relaxation{Host: "api.example.com", Methods: []string{"GET"}}, "read")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.DecideRelaxation(req1.ID, Decision{Status: Approved, Kind: Session}); err != nil {
		t.Fatal(err)
	}

	// 承認していない広いスコープは無審査で通ってはいけない (pending のまま)。
	req2, err := m.SubmitRelaxation(Relaxation{
		Host: "api.example.com", Headers: []string{"Authorization"},
		Methods: []string{"POST"}, AllowBody: true,
	}, "upload")
	if err != nil {
		t.Fatal(err)
	}
	if res, settled := m.SettledRelaxation(req2.ID); settled {
		t.Fatalf("承認していないスコープが無審査で通った: %+v", res)
	}

	// 承認済みスコープ内 (GET) の再申請はこれまでどおり自動承認。
	req3, err := m.SubmitRelaxation(Relaxation{Host: "api.example.com", Methods: []string{"GET"}}, "read again")
	if err != nil {
		t.Fatal(err)
	}
	if res, settled := m.SettledRelaxation(req3.ID); !settled || !res.Auto {
		t.Fatalf("承認済みスコープの再申請が自動承認されない: %+v settled=%v", res, settled)
	}
}
