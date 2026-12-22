package main

import (
	"testing"

	"github.com/nananek/quagent/internal/hub"
)

// TestHubRequestLaunchID は hub が起動した run の launch ID が環境変数から
// 登録内容へ伝わること、無い場合は空のままになることを確かめる。
func TestHubRequestLaunchID(t *testing.T) {
	t.Setenv(hub.LaunchIDEnv, "launch-0123abcd")
	req := hubRequest("quagent-r1", "/tmp/r1", "repo", "/repo", "opencode", true, "", "inst-1")
	if req.LaunchID != "launch-0123abcd" {
		t.Errorf("LaunchID = %q, want launch-0123abcd", req.LaunchID)
	}
	if !req.Remote {
		t.Errorf("Remote = false, want true")
	}

	t.Setenv(hub.LaunchIDEnv, "")
	req = hubRequest("quagent-r1", "/tmp/r1", "repo", "/repo", "opencode", false, "", "inst-1")
	if req.LaunchID != "" {
		t.Errorf("LaunchID = %q, want empty", req.LaunchID)
	}
}
