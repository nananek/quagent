package gradlewrap

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeTestZip(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	files := []struct {
		name string
		mode os.FileMode
		body string
	}{
		{"gradle-8.7/bin/gradle", 0755, "#!/bin/sh\necho gradle\n"},
		{"gradle-8.7/lib/gradle-launcher.jar", 0644, "jar-bytes"},
	}
	for _, f := range files {
		h := &zip.FileHeader{Name: f.name, Method: zip.Deflate}
		h.SetMode(f.mode)
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, f.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDistributionHash(t *testing.T) {
	cases := []struct {
		url  string
		want string
	}{
		{"https://services.gradle.org/distributions/gradle-8.7-bin.zip", "bhs2wmbdwecv87pi65oeuq5iu"},
		{"https://services.gradle.org/distributions/gradle-8.10.2-all.zip", "7iv73wktx1xtkvlq19urqw1wm"},
	}
	for _, c := range cases {
		if got := DistributionHash(c.url); got != c.want {
			t.Errorf("DistributionHash(%q) = %q, want %q", c.url, got, c.want)
		}
	}
}

func TestParsePropertiesUnescapesURL(t *testing.T) {
	props := ParseProperties([]byte("distributionUrl=https\\://services.gradle.org/distributions/gradle-8.7-bin.zip\r\ndistributionSha256Sum = abc123\n"))
	if got := props["distributionUrl"]; got != "https://services.gradle.org/distributions/gradle-8.7-bin.zip" {
		t.Fatalf("distributionUrl = %q", got)
	}
	if got := props["distributionSha256Sum"]; got != "abc123" {
		t.Fatalf("distributionSha256Sum = %q", got)
	}
}

func TestExtractZip(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "gradle.zip")
	if err := os.WriteFile(zipPath, makeTestZip(t), 0644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "out")
	if err := ExtractZip(zipPath, dest); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "gradle-8.7", "lib", "gradle-launcher.jar"))
	if err != nil || string(got) != "jar-bytes" {
		t.Fatalf("extracted jar = %q, %v", got, err)
	}
	fi, err := os.Stat(filepath.Join(dest, "gradle-8.7", "bin", "gradle"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0111 == 0 {
		t.Fatalf("bin/gradle lost executable bit: %v", fi.Mode())
	}
}

func TestExtractZipRejectsTraversal(t *testing.T) {
	cases := []string{"../escape.txt", "a/../../x", "/abs/escape.txt"}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			zw := zip.NewWriter(&buf)
			w, err := zw.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.WriteString(w, "bad")
			_ = zw.Close()
			zipPath := filepath.Join(t.TempDir(), "bad.zip")
			if err := os.WriteFile(zipPath, buf.Bytes(), 0644); err != nil {
				t.Fatal(err)
			}
			if err := ExtractZip(zipPath, t.TempDir()); err == nil {
				t.Fatalf("zip slip を拒否しなかった: %q", name)
			}
		})
	}
}

func writeWrapperProps(t *testing.T, workRoot, content string) {
	t.Helper()
	dir := filepath.Join(workRoot, "gradle", "wrapper")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gradle-wrapper.properties"), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestPrefetchExtractsAndCreatesOK(t *testing.T) {
	zipBytes := makeTestZip(t)
	var gotPath string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write(zipBytes)
	}))
	defer ts.Close()

	workRoot := t.TempDir()
	gradleHome := t.TempDir()
	distURL := "https://services.gradle.org/distributions/gradle-8.7-bin.zip"
	sum := sha256.Sum256(zipBytes)
	writeWrapperProps(t, workRoot,
		"distributionUrl=https\\://services.gradle.org/distributions/gradle-8.7-bin.zip\n"+
			"distributionSha256Sum="+hex.EncodeToString(sum[:])+"\n")

	if err := Prefetch(Options{WorkRoot: workRoot, GradleUserHome: gradleHome, ProxyBase: ts.URL}); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/gradle/gradle-8.7-bin.zip" {
		t.Fatalf("requested path = %q", gotPath)
	}

	distDir := filepath.Join(gradleHome, "wrapper", "dists", "gradle-8.7-bin", DistributionHash(distURL))
	bin := filepath.Join(distDir, "gradle-8.7", "bin", "gradle")
	if _, err := os.Stat(bin); err != nil {
		t.Fatalf("展開されていない: %v", err)
	}
	if _, err := os.Stat(filepath.Join(distDir, "gradle-8.7-bin.zip.ok")); err != nil {
		t.Fatalf(".ok が無い: %v", err)
	}
	if _, err := os.Stat(filepath.Join(distDir, "gradle-8.7-bin.zip")); err != nil {
		t.Fatalf("zip が無い: %v", err)
	}
}

func TestPrefetchSHA256MismatchDoesNotPlace(t *testing.T) {
	zipBytes := makeTestZip(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(zipBytes)
	}))
	defer ts.Close()

	workRoot := t.TempDir()
	gradleHome := t.TempDir()
	distURL := "https://services.gradle.org/distributions/gradle-8.7-bin.zip"
	writeWrapperProps(t, workRoot,
		"distributionUrl=https\\://services.gradle.org/distributions/gradle-8.7-bin.zip\n"+
			"distributionSha256Sum="+strings.Repeat("0", 64)+"\n")

	err := Prefetch(Options{WorkRoot: workRoot, GradleUserHome: gradleHome, ProxyBase: ts.URL})
	if err == nil {
		t.Fatal("SHA-256 不一致なのに成功した")
	}
	distDir := filepath.Join(gradleHome, "wrapper", "dists", "gradle-8.7-bin", DistributionHash(distURL))
	if _, err := os.Stat(distDir); !os.IsNotExist(err) {
		t.Fatalf("不一致なのに配置された: %v", err)
	}
}
