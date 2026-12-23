// Package access はエージェントからの接続先申請と、人間による承認を管理する。
//
// 申請は「理由 + ドメイン群」をひとまとめに扱い、承認も一括で行う。承認の種類:
//   - Once:    今回は許可。OnceTTL 後に新規接続を止める (確立済みの接続は切らない)
//   - Session: この VM のあいだ確認しない。エージェントが放棄しても、再申請は自動で通る
//   - Always:  以後確認しない (全プロジェクト共通、ファイルに保存)
//
// 申請中のドメインが全部 Session/Always 済みなら確認せずに通す。
// DecisionTimeout 内に応答がなければ時間切れとして拒否する。
package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nananek/quagent/internal/headerpolicy"
	"github.com/nananek/quagent/internal/netns"
	"github.com/nananek/quagent/internal/paths"
)

const (
	OnceTTL         = 5 * time.Minute
	DecisionTimeout = 10 * time.Minute
	// DenyCooldown のあいだ、拒否 (時間切れを含む) されたドメインは再申請できない。
	DenyCooldown = 10 * time.Minute
	// DecisionTimeout / DenyCooldown の設定可能範囲。config の approval と共有する。
	MinDecisionTimeout = time.Minute
	MaxDecisionTimeout = 24 * time.Hour
	MinDenyCooldown    = time.Duration(0)
	MaxDenyCooldown    = 24 * time.Hour
	// 1 回の申請で扱う上限 (承認コンソールを埋め尽くされないように)。
	MaxDomains     = 20
	MaxReasonRunes = 1000
	// 決着済みの申請を覚えておく件数。
	keepSettled = 200
)

// Kind は承認の種類。
type Kind string

const (
	Once    Kind = "once"
	Session Kind = "session"
	Always  Kind = "always"
)

// Status は申請の結果。
type Status string

const (
	Approved Status = "approved"
	Denied   Status = "denied"
	Question Status = "question" // 承認者からの問い返し。答えを理由に含めて再申請してもらう
	TimedOut Status = "timeout"
	Pending  Status = "pending" // まだ決まっていない (Wait で待ち続ける)
)

// Result は申請に対する応答。
type Result struct {
	RequestID int      `json:"request_id"`
	Status    Status   `json:"status"`
	Kind      Kind     `json:"kind,omitempty"`
	Domains   []string `json:"domains,omitempty"`
	Host      string   `json:"host,omitempty"`
	// ExpiresAt は Once の許可が新規接続を止める時刻 (RFC3339)。
	ExpiresAt string `json:"expires_at,omitempty"`
	// Question は Status が question のときの承認者の問い。
	Question string `json:"question,omitempty"`
	// Auto は確認なしで通ったとき true。
	Auto bool `json:"auto,omitempty"`
}

// Request は承認待ちの申請。
type Request struct {
	ID      int
	Domains []string
	Reason  string
	Created time.Time

	done    chan struct{}
	result  Result
	claimed bool // 決着させる権利を誰かが取った (m.mu で保護)
}

// Relaxation は特定ホストに対する通信の緩和内容。
type Relaxation struct {
	Host      string   `json:"host"`
	Headers   []string `json:"headers,omitempty"`
	Methods   []string `json:"methods,omitempty"`
	AllowBody bool     `json:"allow_body,omitempty"`
}

// RelaxRequest は承認待ちの動的緩和申請。
type RelaxRequest struct {
	ID         int
	Relaxation Relaxation
	Reason     string
	Created    time.Time

	done    chan struct{}
	result  Result
	claimed bool
}

// Decision は承認者の判断。
type Decision struct {
	Status   Status // Approved / Denied / Question
	Kind     Kind   // Approved のとき
	Question string // Question のとき
}

// Applier は許可の一覧を egress とプロキシに反映する (netns.Launcher)。
type Applier interface {
	SetGrants([]netns.Grant) error
	SetRelaxations(map[string]headerpolicy.HostRule) error
}

// Option は Manager の構築時オプション。
type Option func(*Manager)

