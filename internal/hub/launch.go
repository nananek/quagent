package hub

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nananek/quagent/internal/image"
)

// リモートリポジトリから run を起動する API。
//
// スポーンの実処理は CLI (`quagent run --remote-repo`) にあり、hub は同じ
// 実行ファイルを子プロセスとして起動するだけにする。hub 側では入口で URL と
// 許可ホストを最小限だけ検証し、残りは子プロセスの既存検証に任せる。

const (
	// LaunchIDEnv は hub が起動した run へ launch ID を伝える環境変数。
	LaunchIDEnv = "QUAGENT_LAUNCH_ID"

	maxLaunchBodyBytes = 64 << 10
	maxLaunchURLs      = 8
	maxLaunchURLRunes  = 2048
	maxLaunchAgentLen  = 64
	// maxPendingLaunches は登録待ちのまま同時に起動できる上限。
	maxPendingLaunches = 4
	// maxLaunchAliases は launch ID -> セッション ID の別名を保持する上限。
	maxLaunchAliases = 256

	launchIDPrefix = "launch-"
	launchIDBytes  = 16
)

// launchState は 1 件の launch の状態。登録済みかどうかを、子プロセスの
// 終了時の失敗化と競合しないように管理する。
type launchState struct {
	sessionID  string
	registered bool
	// imagePath はこの launch が使うベースイメージ。イメージ管理画面の
	// 使用中表示と削除ガードに使う (起動時点の最新を記録する)。
	imagePath string
}

type launchAlias struct {
	sessionID string
	at        time.Time
}

// launchTracker は起動中の launch と、起動ログをセッション ID へ移した
// 別名 (launch ID -> セッション ID) を持つ。
type launchTracker struct {
	mu      sync.Mutex
	states  map[string]*launchState
	aliases map[string]launchAlias
}

func newLaunchTracker() *launchTracker {
	return &launchTracker{
		states:  map[string]*launchState{},
		aliases: map[string]launchAlias{},
	}
}

// setAliasLocked は別名を記録する。上限を超えるときは最も古い別名を捨てる。
func (t *launchTracker) setAliasLocked(launchID, sessionID string) {
	if t.aliases == nil {
		t.aliases = map[string]launchAlias{}
	}
	if _, exists := t.aliases[launchID]; !exists && len(t.aliases) >= maxLaunchAliases {
		var oldestKey string
		var oldest time.Time
		for k, a := range t.aliases {
			if oldestKey == "" || a.at.Before(oldest) {
				oldestKey, oldest = k, a.at
			}
		}
		if oldestKey != "" {
			delete(t.aliases, oldestKey)
		}
	}
	t.aliases[launchID] = launchAlias{sessionID: sessionID, at: time.Now()}
}

// launchAlias は launch ID に紐づくセッション ID を返す。
func (s *Server) launchAlias(id string) (string, bool) {
	if s.launches == nil {
		return "", false
	}
	s.launches.mu.Lock()
	defer s.launches.mu.Unlock()
	a, ok := s.launches.aliases[id]
	if !ok {
		return "", false
	}
	return a.sessionID, true
}

// reserveLaunch は登録待ちの上限を確かめ、launch の状態を確保する。
func (s *Server) reserveLaunch(launchID string) bool {
	if s.launches == nil {
		return false
	}
	s.launches.mu.Lock()
	defer s.launches.mu.Unlock()
	pending := 0
	for _, st := range s.launches.states {
		if !st.registered {
			pending++
		}
	}
	if pending >= maxPendingLaunches {
		return false
	}
	s.launches.states[launchID] = &launchState{}
	return true
}

// noteLaunchImage は launch が使うベースイメージを記録する。その時点の最新を
// 引く (子プロセスも同じ最新を使う)。引けないときは何も記録しない。
func (s *Server) noteLaunchImage(launchID, recipe string) {
	if recipe == "" {
		recipe = image.DefaultRecipe
	}
	img, err := image.Latest(recipe)
	if err != nil {
		return
	}
	if s.launches == nil {
		return
	}
	s.launches.mu.Lock()
	defer s.launches.mu.Unlock()
	if st := s.launches.states[launchID]; st != nil {
		st.imagePath = img.Path
	}
}

