package proxycache

import (
	"fmt"
	"io"
	"net/http"
	"strings"
)

// parseGradlePath は /gradle/<name>.zip を解析する。
func parseGradlePath(p string) (zipName string, ok bool) {
	if !strings.HasPrefix(p, "/gradle/") {
		return "", false
	}
	name := strings.TrimPrefix(p, "/gradle/")
	if name == "" || !safePkgRelPath(name) || strings.Contains(name, "/") {
		return "", false
	}
	if !strings.HasSuffix(name, ".zip") || name == ".zip" {
		return "", false
	}
	return name, true
}

func (s *Server) handleGradle(w http.ResponseWriter, r *http.Request) {
	zipName, ok := parseGradlePath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}

	// 1. キャッシュヒット確認 (承認不要)
	if has, size := s.storage.HasPkgFile("gradle", zipName); has {
		f, _, err := s.storage.OpenPkgFile("gradle", zipName)
		if err == nil {
			defer f.Close()
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = io.Copy(w, f)
			}
			return
		}
	}

	// 2. キャッシュミス: 承認
	if s.batch != nil {
		if err := s.batch.RequestApprovalItems("gradle", []BatchItem{{
			Ecosystem: "gradle",
			Name:      zipName,
		}}); err != nil {
			http.Error(w, fmt.Sprintf("Forbidden: %v", err), http.StatusForbidden)
			return
		}
	}

	// 3. 上流からダウンロード
	upstreamURL := "https://services.gradle.org/distributions/" + zipName
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, upstreamURL, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	resp, err := s.client.Do(req)
	if err != nil {
		http.Error(w, fmt.Sprintf("Upstream error: %v", err), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return
	}

	size, err := s.storage.SavePkgFile("gradle", zipName, resp.Body)
	if err != nil {
		http.Error(w, fmt.Sprintf("Save error: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		f, _, err := s.storage.OpenPkgFile("gradle", zipName)
		if err == nil {
			defer f.Close()
			_, _ = io.Copy(w, f)
		}
	}
}