// WithTimeouts は承認待ちタイムアウトと再申請禁止期間を指定する。
// 設定可能範囲外の値は採用せず、既定値または以前に指定された値を残す。
func WithTimeouts(decisionTimeout, denyCooldown time.Duration) Option {
	return func(m *Manager) {
		if decisionTimeout >= MinDecisionTimeout && decisionTimeout <= MaxDecisionTimeout {
			m.decisionTimeout = decisionTimeout
		}
		if denyCooldown >= MinDenyCooldown && denyCooldown <= MaxDenyCooldown {
			m.denyCooldown = denyCooldown
		}
	}
}

// Manager は申請・許可の状態を持つ。
type Manager struct {
	apply      Applier
	alwaysPath string
	now        func() time.Time

	decisionTimeout time.Duration
	denyCooldown    time.Duration

	mu      sync.Mutex
	nextID  int
	grants  map[string]int64 // パターン -> 期限 (unix 秒、0 は期限なし)
	session map[string]bool  // このセッションでは確認しない
	always  map[string]bool  // 以後確認しない
	pending []*Request
	byID    map[int]*Request
	settled []int                // 決着した順の申請 ID (古いものから忘れる)
	denied  map[string]time.Time // 拒否されたドメイン -> 再申請できるようになる時刻

	relaxations      map[string]headerpolicy.HostRule // host -> HostRule
	relaxExpirations map[string]int64                 // host -> unix 秒
	relaxSession     map[string]headerpolicy.HostRule // host -> このセッションで承認済みのスコープ
	relaxPending     []*RelaxRequest
	relaxByID        map[int]*RelaxRequest

	// Notify には新しい申請が来るたびに通知が入る (UI 用)。
	Notify chan struct{}
	// Log は確認なしで通した申請や放棄などを UI に伝える (nil なら捨てる)。
	Log func(string)
}

func (m *Manager) logf(format string, a ...any) {
	if m.Log != nil {
		m.Log(fmt.Sprintf(format, a...))
	}
}

// Settled は決着済みの申請の結果を返す。
func (m *Manager) Settled(id int) (Result, bool) {
	m.mu.Lock()
	r, ok := m.byID[id]
	m.mu.Unlock()
	if !ok {
		return Result{}, false
	}
	select {
	case <-r.done:
		return r.result, true
	default:
		return Result{}, false
	}
}

// SettledRelaxation は決着済みの動的緩和申請の結果を返す。
func (m *Manager) SettledRelaxation(id int) (Result, bool) {
	m.mu.Lock()
	r, ok := m.relaxByID[id]
	m.mu.Unlock()
	if !ok {
		return Result{}, false
	}
	select {
	case <-r.done:
		return r.result, true
	default:
		return Result{}, false
	}
}

// DecisionTimeout は承認待ちタイムアウトの解決値。
func (m *Manager) DecisionTimeout() time.Duration { return m.decisionTimeout }

// DenyCooldown は拒否・タイムアウト後の再申請禁止期間の解決値。
func (m *Manager) DenyCooldown() time.Duration { return m.denyCooldown }

// NewManager は Manager を作る。alwaysPath は「以後確認しない」の保存先。
func NewManager(apply Applier, alwaysPath string, opts ...Option) (*Manager, error) {
	m := &Manager{
		apply: apply, alwaysPath: alwaysPath, now: time.Now,
		decisionTimeout: DecisionTimeout, denyCooldown: DenyCooldown,
		grants: map[string]int64{}, session: map[string]bool{}, always: map[string]bool{},
		byID: map[int]*Request{}, denied: map[string]time.Time{}, Notify: make(chan struct{}, 1),
		relaxations:      map[string]headerpolicy.HostRule{},
		relaxExpirations: map[string]int64{},
		relaxSession:     map[string]headerpolicy.HostRule{},
		relaxByID:        map[int]*RelaxRequest{},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	b, err := os.ReadFile(alwaysPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		var list []string
		if err := json.Unmarshal(b, &list); err != nil {
			return nil, fmt.Errorf("%s: %w", alwaysPath, err)
		}
		for _, d := range list {
			m.always[d] = true
		}
	}
	return m, nil
}

var domainRe = regexp.MustCompile(`^(\*\.)?([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,62}$`)

// NormalizeDomains は申請されたドメインを検証・正規化する。
func NormalizeDomains(in []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, d := range in {
		d = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(d), "."))
		if !domainRe.MatchString(d) {
			return nil, fmt.Errorf("ドメインとして不正: %q (例: pypi.org, *.githubusercontent.com)", d)
		}
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("ドメインが空")
	}
	sort.Strings(out)
	return out, nil
}