// launchImageInUse は指定したイメージを、起動中または登録中の launch が使って
// いるかを返す。hub 以外の経路で起動した run のイメージは分からない。
func (s *Server) launchImageInUse(path string) bool {
	if s.launches == nil || path == "" {
		return false
	}
	s.launches.mu.Lock()
	defer s.launches.mu.Unlock()
	for _, st := range s.launches.states {
		if st.imagePath == path {
			return true
		}
	}
	return false
}

// newLaunchID は "launch-" + 乱数 16 バイトの 16 進文字列を発行する。
func newLaunchID() (string, error) {
	b := make([]byte, launchIDBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return launchIDPrefix + hex.EncodeToString(b), nil
}

// launchRequest は POST /api/launch の入力。CLI の quagent run にある
// リモート起動で意味のある選択肢を、Web からも指定できるようにする。
// 0 や空は「CLI の既定」を表す。
type launchRequest struct {
	URLs          []string `json:"urls"`
	Agent         string   `json:"agent"`
	Remote        bool     `json:"remote"`
	Branch        string   `json:"branch"`
	Image         string   `json:"image"`
	CPUs          int      `json:"cpus"`
	MemMiB        int      `json:"mem_mib"`
	Tools         string   `json:"tools"`
	WithTools     []string `json:"with_tools"`
	WithoutTools  []string `json:"without_tools"`
	Allow         []string `json:"allow"`
	LocalHead     bool     `json:"local_head"`
	NestedVirt    bool     `json:"nested_virt"`
	PRApprovalOff bool     `json:"pr_approval_off"`
}

// launchOptions は検証済みの起動選択肢。子プロセス起動関数へ渡す。
type launchOptions struct {
	URLs          []string
	Agent         string
	Remote        bool
	Branch        string
	Image         string
	CPUs          int
	MemMiB        int
	Tools         string
	WithTools     []string
	WithoutTools  []string
	Allow         []string
	LocalHead     bool
	NestedVirt    bool
	PRApprovalOff bool
}

// validLaunchTools は tools の値 (空 / all / none / カンマ区切りの名前) を確かめる。
func validLaunchTools(v string) bool {
	if v == "" || v == "all" || v == "none" {
		return true
	}
	for _, name := range strings.Split(v, ",") {
		if !validLaunchAgent(strings.TrimSpace(name)) {
			return false
		}
	}
	return true
}

// validLaunchBranch は branch の形を確かめる。git の ref として通る形の
// うち、危険なもの (パス遡行や、ハイフン始まりで選択肢と見紛う形) を落とす。
// CLI 側の validateBranchName と同じ規則。
func validLaunchBranch(s string) bool {
	if s == "" || len(s) > 255 {
		return false
	}
	if strings.HasPrefix(s, "-") || strings.HasPrefix(s, ".") || strings.HasPrefix(s, "/") ||
		strings.HasSuffix(s, "/") || strings.HasSuffix(s, ".lock") ||
		strings.Contains(s, "..") || strings.Contains(s, "//") || strings.Contains(s, "@{") {
		return false
	}
	for _, r := range s {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '-' || r == '_' || r == '.' || r == '/'
		if !ok {
			return false
		}
	}
	return true
}

// validLaunchDomain は allow のドメイン 1 件を確かめる。
func validLaunchDomain(v string) bool {
	if v == "" || len(v) > 253 || strings.ContainsAny(v, " /\\:?#@[]!") {
		return false
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '*') {
			return false
		}
	}
	return true
}

type launchResponse struct {
	ID         string `json:"id"`
	State      string `json:"state"`
	StartupURL string `json:"startup_url"`
}

