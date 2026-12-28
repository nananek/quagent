// Package gradlewrap は Gradle wrapper のディストリビューションをローカルキャッシュから
// 先取りし、$GRADLE_USER_HOME/wrapper/dists に展開して起動を短縮する。
package gradlewrap

import (
	"archive/zip"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// GuestCommand はゲスト内から prefetch を実行する隠しサブコマンド。
const GuestCommand = "__gradlewrap"

// Options は prefetch の設定。
type Options struct {
	WorkRoot       string
	GradleUserHome string
	ProxyBase      string
	Logf           func(string)
	Client         *http.Client
}

// DistributionHash は Gradle の PathAssembler と同じハッシュ文字列を返す。
// distributionUrl の MD5 を符号なし big-endian 整数とみなし、base36 で表す。
func DistributionHash(distributionURL string) string {
	sum := md5.Sum([]byte(distributionURL))
	n := new(big.Int).SetBytes(sum[:])
	return n.Text(36)
}

// ParseProperties は gradle-wrapper.properties の簡易パーサー。
// Java の .properties と同様に `\:` などのバックスラッシュエスケープを解く。
func ParseProperties(data []byte) map[string]string {
	props := make(map[string]string)
	for _, raw := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		line := strings.TrimLeft(raw, " \t\f")
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "!") {
			continue
		}
		key, val := splitPropertyLine(line)
		if key == "" {
			continue
		}
		props[unescapeProperty(key)] = unescapeProperty(val)
	}
	return props
}

func splitPropertyLine(line string) (key, val string) {
	escaped := false
	sep := -1
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if c == '=' || c == ':' || c == ' ' || c == '\t' || c == '\f' {
			sep = i
			break
		}
	}
	if sep < 0 {
		return line, ""
	}
	key = line[:sep]
	rest := strings.TrimLeft(line[sep:], " \t\f")
	if strings.HasPrefix(rest, "=") || strings.HasPrefix(rest, ":") {
		rest = strings.TrimLeft(rest[1:], " \t\f")
	}
	return key, rest
}

func unescapeProperty(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		i++
		if i >= len(s) {
			b.WriteByte('\\')
			break
		}
		switch s[i] {
		case 't':
			b.WriteByte('\t')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 'f':
			b.WriteByte('\f')
		case 'u':
			if i+4 < len(s) {
				var r rune
				if _, err := fmt.Sscanf(s[i+1:i+5], "%04x", &r); err == nil {
					b.WriteRune(r)
					i += 4
					continue
				}
			}
			b.WriteByte('u')
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// ExtractZip は zip を destDir に展開する。destDir の外へ出るパスは拒否する。
func ExtractZip(zipPath, destDir string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("zip を開けない: %w", err)
	}
	defer r.Close()

	if err := os.MkdirAll(destDir, 0755); err != nil {
		return err
	}
	base, err := filepath.Abs(destDir)
	if err != nil {
		return err
	}

	for _, f := range r.File {
		name := filepath.FromSlash(f.Name)
		clean := filepath.Clean(name)
		if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("zip に不正なパスが含まれる: %q", f.Name)
		}
		target := filepath.Join(base, clean)
		rel, err := filepath.Rel(base, target)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("zip の展開先が外へ出る: %q", f.Name)
		}

		mode := f.Mode()
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0755); err != nil {
				return err
			}
			continue
		}
		if !mode.IsRegular() {
			return fmt.Errorf("zip に通常ファイル以外が含まれる: %q", f.Name)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		perm := mode.Perm()
		if perm == 0 {
			perm = 0644
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
		if err != nil {
			rc.Close()
			return err
		}
		_, copyErr := io.Copy(out, rc)
		closeErr := out.Close()
		rc.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if err := os.Chmod(target, perm); err != nil {
			return err
		}
	}
	return nil
}