// Preallow は最初から許可しておくドメインを登録する (このセッションでは確認しない扱い)。
func (m *Manager) Preallow(domains []string) error {
	if len(domains) == 0 {
		return nil
	}
	domains, err := NormalizeDomains(domains)
	if err != nil {
		return err
	}
	m.mu.Lock()
	for _, d := range domains {
		m.session[d] = true
	}
	m.mu.Unlock()
	return m.grant(domains, 0)
}

// Submit は申請を受け付ける。確認不要なら即座に許可し、そうでなければ承認待ちに積む。
func (m *Manager) Submit(domains []string, reason string) (*Request, error) {
	domains, err := NormalizeDomains(domains)
	if err != nil {
		return nil, err
	}
	if len(domains) > MaxDomains {
		return nil, fmt.Errorf("1 回に申請できるドメインは %d 個まで", MaxDomains)
	}
	if strings.TrimSpace(reason) == "" {
		return nil, fmt.Errorf("理由 (reason) が必要")
	}
	if utf8.RuneCountInString(reason) > MaxReasonRunes {
		return nil, fmt.Errorf("理由は %d 文字まで", MaxReasonRunes)
	}
	m.mu.Lock()
	// 承認待ちは 1 件まで。答えが出る前に次を投げて承認者を埋め尽くせないようにする
	if len(m.pending) > 0 {
		id := m.pending[0].ID
		m.mu.Unlock()
		return nil, fmt.Errorf("前の申請 #%d がまだ決まっていない。wait_network_access で結果を待ってから申請する", id)
	}
	now := m.now()
	for _, d := range domains {
		if until, ok := m.denied[d]; ok && now.Before(until) {
			m.mu.Unlock()
			return nil, fmt.Errorf("%s は拒否された (または承認者が応答しなかった) ので、しばらく再申請できない", d)
		}
	}
	m.nextID++
	r := &Request{ID: m.nextID, Domains: domains, Reason: reason, Created: m.now(), done: make(chan struct{})}
	m.byID[r.ID] = r
	trusted := true
	for _, d := range domains {
		if !m.session[d] && !m.always[d] {
			trusted = false
		}
	}
	if trusted {
		r.claimed = true
		m.mu.Unlock()
		if err := m.grant(domains, 0); err != nil {
			m.finish(r, Result{Status: Denied})
			return nil, err
		}
		m.finish(r, Result{Status: Approved, Kind: Session, Auto: true})
		m.logf("確認済みのため自動で許可: %s (%s)", strings.Join(domains, ", "), reason)
		return r, nil
	}
	m.pending = append(m.pending, r)
	m.mu.Unlock()
	select {
	case m.Notify <- struct{}{}:
	default:
	}
	return r, nil
}

// Wait は申請の結果を最大 d だけ待つ。決まらなければ Pending を返す。
// 申請から設定された承認待ちタイムアウトを過ぎたら時間切れとして拒否する。
func (m *Manager) Wait(ctx context.Context, id int, d time.Duration) (Result, error) {
	m.mu.Lock()
	r, ok := m.byID[id]
	m.mu.Unlock()
	if !ok {
		return Result{}, fmt.Errorf("申請 %d は無い", id)
	}
	deadline := r.Created.Add(m.decisionTimeout)
	wait := min(d, time.Until(deadline))
	if wait < 0 {
		wait = 0
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-r.done:
	case <-ctx.Done():
		return Result{}, ctx.Err()
	case <-t.C:
		if m.now().Before(deadline) {
			return Result{RequestID: id, Status: Pending, Domains: r.Domains}, nil
		}
		if m.claim(r) {
			m.finish(r, Result{Status: TimedOut})
		}
		<-r.done
	}
	return r.result, nil
}