// handleLaunch はリモートリポジトリから run を起動する (POST /api/launch)。
func (s *Server) handleLaunch(w http.ResponseWriter, r *http.Request) {
	if !s.requirePost(w, r) {
		return
	}
	if !s.checkOrigin(w, r) {
		return
	}
	if !s.requireOperator(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxLaunchBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req launchRequest
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "リクエストを読めない", http.StatusBadRequest)
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		http.Error(w, "リクエストを読めない", http.StatusBadRequest)
		return
	}
	if err := validateLaunchFields(req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	rules, err := s.launchRepoRules()
	if err != nil {
		s.logf("remote_repos.allowed_hosts を解釈できない: %v", err)
		http.Error(w, "リモートリポジトリの許可ホスト設定が不正", http.StatusBadRequest)
		return
	}
	if len(rules) == 0 {
		http.Error(w, "remote_repos.allowed_hosts が空なのでリモートリポジトリを起動できない", http.StatusBadRequest)
		return
	}
	urls := make([]string, 0, len(req.URLs))
	refs := make([]remoteRepoRef, 0, len(req.URLs))
	for _, raw := range req.URLs {
		trimmed, ref, err := validateLaunchURL(raw)
		if err != nil {
			http.Error(w, fmt.Sprintf("リモート URL が不正: %s: %v", redactRemoteURL(raw), err), http.StatusBadRequest)
			return
		}
		if !remoteRepoAllowed(ref, rules) {
			http.Error(w, fmt.Sprintf("リモート URL は許可されていない: %s", redactRemoteURL(trimmed)), http.StatusBadRequest)
			return
		}
		urls = append(urls, trimmed)
		refs = append(refs, ref)
	}

	launchID, err := newLaunchID()
	if err != nil {
		http.Error(w, "launch ID を発行できない", http.StatusInternalServerError)
		return
	}
	if !s.reserveLaunch(launchID) {
		http.Error(w, "同時に起動できる件数の上限に達している", http.StatusTooManyRequests)
		return
	}
	s.BeginStartupLog(launchID, launchDisplayName(refs[0], launchID))
	s.noteLaunchImage(launchID, req.Image)
	launcher := s.cfg.LaunchProcess
	if launcher == nil {
		launcher = defaultLaunchProcess
	}
	opts := launchOptions{
		URLs: urls, Agent: req.Agent, Remote: req.Remote, Branch: req.Branch, Image: req.Image, CPUs: req.CPUs, MemMiB: req.MemMiB,
		Tools: req.Tools, WithTools: req.WithTools, WithoutTools: req.WithoutTools,
		Allow: req.Allow, LocalHead: req.LocalHead,
		NestedVirt: req.NestedVirt, PRApprovalOff: req.PRApprovalOff,
	}
	output, wait, err := launcher(launchID, opts)
	if err != nil || output == nil || wait == nil {
		if output != nil {
			_ = output.Close()
		}
		s.failLaunch(launchID, "子プロセスを起動できなかった")
		s.logf("起動に失敗した (%s)", launchID)
		http.Error(w, "子プロセスを起動できない", http.StatusBadGateway)
		return
	}
	go s.streamLaunch(launchID, output, wait)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(launchResponse{
		ID:         launchID,
		State:      StartupStateStarting,
		StartupURL: "/api/startup/" + url.PathEscape(launchID),
	})
}

// streamLaunch は子プロセスの出力を起動ログへ流し、終わったら wait を呼ぶ。
func (s *Server) streamLaunch(launchID string, output io.ReadCloser, wait func() error) {
	defer output.Close()
	_, _ = io.Copy(startupLogWriter{s: s, id: launchID}, output)
	s.finishLaunch(launchID, wait())
}

type startupLogWriter struct {
	s  *Server
	id string
}

func (w startupLogWriter) Write(p []byte) (int, error) {
	w.s.AppendStartupLog(w.id, p)
	return len(p), nil
}

// failLaunch は起動の確保を解放し、起動ログを失敗にする。
func (s *Server) failLaunch(launchID, reason string) {
	if s.launches != nil {
		s.launches.mu.Lock()
		defer s.launches.mu.Unlock()
		delete(s.launches.states, launchID)
	}
	s.FailStartupLog(launchID, reason)
}

// finishLaunch は子プロセスが終了したことを記録する。登録済みなら何もしない。
func (s *Server) finishLaunch(launchID string, waitErr error) {
	if s.launches == nil {
		return
	}
	s.launches.mu.Lock()
	defer s.launches.mu.Unlock()
	st := s.launches.states[launchID]
	registered := false
	if st != nil {
		registered = st.registered
		delete(s.launches.states, launchID)
	}
	if registered {
		return
	}
	s.FailStartupLog(launchID, launchFailureReason(waitErr))
}

// launchFailureReason は子プロセス終了時の理由を返す。子の生のエラー文字列は
// 出さず、終了コード程度に留める (詳細は起動ログ本文に任せる)。
func launchFailureReason(err error) string {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() >= 0 {
		return fmt.Sprintf("子プロセスが登録前に終了した (終了コード %d)", exitErr.ExitCode())
	}
	if err != nil {
		return "子プロセスを待てなかった"
	}
	return "子プロセスが登録前に終了した"
}

