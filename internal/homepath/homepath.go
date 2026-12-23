// Package homepath はホームディレクトリを表すパス展開を提供する。
package homepath

import (
	"os"
	"path/filepath"
	"strings"
)

// ExpandHome は先頭が ~/ のパスをホームディレクトリ配下に展開する。
func ExpandHome(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, rest)
	}
	return p
}