// Pending は承認待ちの申請を古い順に返す。
func (m *Manager) Pending() []*Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*Request(nil), m.pending...)
}

// Decide は承認者の判断を申請に適用する。
func (m *Manager) Decide(id int, d Decision) error {
	m.mu.Lock()
	r, ok := m.byID[id]
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("申請 %d は無い", id)
	}
	switch d.Status {
	case Approved:
		if d.Kind != Once && d.Kind != Session && d.Kind != Always {
			return fmt.Errorf("不明な承認の種類: %q", d.Kind)
		}
	case Denied, Question:
	default:
		return fmt.Errorf("不明な判断: %q", d.Status)
	}
	// 時間切れなどで決着済み (または決着中) の申請には何も反映しない
	if !m.claim(r) {
		return fmt.Errorf("申請 %d は既に決着している", id)
	}
	switch d.Status {
	case Approved:
		res, err := m.approve(r, d.Kind)
		if err != nil {
			// 反映に失敗したら拒否として決着させ、エージェントを待たせ続けない
			m.finish(r, Result{Status: Denied})
			return err
		}
		m.finish(r, res)
	case Denied:
		m.finish(r, Result{Status: Denied})
	case Question:
		m.finish(r, Result{Status: Question, Question: d.Question})
	}
	return nil
}

// Timeout は申請を時間切れとして決着させる。hub の再起動などで承認経路が
// 失われたとき、エージェントを待たせ続けないために使う。既に決着済みなら
// エラーを返す。
func (m *Manager) Timeout(id int) error {
	m.mu.Lock()
	r, ok := m.byID[id]
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("申請 %d は無い", id)
	}
	if !m.claim(r) {
		return fmt.Errorf("申請 %d は既に決着している", id)
	}
	m.finish(r, Result{RequestID: id, Status: TimedOut})
	return nil
}

func (m *Manager) approve(r *Request, kind Kind) (Result, error) {
	var expires int64
	switch kind {
	case Once:
		expires = m.now().Add(OnceTTL).Unix()
	case Session:
		m.mu.Lock()
		for _, dom := range r.Domains {
			m.session[dom] = true
		}
		m.mu.Unlock()
	case Always:
		if err := m.addAlways(r.Domains); err != nil {
			return Result{}, err
		}
	}
	if err := m.grant(r.Domains, expires); err != nil {
		return Result{}, err
	}
	res := Result{Status: Approved, Kind: kind}
	if expires != 0 {
		res.ExpiresAt = time.Unix(expires, 0).Format(time.RFC3339)
	}
	return res, nil
}

// Release はエージェントが用済みのドメインの許可を放棄する。新規接続だけを止める。
func (m *Manager) Release(domains []string) ([]string, error) {
	domains, err := NormalizeDomains(domains)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	var released []string
	for _, d := range domains {
		if _, ok := m.grants[d]; ok {
			delete(m.grants, d)
			released = append(released, d)
		}
	}
	m.mu.Unlock()
	if len(released) > 0 {
		m.logf("エージェントが放棄: %s", strings.Join(released, ", "))
	}
	return released, m.sync()
}

// Revoke は host 側が一時的に開けた許可を取り消す。Release と違い、
// このセッションでは確認しない扱い (session) も外すので、以後は通常の
// 申請・承認に戻る (Preallow で開けたものを用済みで閉じる用)。
func (m *Manager) Revoke(domains []string) ([]string, error) {
	domains, err := NormalizeDomains(domains)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	var revoked []string
	for _, d := range domains {
		if _, ok := m.grants[d]; ok {
			delete(m.grants, d)
			revoked = append(revoked, d)
		}
		delete(m.session, d)
	}
	m.mu.Unlock()
	if len(revoked) > 0 {
		m.logf("許可を取り消し: %s", strings.Join(revoked, ", "))
	}
	return revoked, m.sync()
}

