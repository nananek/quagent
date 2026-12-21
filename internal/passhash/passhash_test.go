package passhash

import (
	"strings"
	"testing"
)

func TestHashVerifyDefault(t *testing.T) {
	h, err := Hash("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	const prefix = "$argon2id$v=19$m=65536,t=3,p=2$"
	if !strings.HasPrefix(h, prefix) {
		t.Fatalf("PHC 形式が既定パラメータではない: %q", h)
	}
	if strings.Contains(h, "correct horse") {
		t.Fatal("ハッシュに平文が含まれている")
	}
	p, err := Parse(h)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.Cost != DefaultCost || len(p.Salt) != saltBytes || len(p.Key) != keyBytes {
		t.Errorf("Parse 結果が一致しない: cost=%+v salt=%d key=%d", p.Cost, len(p.Salt), len(p.Key))
	}
	if !Verify(h, "correct horse battery staple") {
		t.Error("正しいパスワードで検証できない")
	}
	if Verify(h, "wrong") {
		t.Error("違うパスワードで検証できてしまう")
	}
	if Verify(h, "") {
		t.Error("空のパスワードで検証できてしまう")
	}
	// ソルトは毎回変わる。
	h2, err := Hash("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if h == h2 {
		t.Error("同じパスワードで同じハッシュになった (ソルトが固定されている)")
	}
	if !Verify(h2, "correct horse battery staple") {
		t.Error("2 つ目のハッシュを検証できない")
	}
}

func TestHashVerifyCustomCost(t *testing.T) {
	cost := Cost{MemoryKiB: 8 * 1024, Time: 1, Threads: 1}
	h, err := HashWithCost("secret", cost)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=8192,t=1,p=1$") {
		t.Errorf("PHC パラメータが指定コストになっていない: %q", h)
	}
	if !Verify(h, "secret") || Verify(h, "Secret") {
		t.Error("カスタムコストの検証がおかしい")
	}
}

func TestHashRejectsBadCost(t *testing.T) {
	for _, c := range []Cost{
		{MemoryKiB: 0, Time: 1, Threads: 1},
		{MemoryKiB: 8, Time: 0, Threads: 1},
		{MemoryKiB: 8, Time: 1, Threads: 0},
		{MemoryKiB: 8, Time: 1, Threads: 4}, // 8 KiB は 4 並列に足りない
		{MemoryKiB: maxMemoryKiB + 1, Time: 1, Threads: 1},
	} {
		if _, err := HashWithCost("x", c); err == nil {
			t.Errorf("不正なコストが通った: %+v", c)
		}
	}
}

func TestParseRejectsInvalid(t *testing.T) {
	valid, err := HashWithCost("pw", Cost{MemoryKiB: 8 * 1024, Time: 1, Threads: 1})
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(valid, "$")
	// ["", "argon2id", "v=19", "m=8192,t=1,p=1", salt, hash]
	for name, bad := range map[string]string{
		"空":       "",
		"平文":      "pw",
		"argon2i": strings.Replace(valid, "$argon2id$", "$argon2i$", 1),
		"バージョン違い": strings.Replace(valid, "$v=19$", "$v=16$", 1),
		"パラメータ不足": "$" + strings.Join(append(parts[1:3], parts[4:]...), "$"),
		"メモリ不足":   strings.Replace(valid, "m=8192", "m=1", 1),
		"先頭ゼロ":    strings.Replace(valid, "m=8192", "m=08192", 1),
		"ソルトが不正":  "$argon2id$v=19$m=8192,t=1,p=1$!!!$" + parts[5],
		"ハッシュが短い": "$argon2id$v=19$m=8192,t=1,p=1$" + parts[4] + "$AAAA",
		"末尾に余分":   valid + "$extra",
		"空白が混ざる":  valid + " ",
	} {
		if err := Validate(bad); err == nil {
			t.Errorf("%s: 不正な PHC が通った: %q", name, bad)
		}
		if Verify(bad, "pw") {
			t.Errorf("%s: 不正な PHC で検証が通った: %q", name, bad)
		}
	}
	if err := Validate(valid); err != nil {
		t.Errorf("正常な PHC が拒否された: %v", err)
	}
}
