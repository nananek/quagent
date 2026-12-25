package sandbox

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestProtectedPathsSpecMatchesSubboxMaskTargets(t *testing.T) {
	home := "/srv/agent-home"
	env := []string{
		"HOME=" + home,
		"XDG_STATE_HOME=/custom/state",
		"XDG_DATA_HOME=/custom/data",
		"XDG_CONFIG_HOME=/custom/config",
		"XDG_CACHE_HOME=/custom/cache",
		"OPENCODE_DB=/custom/db/secret.db",
		"OPENCODE_CONFIG=/custom/opencode.json",
		"OPENCODE_CONFIG_DIR=/custom/cfgdir",
	}
	spec := ProtectedPathsSpecFor(home)
	got, err := ExpandProtectedPaths(spec, env)
	if err != nil {
		t.Fatal(err)
	}
	gotSet := map[string]bool{}
	for _, p := range got {
		gotSet[p] = true
	}
	for _, target := range SensitiveMaskTargets(home, env) {
		if !gotSet[target.Path] {
			t.Errorf("protected paths spec is missing subbox mask target %q: %v", target.Path, got)
		}
	}
	// opencode ツールだけに追加する保護パス。
	for _, want := range []string{
		filepath.Join(home, ".ssh"),
	} {
		if !gotSet[want] {
			t.Errorf("protected paths spec is missing tool-only path %q: %v", want, got)
		}
	}
}

func TestProtectedPathsSpecDoesNotMaskSSHInSubbox(t *testing.T) {
	home := "/srv/agent-home"
	for _, target := range SensitiveMaskTargets(home, nil) {
		if target.Path == filepath.Join(home, ".ssh") {
			t.Errorf("subbox mask must not hide .ssh: %+v", target)
		}
	}
}

func TestSubboxMasksRemoteToken(t *testing.T) {
	home := "/srv/agent-home"
	want := filepath.Join(home, ".quagent", "remote-token")
	for _, target := range SensitiveMaskTargets(home, nil) {
		if target.Path == want {
			return
		}
	}
	t.Errorf("subbox mask must hide remote-token %q", want)
}

func TestProtectedPathsSpecJSON(t *testing.T) {
	const home = "/srv/agent-home"
	spec := ProtectedPathsSpecFor(home)
	b, err := spec.JSON()
	if err != nil {
		t.Fatal(err)
	}
	var round ProtectedPathsSpec
	if err := json.Unmarshal(b, &round); err != nil {
		t.Fatal(err)
	}
	if round.Version != ProtectedPathsVersion || round.Home != home {
		t.Errorf("round trip mismatch: %+v", round)
	}
	if len(round.Rules) == 0 || len(round.WriteRoots) == 0 {
		t.Errorf("rules / write_roots are empty: %+v", round)
	}
	for _, want := range []string{"environ", "mem", "fd", "root"} {
		found := false
		for _, p := range round.ProcSensitive {
			if p == want {
				found = true
			}
		}
		if !found {
			t.Errorf("proc_sensitive is missing %q: %v", want, round.ProcSensitive)
		}
	}
}