// Grants は有効な許可を返す (パターン -> 期限。0 は期限なし)。
func (m *Manager) Grants() map[string]int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now().Unix()
	out := map[string]int64{}
	for d, exp := range m.grants {
		if exp == 0 || now < exp {
			out[d] = exp
		}
	}
	return out
}

func (m *Manager) grant(domains []string, expires int64) error {
	m.mu.Lock()
	for _, d := range domains {
		cur, ok := m.grants[d]
		// 期限なし、またはより長い許可を短い許可で上書きしない
		if ok && (cur == 0 || (expires != 0 && cur >= expires)) {
			continue
		}
		m.grants[d] = expires
	}
	m.mu.Unlock()
	return m.sync()
}

func (m *Manager) sync() error {
	m.mu.Lock()
	now := m.now().Unix()
	gs := make([]netns.Grant, 0, len(m.grants))
	for d, exp := range m.grants {
		if exp != 0 && now >= exp {
			delete(m.grants, d)
			continue
		}
		gs = append(gs, netns.Grant{Pattern: d, Expires: exp})
	}
	m.mu.Unlock()
	sort.Slice(gs, func(i, j int) bool { return gs[i].Pattern < gs[j].Pattern })
	return m.apply.SetGrants(gs)
}

func (m *Manager) addAlways(domains []string) error {
	m.mu.Lock()
	for _, d := range domains {
		m.always[d] = true
	}
	list := make([]string, 0, len(m.always))
	for d := range m.always {
		list = append(list, d)
	}
	m.mu.Unlock()
	sort.Strings(list)
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.alwaysPath), 0o755); err != nil {
		return err
	}
	tmp := m.alwaysPath + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.alwaysPath)
}

// claim は申請を決着させる権利を取る。既に誰かが取っていれば false。
func (m *Manager) claim(r *Request) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.claimed {
		return false
	}
	r.claimed = true
	return true
}

// finish は申請を決着させる。呼ぶ前に claim で権利を取っておくこと。
func (m *Manager) finish(r *Request, res Result) {
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-r.done:
		return // 既に決着済み
	default:
	}
	res.RequestID = r.ID
	res.Domains = r.Domains
	r.result = res
	close(r.done)
	if res.Status == Denied || res.Status == TimedOut {
		now := m.now()
		// 再申請できるようになったものは消す (長い run で溜め続けない)
		for d, until := range m.denied {
			if !now.Before(until) {
				delete(m.denied, d)
			}
		}
		until := now.Add(m.denyCooldown)
		for _, d := range r.Domains {
			m.denied[d] = until
		}
	}
	m.settled = append(m.settled, r.ID)
	if len(m.settled) > keepSettled {
		delete(m.byID, m.settled[0])
		m.settled = m.settled[1:]
	}
	for i, p := range m.pending {
		if p == r {
			m.pending = append(m.pending[:i], m.pending[i+1:]...)
			break
		}
	}
}

// AlwaysPath は「以後確認しない」の保存先。
func AlwaysPath() string { return filepath.Join(paths.DataDir(), "always-allow.json") }

// LoadAlways は「以後確認しない」ドメインの一覧を読む。
func LoadAlways(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []string
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	sort.Strings(list)
	return list, nil
}