// noteLaunchRegistration は launch ID の起動ログをセッション ID のキーへ移し、
// launch ID -> セッション ID の別名を記録する。run の登録が成功したあとに呼ぶ。
// launch ID が空・不正・未知の場合は何もしない。
func (s *Server) noteLaunchRegistration(launchID, sessionID string) {
	if launchID == "" || sessionID == "" || !validStartupID(launchID) || !validStartupID(sessionID) {
		return
	}
	if s.launches == nil {
		return
	}
	s.launches.mu.Lock()
	defer s.launches.mu.Unlock()
	if launchID == sessionID {
		// ログの running への遷移は既存の FinishStartupLog(sessionID) が行う。
		// ここでは子プロセス終了時の失敗化だけを止める。
		if st := s.launches.states[launchID]; st != nil && !st.registered {
			st.registered = true
			st.sessionID = sessionID
		}
		return
	}
	s.startupMu.Lock()
	defer s.startupMu.Unlock()
	launchEntry := s.startups[launchID]
	if launchEntry == nil {
		// エントリが無ければ何もしない (古い run や未知の launch ID)。
		if st := s.launches.states[launchID]; st != nil && !st.registered {
			st.registered = true
			st.sessionID = sessionID
		}
		return
	}
	if s.startups[sessionID] != nil {
		// セッション側に既にログがある場合は既存を優先し、launch 側を消す。
		delete(s.startups, launchID)
	} else {
		launchEntry.id = sessionID
		s.startups[sessionID] = launchEntry
		delete(s.startups, launchID)
	}
	if _, exists := s.launches.aliases[launchID]; !exists {
		s.launches.setAliasLocked(launchID, sessionID)
	}
	if st := s.launches.states[launchID]; st != nil && !st.registered {
		st.registered = true
		st.sessionID = sessionID
	}
}

// defaultLaunchProcess は同じ実行ファイルを quagent run --remote-repo ... で
// 起動する。シェルを介さず exec.Command に引数を直接渡す。指定のあった
// 選択肢だけを引数へ足し、残りは CLI の既定に任せる。
func defaultLaunchProcess(launchID string, opts launchOptions) (io.ReadCloser, func() error, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	args := make([]string, 0, 2+2*len(opts.URLs)+12)
	args = append(args, "run")
	for _, u := range opts.URLs {
		args = append(args, "--remote-repo", u)
	}
	if opts.Agent != "" {
		args = append(args, "--agent", opts.Agent)
	}
	if opts.Remote {
		args = append(args, "--remote")
	}
	if opts.Branch != "" {
		args = append(args, "--branch", opts.Branch)
	}
	if opts.Image != "" {
		args = append(args, "--image", opts.Image)
	}
	if opts.CPUs > 0 {
		args = append(args, "--cpus", strconv.Itoa(opts.CPUs))
	}
	if opts.MemMiB > 0 {
		args = append(args, "--mem", strconv.Itoa(opts.MemMiB))
	}
	if opts.Tools != "" {
		args = append(args, "--tools", opts.Tools)
	}
	for _, t := range opts.WithTools {
		args = append(args, "--with-tool", t)
	}
	for _, t := range opts.WithoutTools {
		args = append(args, "--without-tool", t)
	}
	if len(opts.Allow) > 0 {
		args = append(args, "--allow", strings.Join(opts.Allow, " "))
	}
	if opts.LocalHead {
		args = append(args, "--local-head")
	}
	if opts.NestedVirt {
		args = append(args, "--nested-virt")
	}
	if opts.PRApprovalOff {
		args = append(args, "--pr-approval=false")
	}
	args = append(args, "--hub")
	cmd := exec.Command(exe, args...)
	cmd.Env = envWithLaunchID(os.Environ(), launchID)
	// hub が終了しても子が巻き添えで死なないよう、新しいセッションにする。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, nil, err
	}
	// 親側の書き込み口を閉じておき、子が終わった時点でリーダーが EOF を読める
	// ようにする。閉じたままにすると io.Copy が終わらず wait を呼べない。
	_ = pw.Close()
	wait := func() error {
		// 念のため書き側を閉じてから待つ (ゾンビを残さない)。
		_ = pw.Close()
		return cmd.Wait()
	}
	return pr, wait, nil
}

// envWithLaunchID は既存の同名環境変数を除き、launch ID を追加した環境を作る。
func envWithLaunchID(env []string, launchID string) []string {
	prefix := LaunchIDEnv + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, prefix+launchID)
}

