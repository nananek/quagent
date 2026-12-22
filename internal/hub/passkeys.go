package hub

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
)

// maxPasskeyAPIBody はパスキー管理 API が受け取る JSON の上限。
const maxPasskeyAPIBody = 8 << 10

// requireOperator は運用者セッション (パスワードまたはパスキーでログイン済み)
// であることを確かめる。ワンタイム URL を交換した端末セッションでは使えない。
func (s *Server) requireOperator(w http.ResponseWriter, r *http.Request) bool {
	if kind, _ := s.authenticate(r); kind != authOperator {
		http.Error(w, "運用者としてログインしてください", http.StatusUnauthorized)
		return false
	}
	return true
}

// passkeyStore は認証情報ストアを開く。開けなければ 500 を返して nil を返す。
func (s *Server) passkeyStore(w http.ResponseWriter) *credentialStore {
	if s.passkey == nil {
		http.Error(w, "認証情報ストアを開けない", http.StatusInternalServerError)
		return nil
	}
	store, err := s.passkey.credentialStore()
	if err != nil {
		s.logf("認証情報ストアを開けない: %v", err)
		http.Error(w, "認証情報ストアを開けない", http.StatusInternalServerError)
		return nil
	}
	return store
}

// decodePasskeyID はリクエストの ID (base64url) を復元する。
func decodePasskeyID(s string) ([]byte, bool) {
	if s == "" {
		return nil, false
	}
	id, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(id) == 0 {
		return nil, false
	}
	return id, true
}

// handlePasskeys は登録済みパスキーの一覧を返す (GET /api/passkeys)。
func (s *Server) handlePasskeys(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "GET で呼んでください", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireOperator(w, r) {
		return
	}
	store := s.passkeyStore(w)
	if store == nil {
		return
	}
	writeJSON(w, map[string]any{"passkeys": store.listCredentials()})
}

// handlePasskeyDelete は指定した ID のパスキーを削除する
// (POST /api/passkeys/delete)。最後の 1 件も削除できる。
func (s *Server) handlePasskeyDelete(w http.ResponseWriter, r *http.Request) {
	if !s.requirePost(w, r) {
		return
	}
	if !s.checkOrigin(w, r) {
		return
	}
	if !s.requireOperator(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPasskeyAPIBody)
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "リクエストを読めない", http.StatusBadRequest)
		return
	}
	id, ok := decodePasskeyID(req.ID)
	if !ok {
		http.Error(w, "パスキーの ID が不正", http.StatusBadRequest)
		return
	}
	store := s.passkeyStore(w)
	if store == nil {
		return
	}
	if err := store.deleteCredential(id); err != nil {
		if errors.Is(err, errCredentialAbsent) {
			http.Error(w, "指定したパスキーが無い", http.StatusNotFound)
			return
		}
		s.logf("パスキーを削除できない: %v", err)
		http.Error(w, "パスキーを削除できない", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// handlePasskeyRename は指定した ID のパスキーの名前を変える
// (POST /api/passkeys/rename)。
func (s *Server) handlePasskeyRename(w http.ResponseWriter, r *http.Request) {
	if !s.requirePost(w, r) {
		return
	}
	if !s.checkOrigin(w, r) {
		return
	}
	if !s.requireOperator(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPasskeyAPIBody)
	var req struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "リクエストを読めない", http.StatusBadRequest)
		return
	}
	id, ok := decodePasskeyID(req.ID)
	if !ok {
		http.Error(w, "パスキーの ID が不正", http.StatusBadRequest)
		return
	}
	name, err := normalizePasskeyName(req.Name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	store := s.passkeyStore(w)
	if store == nil {
		return
	}
	if err := store.renameCredential(id, name); err != nil {
		switch {
		case errors.Is(err, errCredentialAbsent):
			http.Error(w, "指定したパスキーが無い", http.StatusNotFound)
		case errors.Is(err, errPasskeyNameEmpty), errors.Is(err, errPasskeyNameTooLong):
			http.Error(w, err.Error(), http.StatusBadRequest)
		default:
			s.logf("パスキーの名前を変更できない: %v", err)
			http.Error(w, "パスキーの名前を変更できない", http.StatusInternalServerError)
		}
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}
