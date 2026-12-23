// Package randutil は乱数バイトを 16 進文字列にするヘルパを提供する。
package randutil

import (
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"time"
)

// RandomHex は n バイトの乱数を 16 進文字列で返す。乱数が取れないときは
// 現在時刻の 16 進表記にフォールバックする。
func RandomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}
