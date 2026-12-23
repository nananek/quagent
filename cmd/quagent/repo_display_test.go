package main

import (
	"testing"

	"github.com/nananek/quagent/internal/remoterepo"
)

func TestStripURLCredentials(t *testing.T) {
	cases := map[string]string{
		"https://github.com/nananek/quagent.git":         "https://github.com/nananek/quagent.git",
		"https://user:secret@github.com/nananek/q.git":   "https://github.com/nananek/q.git",
		"https://user@github.com/nananek/q.git":          "https://github.com/nananek/q.git",
		"git@github.com:nananek/quagent.git":             "git@github.com:nananek/quagent.git",
		"ssh://git@gitea.example.com/nananek/q.git":      "ssh://gitea.example.com/nananek/q.git",
		"/home/someone/repos/quagent":                    "/home/someone/repos/quagent",
		"https://github.com/nananek/q.git?x=a@b":         "https://github.com/nananek/q.git?x=a@b",
		"https://user:secret@github.com/nananek/q@2.git": "https://github.com/nananek/q@2.git",
	}
	for in, want := range cases {
		if got := remoterepo.StripURLCredentials(in); got != want {
			t.Errorf("StripURLCredentials(%q) = %q, want %q", in, got, want)
		}
	}
}