// validLaunchAgent は agent の値を安全な名前 (英数字と . _ -) に限る。
// 空は呼び出し側で「指定なし」として扱う。
func validLaunchAgent(s string) bool {
	if s == "" || len(s) > maxLaunchAgentLen {
		return false
	}
	for i, r := range s {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '-' || r == '_' || r == '.'
		if !ok {
			return false
		}
		if i == 0 && (r == '-' || r == '.') {
			return false
		}
	}
	return true
}

// validateLaunchURL はリクエストの URL を最小限検証し、正規化した URL と
// 照合用の参照を返す。
func validateLaunchURL(raw string) (string, remoteRepoRef, error) {
	if len(raw) > maxLaunchURLRunes {
		return "", remoteRepoRef{}, errors.New("URL が長すぎる")
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", remoteRepoRef{}, errors.New("URL に制御文字がある")
		}
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", remoteRepoRef{}, errors.New("URL が空")
	}
	if len(s) > maxLaunchURLRunes {
		return "", remoteRepoRef{}, errors.New("URL が長すぎる")
	}
	if strings.HasPrefix(s, "-") {
		return "", remoteRepoRef{}, errors.New("URL が - で始まっている")
	}
	ref, err := parseRemoteRepoURL(s)
	if err != nil {
		return "", remoteRepoRef{}, err
	}
	return s, ref, nil
}

// launchRepoRules は設定の allowed_hosts を照合用に正規化する。
func (s *Server) launchRepoRules() ([]remoteRepoRule, error) {
	pol := s.cfg.RemoteRepos
	if pol == nil || len(pol.AllowedHosts) == 0 {
		return nil, nil
	}
	rules := make([]remoteRepoRule, 0, len(pol.AllowedHosts))
	for _, entry := range pol.AllowedHosts {
		r, err := parseRemoteRepoRule(entry)
		if err != nil {
			return nil, fmt.Errorf("%s を解釈できない: %w", redactRemoteURL(entry), err)
		}
		rules = append(rules, r)
	}
	return rules, nil
}

// launchDisplayName は起動ログ画面に出す名前を URL から作る。資格情報を含まない
// よう、正規化済みのパスだけを使う。
func launchDisplayName(ref remoteRepoRef, fallback string) string {
	var name string
	if ref.scheme == "file" {
		name = strings.TrimSuffix(filepath.Base(ref.filePath), ".git")
	} else {
		name = path.Base(ref.path)
	}
	if name == "" || name == "." || name == "/" || name == string(filepath.Separator) {
		return fallback
	}
	return name
}

// redactRemoteURL はエラーやログに出す URL から資格情報を除く。URL の
// userinfo と ssh の user:pass@ を落とし、query / fragment も落とす。
func redactRemoteURL(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.Contains(s, "://") {
		s = stripURLCredentials(s)
	} else if at := strings.Index(s, "@"); at > 0 && strings.Contains(s[:at], ":") {
		s = s[at+1:]
	}
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	return s
}

// stripURLCredentials は URL の authority にある userinfo を落とす。パスに
// @ を含む URL で LastIndex を使わないよう、authority (最初の / まで) だけを見る。
func stripURLCredentials(s string) string {
	i := strings.Index(s, "://")
	if i < 0 {
		return s
	}
	rest := s[i+3:]
	slash := strings.Index(rest, "/")
	authority := rest
	if slash >= 0 {
		authority = rest[:slash]
	}
	at := strings.LastIndex(authority, "@")
	if at < 0 {
		return s
	}
	return s[:i+3] + rest[at+1:]
}

// remoteRepoRef はリモート URL を正規化した照合キー。
type remoteRepoRef struct {
	scheme   string // https / ssh / file
	hostKey  string // host[:port] (小文字、既定ポートは除く)
	path     string // ホスト上のリポジトリパス (file のときは空)
	filePath string // file:// の正規化済み絶対パス
}

// remoteRepoRule は allowed_hosts の 1 項目を正規化したもの。
type remoteRepoRule struct {
	file string
	host string
	path string
}