// RemoveAlways は「以後確認しない」からドメインを外す。動いている run には効かない。
func RemoveAlways(path string, domains []string) ([]string, error) {
	list, err := LoadAlways(path)
	if err != nil {
		return nil, err
	}
	var kept, removed []string
	for _, d := range list {
		if slices.Contains(domains, d) {
			removed = append(removed, d)
		} else {
			kept = append(kept, d)
		}
	}
	if len(removed) == 0 {
		return nil, nil
	}
	b, err := json.MarshalIndent(nonNilStrings(kept), "", "  ")
	if err != nil {
		return nil, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return nil, err
	}
	return removed, os.Rename(tmp, path)
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// SubmitRelaxation は宛先ごとのヘッダ・メソッド・ボディ緩和を申請する。
func (m *Manager) SubmitRelaxation(rel Relaxation, reason string) (*RelaxRequest, error) {
	rel.Host = strings.TrimSpace(rel.Host)
	if rel.Host == "" {
		return nil, errors.New("ホスト名が指定されていません")
	}
	normalized, err := NormalizeDomains([]string{rel.Host})
	if err != nil {
		return nil, fmt.Errorf("ホスト名が不正です: %w", err)
	}
	rel.Host = normalized[0]

	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, errors.New("申請の理由が必要です")
	}
	if utf8.RuneCountInString(reason) > MaxReasonRunes {
		return nil, fmt.Errorf("申請の理由は %d 文字以内にしてください", MaxReasonRunes)
	}

	m.mu.Lock()
	m.nextID++
	id := m.nextID
	r := &RelaxRequest{
		ID:         id,
		Relaxation: rel,
		Reason:     reason,
		Created:    m.now(),
		done:       make(chan struct{}),
	}
	m.relaxByID[id] = r

	// このセッションで承認済みのスコープに収まる申請だけ確認なしで通す。ホスト名だけで
	// 通すと、人間が承認したスコープを超えた緩和 (ヘッダ追加・メソッド・本文) が
	// 無審査で通ってしまう。記憶が無いホスト (ok=false) は必ず確認する。
	if rule, ok := m.relaxSession[rel.Host]; ok && coveredByRule(rule, rel) {
		r.claimed = true
		m.mu.Unlock()
		res, err := m.approveRelaxation(r, Session, true)
		if err != nil {
			m.settleRelaxation(r, Result{RequestID: id, Host: rel.Host, Status: Denied})
			return nil, err
		}
		m.settleRelaxation(r, res)
		return r, nil
	}

	m.relaxPending = append(m.relaxPending, r)
	m.mu.Unlock()

	select {
	case m.Notify <- struct{}{}:
	default:
	}

	time.AfterFunc(m.decisionTimeout, func() {
		m.mu.Lock()
		if r.claimed {
			m.mu.Unlock()
			return
		}
		r.claimed = true
		m.removeRelaxPendingLocked(r.ID)
		m.mu.Unlock()
		m.settleRelaxation(r, Result{
			RequestID: r.ID,
			Host:      rel.Host,
			Status:    TimedOut,
		})
	})

	return r, nil
}

func (m *Manager) removeRelaxPendingLocked(id int) {
	for i, p := range m.relaxPending {
		if p.ID == id {
			m.relaxPending = append(m.relaxPending[:i], m.relaxPending[i+1:]...)
			return
		}
	}
}

func (m *Manager) settleRelaxation(r *RelaxRequest, res Result) {
	m.mu.Lock()
	r.result = res
	close(r.done)
	m.mu.Unlock()
	select {
	case m.Notify <- struct{}{}:
	default:
	}
}

// DecideRelaxation は承認コンソールからの判断を反映する。
func (m *Manager) DecideRelaxation(id int, d Decision) error {
	// 決着させられない入力は、claim する前に弾く (claim 後だと申請が宙に浮く)。
	switch d.Status {
	case Approved:
		if d.Kind != Once && d.Kind != Session && d.Kind != Always {
			return fmt.Errorf("不正な許可種別: %q", d.Kind)
		}
	case Denied, Question:
	default:
		return fmt.Errorf("不正な判断ステータス: %s", d.Status)
	}

	m.mu.Lock()
	r, ok := m.relaxByID[id]
	if !ok {
		m.mu.Unlock()
		return errors.New("申請が見つかりません")
	}
	if r.claimed {
		m.mu.Unlock()
		return errors.New("既に決着済みの申請です")
	}
	r.claimed = true
	m.removeRelaxPendingLocked(id)
	m.mu.Unlock()

	switch d.Status {
	case Approved:
		res, err := m.approveRelaxation(r, d.Kind, false)
		if err != nil {
			// 反映に失敗しても、待っているエージェントを止めないよう決着させる。
			m.settleRelaxation(r, Result{RequestID: id, Host: r.Relaxation.Host, Status: Denied})
			return err
		}
		m.settleRelaxation(r, res)
	case Denied:
		m.settleRelaxation(r, Result{RequestID: id, Host: r.Relaxation.Host, Status: Denied})
	case Question:
		m.settleRelaxation(r, Result{RequestID: id, Host: r.Relaxation.Host, Status: Question, Question: d.Question})
	}
	return nil
}

