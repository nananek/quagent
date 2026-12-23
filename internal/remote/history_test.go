package remote

import (
	"testing"
	"time"
)

func TestParseHistory(t *testing.T) {
	raw := "1700000000\tcd /work\n1700000001\tgit status\n1700000002\techo a\\nb\\tc\n\nbadline\n"
	entries := ParseHistory(raw)
	if len(entries) != 4 {
		t.Fatalf("entries = %d, want 4: %+v", len(entries), entries)
	}
	if !entries[0].At.Equal(time.Unix(1700000000, 0)) || entries[0].Command != "cd /work" {
		t.Errorf("entry[0] = %+v", entries[0])
	}
	if entries[2].Command != `echo a\nb\tc` {
		t.Errorf("entry[2].Command = %q", entries[2].Command)
	}
	if !entries[3].At.IsZero() || entries[3].Command != "badline" {
		t.Errorf("entry[3] = %+v", entries[3])
	}

	cases := []struct {
		name string
		raw  string
		want []HistoryEntry
	}{
		{
			name: "CRLF line ending",
			raw:  "1700000000\tcmd\r\n",
			want: []HistoryEntry{{At: time.Unix(1700000000, 0), Command: "cmd"}},
		},
		{
			name: "non-numeric prefix with tab keeps whole line",
			raw:  "abc\tdef",
			want: []HistoryEntry{{Command: "abc\tdef"}},
		},
		{
			name: "empty command after epoch is skipped",
			raw:  "1700000000\t",
			want: nil,
		},
		{
			name: "tab-only line becomes command",
			raw:  "\t",
			want: []HistoryEntry{{Command: "\t"}},
		},
		{
			name: "negative epoch",
			raw:  "-5\tcmd",
			want: []HistoryEntry{{At: time.Unix(-5, 0), Command: "cmd"}},
		},
		{
			name: "zero epoch is not zero time",
			raw:  "0\tcmd",
			want: []HistoryEntry{{At: time.Unix(0, 0), Command: "cmd"}},
		},
		{
			name: "multiple tabs split only on first",
			raw:  "1700000000\tcmd\twith\ttabs",
			want: []HistoryEntry{{At: time.Unix(1700000000, 0), Command: "cmd\twith\ttabs"}},
		},
		{
			name: "leading whitespace in epoch keeps whole line",
			raw:  " 1700000000\tcmd",
			want: []HistoryEntry{{Command: " 1700000000\tcmd"}},
		},
		{
			name: "no trailing newline still parses last line",
			raw:  "1700000000\tcmd",
			want: []HistoryEntry{{At: time.Unix(1700000000, 0), Command: "cmd"}},
		},
		{
			name: "empty input",
			raw:  "",
			want: nil,
		},
		{
			name: "newline only",
			raw:  "\n",
			want: nil,
		},
		{
			name: "carriage return only line is skipped",
			raw:  "\r",
			want: nil,
		},
		{
			name: "carriage return only line between entries is skipped",
			raw:  "1700000000\tcmd\n\r\n",
			want: []HistoryEntry{{At: time.Unix(1700000000, 0), Command: "cmd"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseHistory(tc.raw)
			if len(got) != len(tc.want) {
				t.Fatalf("entries = %d, want %d: %+v", len(got), len(tc.want), got)
			}
			for i, w := range tc.want {
				g := got[i]
				if g.Command != w.Command {
					t.Errorf("entry[%d].Command = %q, want %q", i, g.Command, w.Command)
				}
				if w.At.IsZero() {
					if !g.At.IsZero() {
						t.Errorf("entry[%d].At = %v, want zero", i, g.At)
					}
				} else if !g.At.Equal(w.At) {
					t.Errorf("entry[%d].At = %v, want %v", i, g.At, w.At)
				}
			}
		})
	}
}
