// Package textutil は表示用の名前正規化と文字数切り詰めを提供する。
package textutil

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// NormalizeName は制御文字を除き、前後の空白を落とした名前を返す。空なら
// emptyErr、ルーン数が maxRunes を超えたら tooLongErr を返す。
func NormalizeName(name string, maxRunes int, emptyErr, tooLongErr error) (string, error) {
	var b strings.Builder
	for _, r := range name {
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	n := strings.TrimSpace(b.String())
	if n == "" {
		return "", emptyErr
	}
	if utf8.RuneCountInString(n) > maxRunes {
		return "", tooLongErr
	}
	return n, nil
}

// TruncateRunes は s を最大 n ルーンに切り、切ったら末尾に suffix を付ける。
func TruncateRunes(s string, n int, suffix string) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + suffix
}
