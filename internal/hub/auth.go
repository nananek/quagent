package hub

import (
	"errors"
	"net/http"
	"sync"
	"time"
)

// loginTTL は運用者がログインした状態を保つ期間。トークンは hub のメモリに
// だけ置くので、hub を再起動するとログインし直しになる。
const loginTTL = 30 * 24 * time.Hour

// OperatorAuth はパスワードログインに使う運用者の認証情報。PasswordHash は
// Argon2id の PHC 文字列で、空ならパスワードログインの経路を開かない。
type OperatorAuth struct {
	Username     string
	PasswordHash string
}

// authKind は Cookie による認証の種類。
type authKind int

const (
	// authNone は認証されていない。
	authNone authKind = iota
	// authOperator はパスキーまたはパスワードでログインした運用者。すべてのセッションを開ける。
	authOperator
	// authSession はワンタイム URL を交換した端末。交換したセッションだけを開ける。
	authSession
)

// loginStore はログインした運用者のトークンを保持する。
type loginStore struct {
	mu     sync.Mutex
	tokens map[string]time.Time // トークン -> 期限
}

func newLoginStore() *loginStore {
	return &loginStore{tokens: map[string]time.Time{}}
}

// issue は新しいログイントークンを発行する。
func (l *loginStore) issue() (string, error) {
	tok, err := newSecret()
	if err != nil {
		return "", err
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, exp := range l.tokens {
		if now.After(exp) {
			delete(l.tokens, k)
		}
	}
	l.tokens[tok] = now.Add(loginTTL)
	return tok, nil
}

// valid はトークンが有効かを返す。ワンタイム URL の Cookie と同じく、
// 比較は定数時間で行う。
func (l *loginStore) valid(tok string) bool {
	if tok == "" {
		return false
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, exp := range l.tokens {
		if now.After(exp) {
			delete(l.tokens, k)
			continue
		}
		if secureEqual(k, tok) {
			return true
		}
	}
	return false
}

// authenticate は Cookie から認証状態を調べる。ログインした運用者の Cookie と、
// ワンタイム URL を交換した端末の Cookie は同じ名前を使い、トークンの発行元で
// 区別する。
func (s *Server) authenticate(r *http.Request) (authKind, *Session) {
	ck, err := r.Cookie(cookieName)
	if err != nil || ck.Value == "" {
		return authNone, nil
	}
	if s.passkey != nil && s.passkey.logins.valid(ck.Value) {
		return authOperator, nil
	}
	if sess := s.reg.byCookie(ck.Value); sess != nil {
		return authSession, sess
	}
	return authNone, nil
}

// loginCookie は運用者のログイン状態を保つ Cookie を返す。
func (s *Server) loginCookie(token string) *http.Cookie {
	return &http.Cookie{
		Name: cookieName, Value: token, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.secure,
		MaxAge: int(loginTTL.Seconds()),
	}
}

// newLoginToken はログイン状態のトークンを発行する。
func (s *Server) newLoginToken() (string, error) {
	if s.passkey == nil {
		return "", errors.New("パスキー認証が初期化されていない")
	}
	return s.passkey.logins.issue()
}