func findWrapperProperties(workRoot string) ([]string, error) {
	var found []string
	suffix := filepath.ToSlash(filepath.Join("gradle", "wrapper", "gradle-wrapper.properties"))
	err := filepath.WalkDir(workRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(filepath.ToSlash(p), "/"+suffix) {
			found = append(found, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(found)
	return found, nil
}

func zipNameFromDistributionURL(distributionURL string) (string, error) {
	u, err := url.Parse(distributionURL)
	if err != nil {
		return "", fmt.Errorf("distributionUrl が不正: %w", err)
	}
	name := path.Base(u.Path)
	if name == "." || name == "/" || name == "" {
		return "", fmt.Errorf("distributionUrl から zip 名を取れない: %q", distributionURL)
	}
	if !strings.HasSuffix(name, ".zip") {
		return "", fmt.Errorf("distributionUrl が .zip ではない: %q", name)
	}
	return name, nil
}

// Prefetch は workRoot 配下の gradle-wrapper.properties を探し、未配置のディストリビューションを
// ローカルプロキシから取得して Gradle のキャッシュ形式で展開する。
func Prefetch(opts Options) error {
	if opts.WorkRoot == "" {
		opts.WorkRoot = "/work"
	}
	if opts.GradleUserHome == "" {
		opts.GradleUserHome = defaultGradleUserHome()
	}
	if opts.ProxyBase == "" {
		opts.ProxyBase = defaultProxyBase()
	}
	opts.ProxyBase = strings.TrimRight(opts.ProxyBase, "/")
	logf := opts.Logf
	if logf == nil {
		logf = func(string) {}
	}
	if opts.Client == nil {
		opts.Client = &http.Client{Timeout: 15 * time.Minute}
	}

	propsFiles, err := findWrapperProperties(opts.WorkRoot)
	if err != nil {
		return err
	}
	if len(propsFiles) == 0 {
		logf("gradle-wrapper.properties が見つからない")
		return nil
	}

	var errs []error
	for _, propsPath := range propsFiles {
		if err := prefetchOne(propsPath, opts, logf); err != nil {
			logf(fmt.Sprintf("%s: %v", propsPath, err))
			errs = append(errs, fmt.Errorf("%s: %w", propsPath, err))
		}
	}
	return errors.Join(errs...)
}

func prefetchOne(propsPath string, opts Options, logf func(string)) error {
	data, err := os.ReadFile(propsPath)
	if err != nil {
		return err
	}
	props := ParseProperties(data)
	distURL := strings.TrimSpace(props["distributionUrl"])
	if distURL == "" {
		logf(fmt.Sprintf("%s: distributionUrl が無いので飛ばす", propsPath))
		return nil
	}
	zipName, err := zipNameFromDistributionURL(distURL)
	if err != nil {
		return err
	}
	distName := strings.TrimSuffix(zipName, ".zip")
	hash := DistributionHash(distURL)
	target := filepath.Join(opts.GradleUserHome, "wrapper", "dists", distName, hash)
	marker := filepath.Join(target, zipName+".ok")
	if _, err := os.Stat(marker); err == nil {
		logf(fmt.Sprintf("%s: 配置済み (%s)", propsPath, target))
		return nil
	}

	distsRoot := filepath.Join(opts.GradleUserHome, "wrapper", "dists")
	if err := os.MkdirAll(distsRoot, 0755); err != nil {
		return err
	}

	// 1. 一時ファイルへダウンロードして SHA-256 を検証する
	tmpZip, err := os.CreateTemp(distsRoot, ".gradlewrap-*.zip")
	if err != nil {
		return err
	}
	tmpZipPath := tmpZip.Name()
	defer os.Remove(tmpZipPath)
	if err := downloadToFile(opts.Client, opts.ProxyBase+"/gradle/"+url.PathEscape(zipName), tmpZip); err != nil {
		tmpZip.Close()
		return err
	}
	if err := tmpZip.Close(); err != nil {
		return err
	}
	if err := verifySHA256(tmpZipPath, props["distributionSha256Sum"]); err != nil {
		return err
	}

	// 2. 一時ディレクトリへ展開してからアトミックに配置する
	tmpDir, err := os.MkdirTemp(distsRoot, ".gradlewrap-*")
	if err != nil {
		return err
	}
	placed := false
	defer func() {
		if !placed {
			_ = os.RemoveAll(tmpDir)
		}
	}()
	if err := ExtractZip(tmpZipPath, tmpDir); err != nil {
		return err
	}
	if err := copyFile(tmpZipPath, filepath.Join(tmpDir, zipName), 0644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmpDir, zipName+".ok"), nil, 0644); err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}
	if err := os.RemoveAll(target); err != nil {
		return err
	}
	if err := os.Rename(tmpDir, target); err != nil {
		return err
	}
	placed = true
	logf(fmt.Sprintf("%s: 取得して配置した (%s)", propsPath, target))
	return nil
}

func downloadToFile(client *http.Client, downloadURL string, dst io.Writer) error {
	req, err := http.NewRequest(http.MethodGet, downloadURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("ダウンロード失敗 (%s): %w", downloadURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ダウンロード失敗 (%s): HTTP %d", downloadURL, resp.StatusCode)
	}
	_, err = io.Copy(dst, resp.Body)
	return err
}

func verifySHA256(zipPath, expected string) error {
	expected = strings.TrimSpace(expected)
	if expected == "" {
		return nil
	}
	f, err := os.Open(zipPath)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(actual, expected) {
		return fmt.Errorf("distributionSha256Sum 不一致: expected %s, got %s", expected, actual)
	}
	return nil
}

func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func defaultProxyBase() string {
	if v := strings.TrimSpace(os.Getenv("QUAGENT_PKG_PROXY")); v != "" {
		return v
	}
	return "http://127.0.0.1:51337"
}

func defaultGradleUserHome() string {
	if v := strings.TrimSpace(os.Getenv("GRADLE_USER_HOME")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "/home/agent/.gradle"
	}
	return filepath.Join(home, ".gradle")
}

// Run はゲストから実行する CLI の入口。
func Run(args []string) error {
	fs := flag.NewFlagSet("gradlewrap", flag.ContinueOnError)
	work := fs.String("work", "/work", "gradle-wrapper.properties を探すディレクトリ")
	gradleHome := fs.String("gradle-home", defaultGradleUserHome(), "GRADLE_USER_HOME")
	proxy := fs.String("proxy", defaultProxyBase(), "パッケージキャッシュのベース URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 && fs.Arg(0) != "" {
		*work = fs.Arg(0)
	}
	logger := log.New(os.Stderr, "gradlewrap: ", log.LstdFlags)
	return Prefetch(Options{
		WorkRoot:       *work,
		GradleUserHome: *gradleHome,
		ProxyBase:      *proxy,
		Logf:           func(s string) { logger.Println(s) },
	})
}
