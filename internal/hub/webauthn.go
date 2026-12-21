package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

// WebAuthnConfig はパスキー (WebAuthn) の Relying Party 設定の上書き。
// 空なら hub の base_url から RP ID (ホスト名) と Origin (scheme://host[:port])
// を導出する。base_url が IP アドレスの場合など、導出した値では登録できない
// ときに設定で上書きする。
type WebAuthnConfig struct {
	RPID      string
	RPOrigins []string
}

// RegistrationGrantSource はパスキーの初回登録を認可するグラントを発行・検証する。
//
// 初回登録の経路 (グラントを誰に、どのように渡すか) は未決定のため、hub はこの
// インターフェースだけを定義し、実装を持たない。Config.RegistrationGrants に
// 実装を渡さない限り、登録の開始は常に拒否される。発行経路が決まったら、その
// 実装をここに差し込む。
type RegistrationGrantSource interface {
	// IssueRegistrationGrant は新しい登録グラントを発行する。
	IssueRegistrationGrant() (string, error)
	// RedeemRegistrationGrant は提示されたグラントを検証し、有効なら消費して
	// nil を返す。
	RedeemRegistrationGrant(token string) error
}

// registrationGrantHeader は登録グラントを運ぶリクエストヘッダ。
const registrationGrantHeader = "X-Quagent-Registration-Grant"

// ceremonyCookieName は登録・ログインの begin と finish を結ぶ一時 Cookie。
const ceremonyCookieName = "quagent_hub_ceremony"

// ceremonyTTL は begin から finish までに許す時間。
const ceremonyTTL = 5 * time.Minute

// maxCeremonyBody は finish が受け取る応答の上限。
const maxCeremonyBody = 64 << 10

// ceremonyKind は WebAuthn の ceremony の種類。
type ceremonyKind string

const (
	ceremonyLogin    ceremonyKind = "login"
	ceremonyRegister ceremonyKind = "register"
)

// pendingCeremony は begin で作った SessionData を finish まで保持する。
type pendingCeremony struct {
	kind    ceremonyKind
	data    *webauthn.SessionData
	expires time.Time
}

// ceremonyStore は begin と finish の間だけ有効な ceremony の状態を保持する。
type ceremonyStore struct {
	mu sync.Mutex
	m  map[string]pendingCeremony
}

func newCeremonyStore() *ceremonyStore {
	return &ceremonyStore{m: map[string]pendingCeremony{}}
}