// TimeoutRelaxation は動的緩和申請を時間切れとして決着させる。
func (m *Manager) TimeoutRelaxation(id int) error {
	m.mu.Lock()
	r, ok := m.relaxByID[id]
	if !ok {
		m.mu.Unlock()
		return errors.New("申請が見つかりません")
	}
	if r.claimed {
		m.mu.Unlock()
		return errors.New("既に決着済みの申請です")
	}
	r.claimed = true
	m.removeRelaxPendingLocked(id)
	m.mu.Unlock()
	m.settleRelaxation(r, Result{
		RequestID: id,
		Host:      r.Relaxation.Host,
		Status:    TimedOut,
	})
	return nil
}

func (m *Manager) approveRelaxation(r *RelaxRequest, kind Kind, auto bool) (Result, error) {
	var expires int64
	host := r.Relaxation.Host
	rule := headerpolicy.HostRule{
		Allow:            r.Relaxation.Headers,
		AllowedMethods:   r.Relaxation.Methods,
		AllowRequestBody: r.Relaxation.AllowBody,
	}

	m.mu.Lock()
	switch kind {
	case Once:
		expires = m.now().Add(OnceTTL).Unix()
		m.relaxations[host] = rule
	default: // Session / Always
		// 承認済みスコープは広げる方向にだけ足す (狭い申請で既存の緩和を失わせない)。
		m.relaxSession[host] = mergeRule(m.relaxSession[host], rule)
		m.relaxations[host] = mergeRule(m.relaxations[host], rule)
	}
	if expires != 0 {
		m.relaxExpirations[host] = expires
	} else {
		delete(m.relaxExpirations, host)
	}
	m.mu.Unlock()

	if err := m.syncRelaxations(); err != nil {
		return Result{}, err
	}

	res := Result{
		RequestID: r.ID,
		Status:    Approved,
		Kind:      kind,
		Host:      host,
		Auto:      auto,
	}
	if expires != 0 {
		res.ExpiresAt = time.Unix(expires, 0).Format(time.RFC3339)
	}
	return res, nil
}

// coveredByRule は rel の要求が承認済みスコープ rule に収まるかを返す。無審査で
// 通してよいのは、この部分集合のときだけ。
func coveredByRule(rule headerpolicy.HostRule, rel Relaxation) bool {
	for _, h := range rel.Headers {
		if !allowListCovers(rule.Allow, h) {
			return false
		}
	}
	for _, m := range rel.Methods {
		if !methodListCovers(rule.AllowedMethods, m) {
			return false
		}
	}
	if rel.AllowBody && !rule.AllowRequestBody {
		return false
	}
	return true
}

// allowListCovers は許可リストが name を含むか (末尾 "*" は前方一致) を返す。
func allowListCovers(allow []string, name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, a := range allow {
		a = strings.ToLower(strings.TrimSpace(a))
		if prefix, ok := strings.CutSuffix(a, "*"); ok {
			if name != "" && strings.HasPrefix(name, prefix) {
				return true
			}
			continue
		}
		if a == name {
			return true
		}
	}
	return false
}

func methodListCovers(methods []string, m string) bool {
	m = strings.ToUpper(strings.TrimSpace(m))
	for _, x := range methods {
		if strings.ToUpper(strings.TrimSpace(x)) == m {
			return true
		}
	}
	return false
}