// parseRemoteRepoURL は remote の URL を正規化する。https / ssh / file と、
// scp 形式 (user@host:path) に対応する。資格情報 (userinfo) 入りの URL は拒否する。
func parseRemoteRepoURL(raw string) (remoteRepoRef, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return remoteRepoRef{}, errors.New("remote の URL が空")
	}
	if strings.HasPrefix(s, "-") {
		return remoteRepoRef{}, errors.New("remote の URL が - で始まっている")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return remoteRepoRef{}, errors.New("remote の URL に制御文字がある")
		}
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return remoteRepoRef{}, errors.New("remote の URL を解釈できない")
		}
		scheme := strings.ToLower(u.Scheme)
		if u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
			return remoteRepoRef{}, errors.New("query / fragment 付きの remote には対応していない")
		}
		switch scheme {
		case "https":
			if u.User != nil {
				return remoteRepoRef{}, errors.New("remote の URL に資格情報 (userinfo) が埋め込まれている")
			}
			hostKey, err := normalizeHostPort(u.Hostname(), u.Port(), "443", false)
			if err != nil {
				return remoteRepoRef{}, err
			}
			p, err := normalizeRepoPath(u.Path)
			if err != nil {
				return remoteRepoRef{}, err
			}
			return remoteRepoRef{scheme: "https", hostKey: hostKey, path: p}, nil
		case "ssh":
			if u.User != nil {
				if _, hasPass := u.User.Password(); hasPass || strings.Contains(u.User.String(), ":") {
					return remoteRepoRef{}, errors.New("remote の URL に資格情報 (userinfo) が埋め込まれている")
				}
				if u.User.Username() == "" {
					return remoteRepoRef{}, errors.New("remote の URL のユーザー名が空")
				}
			}
			hostKey, err := normalizeHostPort(u.Hostname(), u.Port(), "22", false)
			if err != nil {
				return remoteRepoRef{}, err
			}
			p, err := normalizeRepoPath(u.Path)
			if err != nil {
				return remoteRepoRef{}, err
			}
			return remoteRepoRef{scheme: "ssh", hostKey: hostKey, path: p}, nil
		case "file":
			if u.User != nil {
				return remoteRepoRef{}, errors.New("remote の URL に資格情報 (userinfo) が埋め込まれている")
			}
			if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
				return remoteRepoRef{}, errors.New("file:// のホスト部には対応していない")
			}
			fp, err := canonicalFilePath(u.Path)
			if err != nil {
				return remoteRepoRef{}, err
			}
			return remoteRepoRef{scheme: "file", filePath: fp}, nil
		default:
			return remoteRepoRef{}, errors.New("remote の scheme には対応していない (https / ssh / file)")
		}
	}
	// scp 形式 (user@host:path)。user に : を含むものは資格情報として拒否する。
	at := strings.Index(s, "@")
	if at <= 0 {
		return remoteRepoRef{}, errors.New("remote の URL は https / ssh / file か scp 形式 (user@host:path) にする")
	}
	user := s[:at]
	if strings.Contains(user, ":") {
		return remoteRepoRef{}, errors.New("remote の URL に資格情報 (userinfo) が埋め込まれている")
	}
	if strings.ContainsAny(user, "/") {
		return remoteRepoRef{}, errors.New("remote の URL のユーザーが不正")
	}
	restAll := s[at+1:]
	colon := strings.Index(restAll, ":")
	if colon <= 0 {
		return remoteRepoRef{}, errors.New("remote の URL の形式が不正")
	}
	host, rest := restAll[:colon], restAll[colon+1:]
	if rest == "" || strings.HasPrefix(rest, ":") {
		return remoteRepoRef{}, errors.New("remote の URL の形式が不正")
	}
	host = trimHostBrackets(host)
	if strings.ContainsAny(host, "/@") {
		return remoteRepoRef{}, errors.New("remote の URL のホストが不正")
	}
	hostKey, err := normalizeHostPort(host, "", "22", false)
	if err != nil {
		return remoteRepoRef{}, err
	}
	p, err := normalizeRepoPath(rest)
	if err != nil {
		return remoteRepoRef{}, err
	}
	return remoteRepoRef{scheme: "ssh", hostKey: hostKey, path: p}, nil
}

