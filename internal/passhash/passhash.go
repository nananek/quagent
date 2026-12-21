// Package passhash は運用者のパスワードを Argon2id の PHC 文字列として
// ハッシュ・検証する。平文は保存しない。
package passhash

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Cost は Argon2id のコストパラメータ。PHC 文字列に含めて保存するため、
// 将来変えても古いハッシュはそのパラメータで検証できる。
type Cost struct {
	MemoryKiB uint32
	Time      uint32
	Threads   uint8
}

// DefaultCost は現在の既定コスト。メモリ 64 MiB・反復 3・並列 2。
var DefaultCost = Cost{MemoryKiB: 64 * 1024, Time: 3, Threads: 2}

const (
	saltBytes = 16
	keyBytes  = 32

	minMemoryKiB = 8
	maxMemoryKiB = 1 << 20 // 1 GiB
	maxTime      = 100
	maxThreads   = 32
	minSaltBytes = 8
	maxSaltBytes = 64
	minKeyBytes  = 16
	maxKeyBytes  = 64
)

// Params は PHC 文字列から読み取ったパラメータ・ソルト・ハッシュ。
type Params struct {
	Cost Cost
	Salt []byte
	Key  []byte
}

func (c Cost) validate() error {
	if c.Time < 1 || c.Time > maxTime {
		return fmt.Errorf("反復回数が範囲外: %d", c.Time)
	}
	if c.Threads < 1 || c.Threads > maxThreads {
		return fmt.Errorf("並列度が範囲外: %d", c.Threads)
	}
	if c.MemoryKiB < minMemoryKiB || c.MemoryKiB > maxMemoryKiB {
		return fmt.Errorf("メモリが範囲外: %d KiB", c.MemoryKiB)
	}
	if uint64(c.MemoryKiB) < 8*uint64(c.Threads) {
		return fmt.Errorf("メモリが並列度に対して小さすぎる: %d KiB / %d", c.MemoryKiB, c.Threads)
	}
	return nil
}

// Hash は既定コストで Argon2id の PHC 文字列を作る。
func Hash(password string) (string, error) { return HashWithCost(password, DefaultCost) }

// HashWithCost は指定コストで Argon2id の PHC 文字列を作る。
func HashWithCost(password string, cost Cost) (string, error) {
	if err := cost.validate(); err != nil {
		return "", err
	}
	salt := make([]byte, saltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("ソルトを作れない: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, cost.Time, cost.MemoryKiB, cost.Threads, keyBytes)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, cost.MemoryKiB, cost.Time, cost.Threads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

// Parse は Argon2id の PHC 文字列を検証してパラメータを返す。
func Parse(encoded string) (Params, error) {
	if !strings.HasPrefix(encoded, "$argon2id$") {
		return Params{}, errors.New("Argon2id の PHC 文字列ではない")
	}
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return Params{}, errors.New("PHC 文字列の形式が不正")
	}
	if parts[2] != "v="+strconv.Itoa(argon2.Version) {
		return Params{}, fmt.Errorf("未対応の Argon2 バージョン: %q", parts[2])
	}
	kv := map[string]string{}
	for _, f := range strings.Split(parts[3], ",") {
		k, v, ok := strings.Cut(f, "=")
		if !ok || k == "" || v == "" {
			return Params{}, fmt.Errorf("パラメータが不正: %q", f)
		}
		if _, dup := kv[k]; dup {
			return Params{}, fmt.Errorf("パラメータが重複: %q", k)
		}
		kv[k] = v
	}
	if len(kv) != 3 {
		return Params{}, errors.New("m / t / p のいずれかが無い")
	}
	m, err := parseDecimal(kv["m"], 32)
	if err != nil {
		return Params{}, fmt.Errorf("m が不正: %w", err)
	}
	t, err := parseDecimal(kv["t"], 32)
	if err != nil {
		return Params{}, fmt.Errorf("t が不正: %w", err)
	}
	p, err := parseDecimal(kv["p"], 8)
	if err != nil {
		return Params{}, fmt.Errorf("p が不正: %w", err)
	}
	cost := Cost{MemoryKiB: uint32(m), Time: uint32(t), Threads: uint8(p)}
	if err := cost.validate(); err != nil {
		return Params{}, err
	}
	salt, err := base64.RawStdEncoding.Strict().DecodeString(parts[4])
	if err != nil {
		return Params{}, fmt.Errorf("ソルトの base64 が不正: %w", err)
	}
	if len(salt) < minSaltBytes || len(salt) > maxSaltBytes {
		return Params{}, fmt.Errorf("ソルトの長さが範囲外: %d", len(salt))
	}
	key, err := base64.RawStdEncoding.Strict().DecodeString(parts[5])
	if err != nil {
		return Params{}, fmt.Errorf("ハッシュの base64 が不正: %w", err)
	}
	if len(key) < minKeyBytes || len(key) > maxKeyBytes {
		return Params{}, fmt.Errorf("ハッシュの長さが範囲外: %d", len(key))
	}
	return Params{Cost: cost, Salt: salt, Key: key}, nil
}

// parseDecimal は符号・空白・先頭ゼロの無い十進数を読む。
func parseDecimal(s string, bitSize int) (uint64, error) {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return 0, errors.New("十進数ではない")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errors.New("十進数ではない")
		}
	}
	return strconv.ParseUint(s, 10, bitSize)
}

// Validate は PHC 文字列が対応する Argon2id の形式かを返す。
func Validate(encoded string) error {
	_, err := Parse(encoded)
	return err
}

// Verify はパスワードが PHC 文字列のハッシュに一致するかを定数時間で返す。
// 形式が不正なら false。
func Verify(encoded, password string) bool {
	p, err := Parse(encoded)
	if err != nil {
		return false
	}
	key := argon2.IDKey([]byte(password), p.Salt, p.Cost.Time, p.Cost.MemoryKiB, p.Cost.Threads, uint32(len(p.Key)))
	return subtle.ConstantTimeCompare(key, p.Key) == 1
}
