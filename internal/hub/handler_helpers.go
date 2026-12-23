package hub

import (
	"html/template"
	"net/http"
)

// requireMethod は method 以外を 405 で断る。message は応答本文。
func (s *Server) requireMethod(w http.ResponseWriter, r *http.Request, method, message string) bool {
	if r.Method != method {
		w.Header().Set("Allow", method)
		http.Error(w, message, http.StatusMethodNotAllowed)
		return false
	}
	return true
}

// requireGet は GET 以外を断る。
func (s *Server) requireGet(w http.ResponseWriter, r *http.Request) bool {
	return s.requireMethod(w, r, http.MethodGet, "GET で呼んでください")
}

// requirePost は POST 以外を断る。
func (s *Server) requirePost(w http.ResponseWriter, r *http.Request) bool {
	return s.requireMethod(w, r, http.MethodPost, "POST で呼んでください")
}

// operatorPage は GET 限定の運用者ページを処理する。運用者なら render を呼び、
// それ以外はログイン画面を返す。
func (s *Server) operatorPage(w http.ResponseWriter, r *http.Request, render func(http.ResponseWriter)) {
	if !s.requireGet(w, r) {
		return
	}
	kind, _ := s.authenticate(r)
	switch kind {
	case authOperator:
		render(w)
	case authNone:
		s.renderLogin(w, http.StatusUnauthorized)
	default:
		s.unauthorized(w)
	}
}

// renderHTML は HTML テンプレートを status で描画する。描画エラーは必ずログに残す。
func (s *Server) renderHTML(w http.ResponseWriter, status int, tmpl *template.Template, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := tmpl.Execute(w, data); err != nil {
		s.logf("HTML を描画できない (%s): %v", tmpl.Name(), err)
	}
}
