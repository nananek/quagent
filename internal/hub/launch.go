package hub

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/nananek/quagent/internal/remoterepo"
)

// リモートリポジトリから run を起動する API。
//
// スポーンの実処理は CLI (`quagent run --remote-repo`) にあり、hub は同じ
// 実行ファイルを子プロセスとして起動するだけにする。hub 側では入口で URL と
// 許可ホストを最小限だけ検証し、残りは子プロセスの既存検証に任せる。

const (
	// LaunchIDEnv は hub が起動した run へ launch ID を伝える環境変数。
	LaunchIDEnv = "QUAGENT_LAUNCH_ID"

	// DefaultLaunchCPUs は起動フォームの CPU の既定値 (CLI の --cpus 既定と揃える)。
	DefaultLaunchCPUs = 4
	// DefaultLaunchMemMiB は起動フォームのメモリ (MiB) の既定値 (CLI の --mem 既定と揃える)。
	DefaultLaunchMemMiB = 8192
	// DefaultLaunchPRApproval は PR の作成を承認制にするかどうかの既定値。
	DefaultLaunchPRApproval = true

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
	Theme         string   `json:"theme"`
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
	Theme         string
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

// launchErrorStage は起動処理が失敗した段階。HTTP ステータスと MCP の結果は
// 経路ごとのアダプタがこの段階から組み立てる。
type launchErrorStage string

const (
	launchStageValidation launchErrorStage = "validation"
	launchStageID         launchErrorStage = "id"
	launchStageCapacity   launchErrorStage = "capacity"
	launchStageSpawn      launchErrorStage = "spawn"
)

// launchError は起動コアが返す失敗。文言は Web の平文応答と MCP の
// status=error の error にそのまま使う。
type launchError struct {
	stage   launchErrorStage
	message string
}

func (e *launchError) Error() string { return e.message }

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
	var req launchRequest
	if err := decodeJSONBody(w, r, maxLaunchBodyBytes, &req); err != nil {
		http.Error(w, "リクエストを読めない", http.StatusBadRequest)
		return
	}
	launchID, err := s.startLaunch(req)
	if err != nil {
		status := http.StatusBadRequest
		switch err.stage {
		case launchStageID:
			status = http.StatusInternalServerError
		case launchStageCapacity:
			status = http.StatusTooManyRequests
		case launchStageSpawn:
			status = http.StatusBadGateway
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(launchResponse{
		ID:         launchID,
		State:      StartupStateStarting,
		StartupURL: "/startup/" + url.PathEscape(launchID),
	})
}

// startLaunch は検証から子プロセスの起動・監視開始までの共通実行コア。
// 入力の再検証を含むため、MCP の承認後にもそのまま呼べる。
func (s *Server) startLaunch(req launchRequest) (string, *launchError) {
	urls, refs, err := s.checkLaunchRequest(req)
	if err != nil {
		return "", &launchError{stage: launchStageValidation, message: err.Error()}
	}
	launchID, err := newLaunchID()
	if err != nil {
		return "", &launchError{stage: launchStageID, message: "launch ID を発行できない"}
	}
	if !s.reserveLaunch(launchID) {
		return "", &launchError{stage: launchStageCapacity, message: "同時に起動できる件数の上限に達している"}
	}
	s.BeginStartupLog(launchID, launchDisplayName(refs[0], launchID))
	s.noteLaunchImage(launchID, req.Image)
	opts := launchOptions{
		URLs: urls, Agent: req.Agent, Remote: req.Remote, Branch: req.Branch, Image: req.Image, Theme: req.Theme, CPUs: req.CPUs, MemMiB: req.MemMiB,
		Tools: req.Tools, WithTools: req.WithTools, WithoutTools: req.WithoutTools,
		Allow: req.Allow, LocalHead: req.LocalHead,
		NestedVirt: req.NestedVirt, PRApprovalOff: req.PRApprovalOff,
	}
	output, wait, err := s.launchProcess()(launchID, opts)
	if err != nil || output == nil || wait == nil {
		if output != nil {
			_ = output.Close()
		}
		s.failLaunch(launchID, "子プロセスを起動できなかった")
		s.logf("起動に失敗した (%s)", launchID)
		return "", &launchError{stage: launchStageSpawn, message: "子プロセスを起動できない"}
	}
	go s.streamLaunch(launchID, output, wait)
	return launchID, nil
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

// launchProcessArgs は quagent run に渡す引数を組み立てる。指定のあった
// 選択肢だけを引数へ足し、残りは CLI の既定に任せる。
func launchProcessArgs(opts launchOptions) []string {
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
	if opts.Theme != "" {
		args = append(args, "--term-theme", opts.Theme)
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
	return append(args, "--hub")
}

// defaultLaunchProcess は同じ実行ファイルを quagent run --remote-repo ... で
// 起動する。シェルを介さず exec.Command に引数を直接渡す。
func defaultLaunchProcess(launchID string, opts launchOptions) (io.ReadCloser, func() error, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	cmd := exec.Command(exe, launchProcessArgs(opts)...)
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
func validateLaunchURL(raw string) (string, remoterepo.Ref, error) {
	if len(raw) > maxLaunchURLRunes {
		return "", remoterepo.Ref{}, errors.New("URL が長すぎる")
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", remoterepo.Ref{}, errors.New("URL に制御文字がある")
		}
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", remoterepo.Ref{}, errors.New("URL が空")
	}
	if len(s) > maxLaunchURLRunes {
		return "", remoterepo.Ref{}, errors.New("URL が長すぎる")
	}
	if strings.HasPrefix(s, "-") {
		return "", remoterepo.Ref{}, errors.New("URL が - で始まっている")
	}
	ref, err := remoterepo.ParseURL(s)
	if err != nil {
		return "", remoterepo.Ref{}, err
	}
	return s, ref, nil
}

// launchRepoRules は設定の allowed_hosts を照合用に正規化する。
func (s *Server) launchRepoRules() ([]remoterepo.Rule, error) {
	pol := s.cfg.RemoteRepos
	if pol == nil || len(pol.AllowedHosts) == 0 {
		return nil, nil
	}
	rules := make([]remoterepo.Rule, 0, len(pol.AllowedHosts))
	for _, entry := range pol.AllowedHosts {
		r, err := remoterepo.ParseRule(entry)
		if err != nil {
			return nil, fmt.Errorf("%s を解釈できない: %w", remoterepo.RedactURL(entry), err)
		}
		rules = append(rules, r)
	}
	return rules, nil
}

// launchDisplayName は起動ログ画面に出す名前を URL から作る。資格情報を含まない
// よう、正規化済みのパスだけを使う。
func launchDisplayName(ref remoterepo.Ref, fallback string) string {
	var name string
	if ref.Scheme == "file" {
		name = strings.TrimSuffix(filepath.Base(ref.FilePath), ".git")
	} else {
		name = path.Base(ref.Path)
	}
	if name == "" || name == "." || name == "/" || name == string(filepath.Separator) {
		return fallback
	}
	return name
}

// launchAgentDisplayOrder は起動フォームに出すエージェントの表示順。
// ここに無いエージェントはカタログ順のまま末尾へ足す。
var launchAgentDisplayOrder = []string{"opencode", "claude", "codex", "agy", "none"}

// launchAgentLabel は起動フォームに出すエージェントの表示ラベルを返す。
func launchAgentLabel(name string) string {
	if name == "none" {
		return "none (自動起動しない)"
	}
	return name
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
	type agentOption struct {
		Name    string `json:"name"`
		Label   string `json:"label"`
		Default bool   `json:"default"`
	}
	type launchDefaults struct {
		Agent      string `json:"agent"`
		CPUs       int    `json:"cpus"`
		MemMiB     int    `json:"mem_mib"`
		Remote     bool   `json:"remote"`
		NestedVirt bool   `json:"nested_virt"`
		PRApproval bool   `json:"pr_approval"`
	}
	defaultAgent := ""
	for _, a := range s.cfg.Agents {
		if a.Default {
			defaultAgent = a.Name
			break
		}
	}
	resp := struct {
		AllowedHosts  []string       `json:"allowed_hosts"`
		DefaultURLs   []string       `json:"default_urls"`
		Tools         []toolOption   `json:"tools"`
		Recipes       []recipeOption `json:"recipes"`
		DefaultRecipe string         `json:"default_recipe"`
		Agents        []agentOption  `json:"agents"`
		Defaults      launchDefaults `json:"defaults"`
	}{
		AllowedHosts:  []string{},
		DefaultURLs:   []string{},
		Tools:         []toolOption{},
		Recipes:       []recipeOption{},
		DefaultRecipe: image.DefaultRecipe,
		Agents:        []agentOption{},
		Defaults: launchDefaults{
			Agent:      defaultAgent,
			CPUs:       DefaultLaunchCPUs,
			MemMiB:     DefaultLaunchMemMiB,
			Remote:     false,
			NestedVirt: false,
			PRApproval: DefaultLaunchPRApproval,
		},
	}
	if pol != nil {
		resp.AllowedHosts = append(resp.AllowedHosts, pol.AllowedHosts...)
		resp.DefaultURLs = append(resp.DefaultURLs, pol.URLs...)
	}
	for _, t := range s.cfg.ExternalTools {
		resp.Tools = append(resp.Tools, toolOption{Name: t.Name, Enabled: t.Enabled})
	}
	usedAgents := make(map[string]bool, len(s.cfg.Agents))
	for _, name := range launchAgentDisplayOrder {
		for _, a := range s.cfg.Agents {
			if a.Name != name || usedAgents[a.Name] {
				continue
			}
			resp.Agents = append(resp.Agents, agentOption{Name: a.Name, Label: launchAgentLabel(a.Name), Default: a.Default})
			usedAgents[a.Name] = true
			break
		}
	}
	for _, a := range s.cfg.Agents {
		if usedAgents[a.Name] {
			continue
		}
		resp.Agents = append(resp.Agents, agentOption{Name: a.Name, Label: launchAgentLabel(a.Name), Default: a.Default})
		usedAgents[a.Name] = true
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