// parseRemoteRepoRule は allowed_hosts の 1 項目を解釈する。host[:port][/path] と
// file:///path/prefix を受け付ける。任意で https:// / ssh:// の接頭辞も許す。
func parseRemoteRepoRule(entry string) (remoteRepoRule, error) {
	s := strings.TrimSpace(entry)
	if s == "" {
		return remoteRepoRule{}, errors.New("allowed_hosts に空の項目がある")
	}
	if strings.HasPrefix(s, "-") {
		return remoteRepoRule{}, errors.New("allowed_hosts の項目が - で始まっている")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return remoteRepoRule{}, errors.New("allowed_hosts に制御文字がある")
		}
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return remoteRepoRule{}, errors.New("allowed_hosts の URL を解釈できない")
		}
		if u.User != nil {
			return remoteRepoRule{}, errors.New("allowed_hosts に資格情報は書けない")
		}
		if u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
			return remoteRepoRule{}, errors.New("allowed_hosts に query / fragment は書けない")
		}
		switch strings.ToLower(u.Scheme) {
		case "file":
			if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
				return remoteRepoRule{}, errors.New("allowed_hosts の file:// にホスト部は書けない")
			}
			fp, err := canonicalFilePath(u.Path)
			if err != nil {
				return remoteRepoRule{}, err
			}
			return remoteRepoRule{file: fp}, nil
		case "https", "ssh":
			hostKey, err := normalizeHostPort(u.Hostname(), u.Port(), "", true)
			if err != nil {
				return remoteRepoRule{}, err
			}
			p, err := normalizeRulePath(u.Path)
			if err != nil {
				return remoteRepoRule{}, err
			}
			return remoteRepoRule{host: hostKey, path: p}, nil
		default:
			return remoteRepoRule{}, errors.New("allowed_hosts の scheme には対応していない")
		}
	}
	hostpart, pathpart, _ := strings.Cut(s, "/")
	if strings.Contains(hostpart, "@") {
		return remoteRepoRule{}, errors.New("allowed_hosts に資格情報は書けない")
	}
	host, port, err := parseRuleHostPort(hostpart)
	if err != nil {
		return remoteRepoRule{}, err
	}
	hostKey, err := normalizeHostPort(host, port, "", true)
	if err != nil {
		return remoteRepoRule{}, err
	}
	p, err := normalizeRulePath(pathpart)
	if err != nil {
		return remoteRepoRule{}, err
	}
	return remoteRepoRule{host: hostKey, path: p}, nil
}

// parseRuleHostPort は allowed_hosts のホスト部 (host か host:port か [v6]:port) を分ける。
func parseRuleHostPort(s string) (host, port string, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", errors.New("ホストが空")
	}
	if strings.HasPrefix(s, "[") {
		if h, p, err := net.SplitHostPort(s); err == nil {
			return h, p, nil
		}
		if strings.HasSuffix(s, "]") {
			return trimHostBrackets(s), "", nil
		}
		return "", "", errors.New("ホストの形式が不正")
	}
	switch strings.Count(s, ":") {
	case 0:
		return s, "", nil
	case 1:
		h, p, _ := strings.Cut(s, ":")
		if h == "" || p == "" {
			return "", "", errors.New("ホストまたはポートが空")
		}
		if _, err := strconv.Atoi(p); err != nil {
			return "", "", errors.New("ポートが数値でない")
		}
		return h, p, nil
	default:
		if net.ParseIP(s) != nil {
			return s, "", nil
		}
		return "", "", errors.New("ホストの形式が不正 (IPv6 は [ ] で囲む)")
	}
}

// normalizeHostPort はホストとポートを照合用のキーにする。ホストは小文字にし、
// 末尾のドットを落とす。rule のときは既定ポート (22/443/80) を省略扱いにする。
// リモート側は scheme の既定ポートだけを落とす (例: https の :443)。
func normalizeHostPort(host, port, defPort string, rule bool) (string, error) {
	host = strings.ToLower(strings.TrimRight(strings.TrimSpace(host), "."))
	if err := validateHost(host); err != nil {
		return "", err
	}
	port = strings.TrimSpace(port)
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", errors.New("ポートが不正")
		}
		port = strconv.Itoa(n)
	}
	if rule {
		switch port {
		case "22", "443", "80":
			port = ""
		}
	} else if port == defPort {
		port = ""
	}
	if port == "" {
		if strings.Contains(host, ":") {
			return "[" + host + "]", nil
		}
		return host, nil
	}
	return net.JoinHostPort(host, port), nil
}

func validateHost(host string) error {
	if host == "" {
		return errors.New("ホストが空")
	}
	if net.ParseIP(host) != nil {
		return nil
	}
	if strings.ContainsAny(host, "/:@[] ") {
		return errors.New("ホストが不正")
	}
	for _, r := range host {
		ok := r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.' || r == '_'
		if !ok {
			return errors.New("ホストが不正")
		}
	}
	if strings.HasPrefix(host, ".") || strings.Contains(host, "..") {
		return errors.New("ホストが不正")
	}
	return nil
}