// put は ceremony を保存し、Cookie に載せる ID を返す。
func (c *ceremonyStore) put(kind ceremonyKind, data *webauthn.SessionData) (string, error) {
	id, err := newSecret()
	if err != nil {
		return "", err
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, p := range c.m {
		if now.After(p.expires) {
			delete(c.m, k)
		}
	}
	c.m[id] = pendingCeremony{kind: kind, data: data, expires: now.Add(ceremonyTTL)}
	return id, nil
}

// take は ID の ceremony を種類ごと取り出す (一度きり)。
func (c *ceremonyStore) take(id string, kind ceremonyKind) (*webauthn.SessionData, bool) {
	if id == "" {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.m[id]
	if !ok {
		return nil, false
	}
	delete(c.m, id)
	if p.kind != kind || time.Now().After(p.expires) {
		return nil, false
	}
	return p.data, true
}

// passkeyAuth は hub の WebAuthn まわりの状態をまとめる。
type passkeyAuth struct {
	wa *webauthn.WebAuthn
	// err は WebAuthn を設定できなかった理由 (RP ID が IP アドレスなど)。
	// 設定できなくてもワンタイム URL の経路は動かし、パスキーの経路だけ断る。
	err error

	credsPath string
	credsOnce sync.Once
	creds     *credentialStore
	credsErr  error

	logins     *loginStore
	ceremonies *ceremonyStore
}

func newPasskeyAuth(baseURL string, override WebAuthnConfig, credsPath string) *passkeyAuth {
	wa, err := newWebAuthn(baseURL, override)
	return &passkeyAuth{
		wa:         wa,
		err:        err,
		credsPath:  credsPath,
		logins:     newLoginStore(),
		ceremonies: newCeremonyStore(),
	}
}

// credentialStore は認証情報ストアを開く (初回だけファイルを読む)。
func (p *passkeyAuth) credentialStore() (*credentialStore, error) {
	p.credsOnce.Do(func() {
		p.creds, p.credsErr = openCredentialStore(p.credsPath)
	})
	return p.creds, p.credsErr
}

// resolveWebAuthnConfig は RP ID と Origin を決める。上書きが無ければ base_url の
// ホスト名と scheme://host[:port] を使う。
func resolveWebAuthnConfig(baseURL string, override WebAuthnConfig) (string, []string, error) {
	rpid := strings.TrimSpace(override.RPID)
	origins := cleanOrigins(override.RPOrigins)
	if rpid == "" || len(origins) == 0 {
		u, err := url.Parse(strings.TrimSpace(baseURL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "", nil, fmt.Errorf("base_url から WebAuthn の設定を導出できない (%q)", baseURL)
		}
		if rpid == "" {
			rpid = u.Hostname()
		}
		if len(origins) == 0 {
			origins = []string{u.Scheme + "://" + u.Host}
		}
	}
	if rpid == "" {
		return "", nil, fmt.Errorf("WebAuthn の RP ID が空")
	}
	if len(origins) == 0 {
		return "", nil, fmt.Errorf("WebAuthn の Origin が空")
	}
	return rpid, origins, nil
}

func cleanOrigins(in []string) []string {
	out := make([]string, 0, len(in))
	for _, o := range in {
		if o = strings.TrimSpace(o); o != "" {
			out = append(out, o)
		}
	}
	return out
}

// newWebAuthn は RP 設定から WebAuthn を作る。
func newWebAuthn(baseURL string, override WebAuthnConfig) (*webauthn.WebAuthn, error) {
	rpid, origins, err := resolveWebAuthnConfig(baseURL, override)
	if err != nil {
		return nil, err
	}
	w, err := webauthn.New(&webauthn.Config{
		RPID:                  rpid,
		RPDisplayName:         "quagent",
		RPOrigins:             origins,
		AttestationPreference: protocol.PreferNoAttestation,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementPreferred,
			UserVerification: protocol.VerificationPreferred,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("WebAuthn を設定できない (RP ID=%q, Origin=%v): %w", rpid, origins, err)
	}
	return w, nil
}

// requirePost は POST 以外を断る。
func (s *Server) requirePost(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "POST で呼んでください", http.StatusMethodNotAllowed)
		return false
	}
	return true
}

// passkeyReady は WebAuthn が設定されていることを確かめる。設定できていない
// ときは 503 を返す。
func (s *Server) passkeyReady(w http.ResponseWriter) bool {
	if s.passkey == nil || s.passkey.err != nil || s.passkey.wa == nil {
		http.Error(w, "パスキー認証はこの hub では設定されていない", http.StatusServiceUnavailable)
		return false
	}
	return true
}

// writeJSON は値を JSON で返す。
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

// setCeremonyCookie は begin と finish を結ぶ一時 Cookie を付ける。
func (s *Server) setCeremonyCookie(w http.ResponseWriter, id string) {
	http.SetCookie(w, &http.Cookie{
		Name: ceremonyCookieName, Value: id, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.secure,
		MaxAge: int(ceremonyTTL.Seconds()),
	})
}

// takeCeremony は一時 Cookie の ceremony を取り出す。成否に関わらず Cookie は消す。
func (s *Server) takeCeremony(w http.ResponseWriter, r *http.Request, kind ceremonyKind) (*webauthn.SessionData, bool) {
	ck, err := r.Cookie(ceremonyCookieName)
	http.SetCookie(w, &http.Cookie{
		Name: ceremonyCookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.secure,
	})
	if err != nil || ck.Value == "" {
		return nil, false
	}
	return s.passkey.ceremonies.take(ck.Value, kind)
}

// handleLoginBegin はパスキーでのログインを始める (POST /api/webauthn/login/begin)。
func (s *Server) handleLoginBegin(w http.ResponseWriter, r *http.Request) {
	if !s.requirePost(w, r) {
		return
	}
	if !s.passkeyReady(w) {
		return
	}
	store, err := s.passkey.credentialStore()
	if err != nil {
		s.logf("認証情報ストアを開けない: %v", err)
		http.Error(w, "認証情報ストアを開けない", http.StatusInternalServerError)
		return
	}
	user := store.user()
	if len(user.creds) == 0 {
		http.Error(w, "パスキーがまだ登録されていない", http.StatusConflict)
		return
	}
	options, session, err := s.passkey.wa.BeginLogin(user)
	if err != nil {
		s.logf("ログインの challenge を作れない: %v", err)
		http.Error(w, "ログインを開始できない", http.StatusInternalServerError)
		return
	}
	id, err := s.passkey.ceremonies.put(ceremonyLogin, session)
	if err != nil {
		s.logf("ログインの手順を保存できない: %v", err)
		http.Error(w, "ログインを開始できない", http.StatusInternalServerError)
		return
	}
	s.setCeremonyCookie(w, id)
	writeJSON(w, options)
}

// handleLoginFinish はパスキーでのログインを検証し、成功したらログイン状態の
// Cookie を返す (POST /api/webauthn/login/finish)。
func (s *Server) handleLoginFinish(w http.ResponseWriter, r *http.Request) {
	if !s.requirePost(w, r) {
		return
	}
	if !s.passkeyReady(w) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxCeremonyBody)
	session, ok := s.takeCeremony(w, r, ceremonyLogin)
	if !ok {
		http.Error(w, "ログイン手順が無いか期限切れ", http.StatusBadRequest)
		return
	}
	store, err := s.passkey.credentialStore()
	if err != nil {
		s.logf("認証情報ストアを開けない: %v", err)
		http.Error(w, "認証情報ストアを開けない", http.StatusInternalServerError)
		return
	}
	cred, err := s.passkey.wa.FinishLogin(store.user(), *session, r)
	if err != nil {
		s.logf("パスキーのログインを検証できない: %v", err)
		http.Error(w, "パスキーでログインできなかった", http.StatusUnauthorized)
		return
	}
	// 検証で更新された利用回数 (sign count) を保存する。
	if err := store.updateCredential(*cred); err != nil {
		s.logf("認証情報の利用回数を保存できない: %v", err)
		http.Error(w, "認証情報を保存できない", http.StatusInternalServerError)
		return
	}
	token, err := s.passkey.logins.issue()
	if err != nil {
		s.logf("ログイントークンを発行できない: %v", err)
		http.Error(w, "ログインできない", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, s.loginCookie(token))
	writeJSON(w, map[string]bool{"ok": true})
}

// handleRegisterBegin はパスキーの登録を始める (POST /api/webauthn/register/begin)。
// 登録グラントが無いか無効なら開始しない。
func (s *Server) handleRegisterBegin(w http.ResponseWriter, r *http.Request) {
	if !s.requirePost(w, r) {
		return
	}
	grant := r.Header.Get(registrationGrantHeader)
	if s.cfg.RegistrationGrants == nil || grant == "" ||
		s.cfg.RegistrationGrants.RedeemRegistrationGrant(grant) != nil {
		http.Error(w, "登録グラントが無いか無効", http.StatusForbidden)
		return
	}
	if !s.passkeyReady(w) {
		return
	}
	store, err := s.passkey.credentialStore()
	if err != nil {
		s.logf("認証情報ストアを開けない: %v", err)
		http.Error(w, "認証情報ストアを開けない", http.StatusInternalServerError)
		return
	}
	user := store.user()
	// 登録済みの認証器を除外して、同じ端末を二重に登録させない。
	exclusions := make([]protocol.CredentialDescriptor, 0, len(user.creds))
	for _, c := range user.creds {
		exclusions = append(exclusions, c.Descriptor())
	}
	options, session, err := s.passkey.wa.BeginRegistration(user, webauthn.WithExclusions(exclusions))
	if err != nil {
		s.logf("登録の challenge を作れない: %v", err)
		http.Error(w, "登録を開始できない", http.StatusInternalServerError)
		return
	}
	id, err := s.passkey.ceremonies.put(ceremonyRegister, session)
	if err != nil {
		s.logf("登録の手順を保存できない: %v", err)
		http.Error(w, "登録を開始できない", http.StatusInternalServerError)
		return
	}
	s.setCeremonyCookie(w, id)
	writeJSON(w, options)
}

// handleRegisterFinish はパスキーの登録を検証し、認証情報を保存する
// (POST /api/webauthn/register/finish)。
func (s *Server) handleRegisterFinish(w http.ResponseWriter, r *http.Request) {
	if !s.requirePost(w, r) {
		return
	}
	if !s.passkeyReady(w) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxCeremonyBody)
	session, ok := s.takeCeremony(w, r, ceremonyRegister)
	if !ok {
		http.Error(w, "登録手順が無いか期限切れ", http.StatusBadRequest)
		return
	}
	store, err := s.passkey.credentialStore()
	if err != nil {
		s.logf("認証情報ストアを開けない: %v", err)
		http.Error(w, "認証情報ストアを開けない", http.StatusInternalServerError)
		return
	}
	cred, err := s.passkey.wa.FinishRegistration(store.user(), *session, r)
	if err != nil {
		s.logf("パスキーの登録を検証できない: %v", err)
		http.Error(w, "パスキーを登録できなかった", http.StatusBadRequest)
		return
	}
	if err := store.addCredential(*cred); err != nil {
		s.logf("認証情報を保存できない: %v", err)
		http.Error(w, "認証情報を保存できない", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}
