package hub

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/nananek/quagent/internal/passhash"
)

const (
	// passwordLoginPath はユーザー名とパスワードでログインする API。
	passwordLoginPath = "/api/password/login"
	// passwordLoginMaxFails は同じ送信元 + ユーザー名で許す連続失敗の回数。
	// これを超えると passwordLoginWindow の間は拒否する。
	passwordLoginMaxFails = 5
	// passwordLoginWindow は失敗を数える窓 (最初の失敗からこの時間で解除)。
	passwordLoginWindow = 5 * time.Minute
	// maxPasswordLoginBody はログイン要求の JSON の上限。
	maxPasswordLoginBody = 8 << 10
)

type passwordLoginReq struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// passwordLoginEnabled はパスワードログインの経路を開く設定かを返す。
// ハッシュが無ければ経路自体を閉じる。
func (s *Server) passwordLoginEnabled() bool {
	op := s.cfg.Operator
	return strings.TrimSpace(op.Username) != "" && strings.TrimSpace(op.PasswordHash) != ""
}

// handlePasswordLogin はユーザー名とパスワードを Argon2id で検証し、成功したら
// パスキーログインと同じ運用者セッションの Cookie を発行する。
func (s *Server) handlePasswordLogin(w http.ResponseWriter, r *http.Request) {
	if !s.requirePost(w, r) {
		return
	}
	if !s.passwordLoginEnabled() {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPasswordLoginBody)
	var req passwordLoginReq
	decodeErr := json.NewDecoder(r.Body).Decode(&req)
	configuredUser := strings.TrimSpace(s.cfg.Operator.Username)
	configuredHash := strings.TrimSpace(s.cfg.Operator.PasswordHash)

	key := passwordLoginKey(r, req.Username)
	if s.loginLimits.Blocked(key) {
		http.Error(w, "試行が多すぎます。しばらくしてからどうぞ。", http.StatusTooManyRequests)
		return
	}

	// ユーザー名が一致しない場合も設定済みのハッシュで Argon2id を回し、
	// 応答時間からユーザー名の存在や正しさを推測しにくくする。
	okHash := passhash.Verify(configuredHash, req.Password)
	okUser := subtle.ConstantTimeCompare([]byte(req.Username), []byte(configuredUser)) == 1
	if decodeErr != nil || !okHash || !okUser {
		s.loginLimits.RecordFailure(key)
		http.Error(w, "ユーザー名またはパスワードが違います", http.StatusUnauthorized)
		return
	}
	s.loginLimits.Succeed(key)

	token, err := s.newLoginToken()
	if err != nil {
		s.logf("ログイントークンを発行できない: %v", err)
		http.Error(w, "ログインできない", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, s.loginCookie(token))
	writeJSON(w, map[string]bool{"ok": true})
}

// passwordLoginKey は失敗回数を数えるキー (送信元 + ユーザー名) を返す。
func passwordLoginKey(r *http.Request, username string) string {
	return hostOnly(r.RemoteAddr) + "\x00" + username
}

// renderLogin はログイン画面 (パスキーとユーザー名/パスワード) を返す。
func (s *Server) renderLogin(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := loginTemplate.Execute(w, struct {
		PasswordEnabled bool
		Host            string
	}{s.passwordLoginEnabled(), s.displayHost()}); err != nil {
		s.logf("ログイン画面を描画できない: %v", err)
	}
}