func trimHostBrackets(h string) string {
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		return h[1 : len(h)-1]
	}
	return h
}

// normalizeRepoPath はリポジトリのパスを照合用にそろえる (前後の / と .git を除く)。
func normalizeRepoPath(raw string) (string, error) {
	p, err := normalizePathSegments(raw)
	if err != nil {
		return "", err
	}
	if p == "" {
		return "", errors.New("remote のリポジトリパスが空")
	}
	return p, nil
}

// normalizeRulePath は allowed_hosts のパス接頭辞をそろえる。空は「全リポジトリ」。
func normalizeRulePath(raw string) (string, error) {
	return normalizePathSegments(raw)
}

func normalizePathSegments(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "/")
	s = strings.TrimSuffix(s, ".git")
	s = strings.Trim(s, "/")
	if s == "" {
		return "", nil
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", errors.New("リポジトリのパスが不正")
		}
		if strings.ContainsAny(seg, "\\\x00 \t\r\n") {
			return "", errors.New("リポジトリのパスに使えない文字がある")
		}
	}
	return s, nil
}

// canonicalFilePath は file:// のパスを絶対パスにそろえる。存在するパスは
// シンボリックリンクも解いて、接頭辞の照合をすり抜けられないようにする。
func canonicalFilePath(p string) (string, error) {
	if p == "" || !strings.HasPrefix(p, "/") {
		return "", errors.New("file:// は絶対パスで指定する")
	}
	c := path.Clean(p)
	if real, err := filepath.EvalSymlinks(c); err == nil {
		c = real
	}
	return c, nil
}

func pathWithin(p, dir string) bool {
	if dir == "/" {
		return strings.HasPrefix(p, "/")
	}
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// remoteRepoAllowed は正規化した remote が許可リストのどれかに一致するかを返す。
func remoteRepoAllowed(ref remoteRepoRef, rules []remoteRepoRule) bool {
	for _, r := range rules {
		if r.file != "" {
			if ref.scheme == "file" && pathWithin(ref.filePath, r.file) {
				return true
			}
			continue
		}
		if ref.scheme == "file" {
			continue
		}
		if ref.hostKey != r.host {
			continue
		}
		if r.path == "" || ref.path == r.path || strings.HasPrefix(ref.path, r.path+"/") {
			return true
		}
	}
	return false
}

// handleLaunchOptions は起動フォームの材料 (許可ホストと設定済みの既定 URL)
// を返す (GET /api/launch/options)。運用者だけが読める。
func (s *Server) handleLaunchOptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET だけです", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireOperator(w, r) {
		return
	}
	pol := s.cfg.RemoteRepos
	type toolOption struct {
		Name    string `json:"name"`
		Enabled bool   `json:"enabled"`
	}
	type recipeOption struct {
		Name  string `json:"name"`
		Label string `json:"label"`
		Built bool   `json:"built"`
	}
	resp := struct {
		AllowedHosts  []string       `json:"allowed_hosts"`
		DefaultURLs   []string       `json:"default_urls"`
		Tools         []toolOption   `json:"tools"`
		Recipes       []recipeOption `json:"recipes"`
		DefaultRecipe string         `json:"default_recipe"`
	}{[]string{}, []string{}, []toolOption{}, []recipeOption{}, image.DefaultRecipe}
	if pol != nil {
		resp.AllowedHosts = append(resp.AllowedHosts, pol.AllowedHosts...)
		resp.DefaultURLs = append(resp.DefaultURLs, pol.URLs...)
	}
	for _, t := range s.cfg.ExternalTools {
		resp.Tools = append(resp.Tools, toolOption{Name: t.Name, Enabled: t.Enabled})
	}
	if recipes, err := image.Recipes(); err == nil {
		for _, r := range recipes {
			opt := recipeOption{Name: r.Name, Label: r.Name + " — " + r.Description}
			if img, err := image.Latest(r.Name); err == nil {
				opt.Built = true
				opt.Label += " [" + img.Built.Format("2006-01-02") + " に作成]"
			} else {
				opt.Label += " [未作成: 管理画面で焼く]"
			}
			resp.Recipes = append(resp.Recipes, opt)
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(resp)
}
