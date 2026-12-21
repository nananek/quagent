package notify

import "testing"

func TestTruncateRunes(t *testing.T) {
	if got := truncateRunes("abcd", 10); got != "abcd" {
		t.Errorf("短い文字列はそのまま: %q", got)
	}
	got := truncateRunes("あいうえお", 3)
	if got != "あいう…" {
		t.Errorf("切り詰め: %q", got)
	}
}
