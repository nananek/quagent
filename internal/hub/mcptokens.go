package hub

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// mcpTokensVersion は MCP トークン保存ファイルの形式の版。
const mcpTokensVersion = 1

// MCP トークンの接頭辞と、表示用に残す乱数部分の先頭の長さ。
// 平文は発行時に一度だけ返し、保存ファイルには SHA-256 のハッシュだけを置く。
const (
	mcpTokenPrefix          = "quagent-mcp-"
	mcpTokenPrefixRunes     = 12
	mcpTokenIDBytes         = 16
	maxMCPTokenNameRunes    = 64
	maxMCPTokenAPIBody      = 8 << 10
	mcpTokenLastUsedPersist = time.Minute
)

// MCP トークンストアのエラー。
var (
	errMCPTokenAbsent    = errors.New("指定した MCP トークンが無い")
	errMCPTokenNameEmpty = errors.New("MCP トークンの名前が空")
	errMCPTokenNameLong  = errors.New("MCP トークンの名前が長すぎる")
)

// mcpToken は保存ファイルに書く 1 件分のトークン。Hash は平文トークンの
// SHA-256 (16 進) で、平文そのものは保存しない。
type mcpToken struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Hash       string     `json:"hash"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

// mcpTokenInfo は一覧 API などが返すメタデータ。Hash を含めない。
type mcpTokenInfo struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

func (t mcpToken) info() mcpTokenInfo {
	return mcpTokenInfo{
		ID:         t.ID,
		Name:       t.Name,
		Prefix:     t.Prefix,
		CreatedAt:  t.CreatedAt,
		LastUsedAt: t.LastUsedAt,
	}
}

// mcpTokensFile は MCP トークン保存ファイルの全体。
type mcpTokensFile struct {
	Version int        `json:"version"`
	Tokens  []mcpToken `json:"tokens"`
}

// mcpTokenStore は MCP トークンを 1 つの JSON ファイルに保存する。ファイルは
// 0600 で作り、書き換えは一時ファイルからの置き換えで行う。
type mcpTokenStore struct {
	path string

	mu          sync.Mutex
	tokens      []mcpToken
	lastPersist time.Time
}

// openMCPTokenStore は MCP トークン保存ファイルを読む。ファイルが無ければ空の
// ストアを作る (最初の発行でファイルを作る)。
func openMCPTokenStore(path string) (*mcpTokenStore, error) {
	s := &mcpTokenStore{path: path, tokens: []mcpToken{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("MCP トークンファイルを読めない (%s): %w", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("MCP トークンファイルを調べられない (%s): %w", path, err)
	}
	// トークンのハッシュは認証情報なので、他人に読ませない。
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf("MCP トークンファイルの権限が広すぎる (%04o): 0600 にしてください (%s)", perm, path)
	}
	var f mcpTokensFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("MCP トークンファイルが壊れている (%s): %w", path, err)
	}
	if f.Version != mcpTokensVersion {
		return nil, fmt.Errorf("MCP トークンファイルの版が対応していない (%d): %s", f.Version, path)
	}
	if f.Tokens != nil {
		s.tokens = f.Tokens
	}
	return s, nil
}

// normalizeTokenName は運用者が付ける MCP トークンの名前を整える。制御文字を
// 除き、前後の空白を落とし、空や長すぎる名前は断る。
func normalizeTokenName(name string) (string, error) {
	var b strings.Builder
	for _, r := range name {
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	n := strings.TrimSpace(b.String())
	if n == "" {
		return "", errMCPTokenNameEmpty
	}
	if utf8.RuneCountInString(n) > maxMCPTokenNameRunes {
		return "", errMCPTokenNameLong
	}
	return n, nil
}

// newMCPTokenID はトークンの識別子 (16 バイトの乱数の 16 進表記) を作る。
func newMCPTokenID() (string, error) {
	b := make([]byte, mcpTokenIDBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("MCP トークンの ID を作れない: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// hashMCPToken は平文トークンの SHA-256 を 16 進で返す。トークンは 256 ビットの
// 乱数なので、パスワード用の Argon2 ではなく SHA-256 を使う。
func hashMCPToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// tokenDisplayPrefix は保存ファイルに残す表示用の接頭辞を返す。固定の接頭辞に
// 乱数部分の先頭だけを足し、トークンを推測できるだけの長さにはしない。
func tokenDisplayPrefix(token string) string {
	n := len(mcpTokenPrefix) + mcpTokenPrefixRunes
	if len(token) < n {
		n = len(token)
	}
	return token[:n]
}

// issue は新しい MCP トークンを発行し、平文を一度だけ返す。保存ファイルには
// 平文を書かず、SHA-256 のハッシュとメタデータだけを残す。
func (s *mcpTokenStore) issue(name string) (string, mcpTokenInfo, error) {
	n, err := normalizeTokenName(name)
	if err != nil {
		return "", mcpTokenInfo{}, err
	}
	secret, err := newSecret()
	if err != nil {
		return "", mcpTokenInfo{}, err
	}
	token := mcpTokenPrefix + secret
	id, err := newMCPTokenID()
	if err != nil {
		return "", mcpTokenInfo{}, err
	}
	now := time.Now().UTC()
	tok := mcpToken{
		ID:        id,
		Name:      n,
		Hash:      hashMCPToken(token),
		Prefix:    tokenDisplayPrefix(token),
		CreatedAt: now,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens = append(s.tokens, tok)
	if err := s.saveLocked(); err != nil {
		s.tokens = s.tokens[:len(s.tokens)-1]
		return "", mcpTokenInfo{}, err
	}
	return token, tok.info(), nil
}

// revoke は指定した ID の MCP トークンを削除して保存する。
func (s *mcpTokenStore) revoke(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := -1
	for i := range s.tokens {
		if s.tokens[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return errMCPTokenAbsent
	}
	prev := append([]mcpToken{}, s.tokens...)
	s.tokens = append(s.tokens[:idx], s.tokens[idx+1:]...)
	if err := s.saveLocked(); err != nil {
		s.tokens = prev
		return err
	}
	return nil
}

// list は保存済みトークンのメタデータだけを返す。ハッシュは含めない。
func (s *mcpTokenStore) list() []mcpTokenInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]mcpTokenInfo, 0, len(s.tokens))
	for _, t := range s.tokens {
		out = append(out, t.info())
	}
	return out
}

// authenticate は提示されたトークンを照合する。保存済みハッシュと SHA-256 を
// 定数時間で比べ、一致すれば最終使用日時を更新する。ファイルへの書き戻しは
// 毎回ではなく、前回の保存から一定時間が経ったときだけ行う。
func (s *mcpTokenStore) authenticate(token string) (mcpTokenInfo, bool) {
	if token == "" {
		return mcpTokenInfo{}, false
	}
	presented := hashMCPToken(token)
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	matched := -1
	for i := range s.tokens {
		if secureEqual(s.tokens[i].Hash, presented) {
			matched = i
		}
	}
	if matched < 0 {
		return mcpTokenInfo{}, false
	}
	tok := &s.tokens[matched]
	tok.LastUsedAt = &now
	if s.lastPersist.IsZero() || now.Sub(s.lastPersist) >= mcpTokenLastUsedPersist {
		if err := s.saveLocked(); err == nil {
			s.lastPersist = now
		}
	}
	return tok.info(), true
}

// saveLocked は現在の内容を 0600 の一時ファイルに書いてから置き換える。
func (s *mcpTokenStore) saveLocked() error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("MCP トークンの保存先を作れない (%s): %w", dir, err)
	}
	tokens := make([]mcpToken, len(s.tokens))
	copy(tokens, s.tokens)
	b, err := json.MarshalIndent(mcpTokensFile{
		Version: mcpTokensVersion,
		Tokens:  tokens,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("MCP トークンを JSON にできない: %w", err)
	}
	b = append(b, '\n')
	f, err := os.CreateTemp(dir, ".hub-mcp-tokens-*")
	if err != nil {
		return fmt.Errorf("MCP トークンの一時ファイルを作れない: %w", err)
	}
	tmp := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}
	if err := f.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := f.Write(b); err != nil {
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("MCP トークンファイルを置き換えられない (%s): %w", s.path, err)
	}
	return nil
}

// loadMCPTokenStore は MCP トークンストアを一度だけ開いて返す。2 回目以降は
// 最初の結果 (成功ならストア、失敗ならエラー) をそのまま返す。
func (s *Server) loadMCPTokenStore() (*mcpTokenStore, error) {
	s.mcpTokensOnce.Do(func() {
		s.mcpTokens, s.mcpTokensErr = openMCPTokenStore(s.mcpTokensPath)
	})
	if s.mcpTokensErr != nil {
		return nil, s.mcpTokensErr
	}
	return s.mcpTokens, nil
}

// mcpTokenStore は MCP トークンストアを開く。開けなければ 500 を返して nil を返す。
func (s *Server) mcpTokenStore(w http.ResponseWriter) *mcpTokenStore {
	store, err := s.loadMCPTokenStore()
	if err != nil {
		s.logf("MCP トークンストアを開けない: %v", err)
		http.Error(w, "MCP トークンストアを開けない", http.StatusInternalServerError)
		return nil
	}
	return store
}

// handleMCPTokens は MCP トークンの一覧 (GET) と発行 (POST) を扱う。
func (s *Server) handleMCPTokens(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleMCPTokenList(w, r)
	case http.MethodPost:
		s.handleMCPTokenIssue(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "GET または POST で呼んでください", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleMCPTokenList(w http.ResponseWriter, r *http.Request) {
	if !s.requireOperator(w, r) {
		return
	}
	store := s.mcpTokenStore(w)
	if store == nil {
		return
	}
	writeJSON(w, map[string]any{"tokens": store.list()})
}

func (s *Server) handleMCPTokenIssue(w http.ResponseWriter, r *http.Request) {
	if !s.requirePost(w, r) {
		return
	}
	if !s.checkOrigin(w, r) {
		return
	}
	if !s.requireOperator(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxMCPTokenAPIBody)
	var req struct {
		Name string `json:"name"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "リクエストを読めない", http.StatusBadRequest)
		return
	}
	name, err := normalizeTokenName(req.Name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	store := s.mcpTokenStore(w)
	if store == nil {
		return
	}
	token, info, err := store.issue(name)
	if err != nil {
		switch {
		case errors.Is(err, errMCPTokenNameEmpty), errors.Is(err, errMCPTokenNameLong):
			http.Error(w, err.Error(), http.StatusBadRequest)
		default:
			s.logf("MCP トークンを発行できない: %v", err)
			http.Error(w, "MCP トークンを発行できない", http.StatusInternalServerError)
		}
		return
	}
	writeJSON(w, struct {
		Token     string    `json:"token"`
		ID        string    `json:"id"`
		Name      string    `json:"name"`
		Prefix    string    `json:"prefix"`
		CreatedAt time.Time `json:"created_at"`
	}{
		Token:     token,
		ID:        info.ID,
		Name:      info.Name,
		Prefix:    info.Prefix,
		CreatedAt: info.CreatedAt,
	})
}

// handleMCPTokenRevoke は指定した ID の MCP トークンを失効させる
// (POST /api/mcp-tokens/revoke)。
func (s *Server) handleMCPTokenRevoke(w http.ResponseWriter, r *http.Request) {
	if !s.requirePost(w, r) {
		return
	}
	if !s.checkOrigin(w, r) {
		return
	}
	if !s.requireOperator(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxMCPTokenAPIBody)
	var req struct {
		ID string `json:"id"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "リクエストを読めない", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.ID) == "" {
		http.Error(w, "MCP トークンの ID が不正", http.StatusBadRequest)
		return
	}
	store := s.mcpTokenStore(w)
	if store == nil {
		return
	}
	if err := store.revoke(req.ID); err != nil {
		if errors.Is(err, errMCPTokenAbsent) {
			http.Error(w, "指定した MCP トークンが無い", http.StatusNotFound)
			return
		}
		s.logf("MCP トークンを失効できない: %v", err)
		http.Error(w, "MCP トークンを失効できない", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}
