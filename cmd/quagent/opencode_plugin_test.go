package main

import (
	"strings"
	"testing"

	"github.com/nananek/quagent/internal/sandbox"
)

func TestOpencodePluginHasToolFilter(t *testing.T) {
	for _, want := range []string{
		`ctx.tool.hook("execute.before"`,
		`ctx.tool.hook("execute.after"`,
		"PROTECTED_PATHS_FILE",
		"writeAllowed",
		"patchPaths",
		"isAncestorOfProtected",
		"form.created",
		"form.replied",
		"form.cancelled",
		"eventsURL",
		"eventsToken",
		`eventsURL + "/wait"`,
		"ctx.session.form.reply",
		"ctx.session.form.cancel",
	} {
		if !strings.Contains(opencodeProxyPlugin, want) {
			t.Errorf("opencodeProxyPlugin does not contain %q", want)
		}
	}
}

func TestProtectedPathsWriteFile(t *testing.T) {
	home := "/srv/agent-home"
	got, err := protectedPathsWriteFile(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"path: " + sandbox.ProtectedPathsConfigPath,
		"permissions: '0644'",
		`"home": "` + home + `"`,
		`.config/opencode`,
		`.ssh`,
		"proc_sensitive",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("protectedPathsWriteFile is missing %q: %s", want, got)
		}
	}
}
