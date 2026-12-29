package proxycache

import (
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
)

var mavenRepoUpstreams = map[string]string{
	"google":  "https://dl.google.com/dl/android/maven2/",
	"central": "https://repo1.maven.org/maven2/",
	"plugins": "https://plugins.gradle.org/m2/",
	"flutter": "https://storage.googleapis.com/download.flutter.io/",
}

// parseMavenPath は /maven/<repo>/<path> を解析する。
func parseMavenPath(p string) (repo, relPath, upstreamBase string, ok bool) {
	if !strings.HasPrefix(p, "/maven/") {
		return "", "", "", false
	}
	rest := strings.TrimPrefix(p, "/maven/")
	idx := strings.IndexByte(rest, '/')
	if idx <= 0 || idx == len(rest)-1 {
		return "", "", "", false
	}
	repo = rest[:idx]
	relPath = rest[idx+1:]
	upstreamBase, exists := mavenRepoUpstreams[repo]
	if !exists || !safePkgRelPath(relPath) {
		return "", "", "", false
	}
	return repo, relPath, upstreamBase, true
}

func isMavenMetadata(relPath string) bool {
	base := strings.ToLower(path.Base(relPath))
	if base == "maven-metadata.xml" {
		return true
	}
	for _, suffix := range []string{".pom", ".module", ".sha1", ".sha256", ".md5", ".asc"} {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}
	return false
}

// parseMavenCoordinates は group/artifact/version/file の並びから Maven 座標を取り出す。
func parseMavenCoordinates(relPath string) (name, version string) {
	parts := strings.Split(strings.Trim(relPath, "/"), "/")
	if len(parts) >= 4 {
		group := strings.Join(parts[:len(parts)-3], ".")
		artifact := parts[len(parts)-3]
		version = parts[len(parts)-2]
		if group != "" && artifact != "" {
			return group + ":" + artifact, version
		}
	}
	base := parts[len(parts)-1]
	if len(parts) >= 2 && parts[len(parts)-2] != "" {
		return parts[len(parts)-2], ""
	}
	return base, ""
}

func setMavenContentType(w http.ResponseWriter, relPath string) {
	base := strings.ToLower(path.Base(relPath))
	switch {
	case strings.HasSuffix(base, ".pom"), strings.HasSuffix(base, ".xml"):
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	case strings.HasSuffix(base, ".module"), strings.HasSuffix(base, ".json"):
		w.Header().Set("Content-Type", "application/json")
	case strings.HasSuffix(base, ".jar"):
		w.Header().Set("Content-Type", "application/java-archive")
	case strings.HasSuffix(base, ".zip"):
		w.Header().Set("Content-Type", "application/zip")
	case strings.HasSuffix(base, ".sha1"), strings.HasSuffix(base, ".sha256"),
		strings.HasSuffix(base, ".md5"), strings.HasSuffix(base, ".asc"):
		w.Header().Set("Content-Type", "text/plain")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
	}
}

func (s *Server) handleMaven(w http.ResponseWriter, r *http.Request) {
	repo, relPath, upstreamBase, ok := parseMavenPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	cacheKey := repo + "/" + relPath

	// 1. キャッシュヒット確認 (承認不要)
	if has, size := s.storage.HasPkgFile("maven", cacheKey); has {
		f, _, err := s.storage.OpenPkgFile("maven", cacheKey)
		if err == nil {
			defer f.Close()
			setMavenContentType(w, relPath)
			w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = io.Copy(w, f)
			}
			return
		}
	}

	// 2. キャッシュミス: メタデータは参照許可、成果物は取得承認
	if s.batch != nil {
		if isMavenMetadata(relPath) {
			if err := s.batch.AllowMetadata("maven"); err != nil {
				http.Error(w, fmt.Sprintf("Forbidden: %v", err), http.StatusForbidden)
				return
			}
			s.batch.LogMetadata("maven", relPath)
		} else {
			name, version := parseMavenCoordinates(relPath)
			if err := s.batch.RequestApprovalItems("maven", []BatchItem{{
				Ecosystem: "maven",
				Name:      name,
				Version:   version,
			}}); err != nil {
				http.Error(w, fmt.Sprintf("Forbidden: %v", err), http.StatusForbidden)
				return
			}
		}
	}

	// 3. 上流からダウンロード
	upstreamURL := upstreamBase + relPath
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

	size, err := s.storage.SavePkgFile("maven", cacheKey, resp.Body)
	if err != nil {
		http.Error(w, fmt.Sprintf("Save error: %v", err), http.StatusInternalServerError)
		return
	}

	setMavenContentType(w, relPath)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		f, _, err := s.storage.OpenPkgFile("maven", cacheKey)
		if err == nil {
			defer f.Close()
			_, _ = io.Copy(w, f)
		}
	}
}