// mergeRule は 2 つの緩和規則を足し合わせる (和集合。広げる方向にだけ働く)。
func mergeRule(a, b headerpolicy.HostRule) headerpolicy.HostRule {
	out := headerpolicy.HostRule{
		Allow:            append([]string(nil), a.Allow...),
		AllowedMethods:   append([]string(nil), a.AllowedMethods...),
		AllowRequestBody: a.AllowRequestBody || b.AllowRequestBody,
	}
	for _, h := range b.Allow {
		if !allowListCovers(a.Allow, h) {
			out.Allow = append(out.Allow, h)
		}
	}
	for _, m := range b.AllowedMethods {
		if !methodListCovers(a.AllowedMethods, m) {
			out.AllowedMethods = append(out.AllowedMethods, m)
		}
	}
	return out
}

func (m *Manager) syncRelaxations() error {
	m.mu.Lock()
	now := m.now().Unix()
	active := make(map[string]headerpolicy.HostRule)
	for host, rule := range m.relaxations {
		exp, hasExp := m.relaxExpirations[host]
		if hasExp && exp != 0 && now >= exp {
			delete(m.relaxations, host)
			delete(m.relaxExpirations, host)
			continue
		}
		active[host] = rule
	}
	m.mu.Unlock()

	if m.apply != nil {
		return m.apply.SetRelaxations(active)
	}
	return nil
}

// PruneRelaxations は期限切れの動的緩和を失効させ、プロキシへ反映する。子側の
// HostRule には期限が無く、子は期限を知らないので、親が定期的に呼んで反映する。
// 何も失効していなければ送信しない (毎分の無駄な往復を避ける)。
func (m *Manager) PruneRelaxations() {
	m.mu.Lock()
	now := m.now().Unix()
	changed := false
	for host, exp := range m.relaxExpirations {
		if exp != 0 && now >= exp {
			delete(m.relaxExpirations, host)
			delete(m.relaxations, host)
			changed = true
		}
	}
	m.mu.Unlock()
	if !changed {
		return
	}
	if err := m.syncRelaxations(); err != nil {
		m.logf("動的緩和の失効を反映できない: %v", err)
	}
}

// WaitRelaxation は申請の決着を timeout まで待つ。
func (m *Manager) WaitRelaxation(ctx context.Context, id int, timeout time.Duration) (Result, error) {
	m.mu.Lock()
	r, ok := m.relaxByID[id]
	m.mu.Unlock()
	if !ok {
		return Result{}, errors.New("申請が見つかりません")
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-r.done:
		return r.result, nil
	case <-ctx.Done():
		return Result{}, ctx.Err()
	case <-timer.C:
		return Result{RequestID: id, Status: Pending, Host: r.Relaxation.Host}, nil
	}
}

// ReleaseRelaxation は指定ホストの動的緩和を破棄する。
func (m *Manager) ReleaseRelaxation(host string) error {
	host = strings.TrimSpace(host)
	normalized, err := NormalizeDomains([]string{host})
	if err == nil && len(normalized) > 0 {
		host = normalized[0]
	}

	m.mu.Lock()
	delete(m.relaxations, host)
	delete(m.relaxExpirations, host)
	m.mu.Unlock()

	m.logf("エージェントが動的緩和を放棄: %s", host)
	return m.syncRelaxations()
}

// Relaxations は現在有効な動的緩和一覧を返す。
func (m *Manager) Relaxations() map[string]headerpolicy.HostRule {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now().Unix()
	out := make(map[string]headerpolicy.HostRule)
	for host, rule := range m.relaxations {
		exp, ok := m.relaxExpirations[host]
		if !ok || exp == 0 || now < exp {
			out[host] = rule
		}
	}
	return out
}

// PendingRelaxations は承認待ちの動的緩和申請を返す。
func (m *Manager) PendingRelaxations() []*RelaxRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*RelaxRequest(nil), m.relaxPending...)
}
