package proxycache

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// parsePubPath は /pub/... を解析する。archive は /pub/api/archives/<pkg>-<version>.tar.gz。
func parsePubPath(p string) (action, relPath, pkgName, version string, ok bool) {
	if !strings.HasPrefix(p, "/pub/") {
		return "", "", "", "", false
	}
	relPath = strings.TrimPrefix(p, "/pub/")
	if relPath == "" || !safePkgRelPath(relPath) {
		return "", "", "", "", false
	}

	if strings.HasPrefix(relPath, "api/archives/") {
		if !strings.HasSuffix(relPath, ".tar.gz") {
			return "", "", "", "", false
		}
		filename := strings.TrimPrefix(relPath, "api/archives/")
		pkgName, version = parsePubArchiveName(filename)
		return "archive", relPath, pkgName, version, true
	}

	if strings.HasPrefix(relPath, "api/packages/") {
		rest := strings.TrimPrefix(relPath, "api/packages/")
		seg := strings.Split(rest, "/")[0]
		pkgName = seg
	}
	return "metadata", relPath, pkgName, "", true
}

func parsePubArchiveName(filename string) (pkgName, version string) {
	stem := strings.TrimSuffix(filename, ".tar.gz")
	// pub のパッケージ名は小文字のアンダースコア区切りでハイフンを含まないため、
	// 最初のハイフンが名前とバージョンの境界になる。
	if idx := strings.IndexByte(stem, '-'); idx > 0 {
		return stem[:idx], stem[idx+1:]
	}
	return stem, ""
}

func (s *Server) handlePub(w http.ResponseWriter, r *http.Request) {
	action, relPath, pkgName, version, ok := parsePubPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}

	switch action {
	case "metadata":
		s.handlePubMetadata(w, r, relPath, pkgName)
	case "archive":
		s.handlePubArchive(w, r, relPath, pkgName, version)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handlePubMetadata(w http.ResponseWriter, r *http.Request, relPath, pkgName string) {
	// 1. キャッシュヒット確認 (承認不要)。生の JSON を保存し、応答時に Host に合わせて書き換える。
	if has, _ := s.storage.HasPkgFile("pub", relPath); has {
		f, _, err := s.storage.OpenPkgFile("pub", relPath)
		if err == nil {
			defer f.Close()
			data, err := io.ReadAll(f)
			if err == nil {
				rewritten := rewritePubMetadata(data, r)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(rewritten)))
				w.WriteHeader(http.StatusOK)
				if r.Method != http.MethodHead {
					_, _ = w.Write(rewritten)
				}
				return
			}
		}
	}

	// 2. キャッシュミス: メタデータ参照の許可
	if s.batch != nil {
		if err := s.batch.AllowMetadata("pub"); err != nil {
			http.Error(w, fmt.Sprintf("Forbidden: %v", err), http.StatusForbidden)
			return
		}
		s.batch.LogMetadata("pub", pkgName)
	}

	// 3. 上流から取得して保存
	upstreamURL := "https://pub.dev/" + relPath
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

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, _ = s.storage.SavePkgFile("pub", relPath, bytes.NewReader(data))

	rewritten := rewritePubMetadata(data, r)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(rewritten)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(rewritten)
	}
}

func rewritePubMetadata(data []byte, r *http.Request) []byte {
	return bytes.ReplaceAll(data, []byte("https://pub.dev/"), []byte(requestProxyBase(r)+"/pub/"))
}

func (s *Server) handlePubArchive(w http.ResponseWriter, r *http.Request, relPath, pkgName, version string) {
	// 1. キャッシュヒット確認 (承認不要)
	if has, size := s.storage.HasPkgFile("pub", relPath); has {
		f, _, err := s.storage.OpenPkgFile("pub", relPath)
		if err == nil {
			defer f.Close()
			w.Header().Set("Content-Type", "application/gzip")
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
		if err := s.batch.RequestApprovalItems("pub", []BatchItem{{
			Ecosystem: "pub",
			Name:      pkgName,
			Version:   version,
		}}); err != nil {
			http.Error(w, fmt.Sprintf("Forbidden: %v", err), http.StatusForbidden)
			return
		}
	}

	// 3. 上流からダウンロード
	upstreamURL := "https://pub.dev/" + relPath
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

	size, err := s.storage.SavePkgFile("pub", relPath, resp.Body)
	if err != nil {
		http.Error(w, fmt.Sprintf("Save error: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		f, _, err := s.storage.OpenPkgFile("pub", relPath)
		if err == nil {
			defer f.Close()
			_, _ = io.Copy(w, f)
		}
	}
}
