package hub

import "testing"

func TestBoundedLogAppendWithinLimit(t *testing.T) {
	l := newBoundedLog(8)
	l.Append([]byte("abcd"))
	l.Append([]byte("efgh"))
	if got := l.String(); got != "abcdefgh" {
		t.Fatalf("String() = %q, want %q", got, "abcdefgh")
	}
	if l.Truncated() {
		t.Fatal("Truncated() = true, want false")
	}
}

func TestBoundedLogAppendOverLimit(t *testing.T) {
	l := newBoundedLog(4)
	l.Append([]byte("abcdef"))
	if got := l.String(); got != "abcd" {
		t.Fatalf("String() = %q, want %q", got, "abcd")
	}
	if !l.Truncated() {
		t.Fatal("Truncated() = false, want true")
	}
	l.Append([]byte("x"))
	if got := l.String(); got != "abcd" {
		t.Fatalf("String() after full append = %q, want %q", got, "abcd")
	}
	if !l.Truncated() {
		t.Fatal("Truncated() = false after full append")
	}
}

func TestBoundedLogAppendAcrossCalls(t *testing.T) {
	l := newBoundedLog(5)
	l.Append([]byte("abc"))
	if l.Truncated() {
		t.Fatal("Truncated() = true before overflow")
	}
	l.Append([]byte("def"))
	if got := l.String(); got != "abcde" {
		t.Fatalf("String() = %q, want %q", got, "abcde")
	}
	if !l.Truncated() {
		t.Fatal("Truncated() = false after overflow")
	}
}

func TestBoundedLogAppendReturnsFalseWhenFull(t *testing.T) {
	l := newBoundedLog(4)
	if !l.Append([]byte("abcd")) {
		t.Fatal("Append() = false before full, want true")
	}
	if l.Append([]byte("x")) {
		t.Fatal("Append() = true after full, want false")
	}
	if !l.Truncated() {
		t.Fatal("Truncated() = false after full append")
	}
}
