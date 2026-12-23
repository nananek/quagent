package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfigForTest(t *testing.T, body string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := Path()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestApprovalDefaults は設定が無いとき既定の 10 分になることを確かめる。
func TestApprovalDefaults(t *testing.T) {
	var nilPolicy *ApprovalPolicy
	if got := nilPolicy.DecisionTimeoutResolved(); got != 10*time.Minute {
		t.Errorf("nil DecisionTimeoutResolved = %s, want 10m", got)
	}
	if got := nilPolicy.DenyCooldownResolved(); got != 10*time.Minute {
		t.Errorf("nil DenyCooldownResolved = %s, want 10m", got)
	}

	writeConfigForTest(t, `{"notify_command":["true"]}`)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Approval != nil {
		t.Fatalf("approval が未設定なのに値がある: %+v", cfg.Approval)
	}
	if got := cfg.Approval.DecisionTimeoutResolved(); got != 10*time.Minute {
		t.Errorf("DecisionTimeoutResolved = %s, want 10m", got)
	}
	if got := cfg.Approval.DenyCooldownResolved(); got != 10*time.Minute {
		t.Errorf("DenyCooldownResolved = %s, want 10m", got)
	}
}

func TestApprovalResolvedFallbackOnInvalid(t *testing.T) {
	// validate を通らない直接構築でも、範囲外の値を採用せず既定値に戻る。
	p := &ApprovalPolicy{DecisionTimeout: "30s", DenyCooldown: "-1m"}
	if got := p.DecisionTimeoutResolved(); got != DefaultDecisionTimeout {
		t.Errorf("不正な DecisionTimeout が採用された: %s", got)
	}
	if got := p.DenyCooldownResolved(); got != DefaultDenyCooldown {
		t.Errorf("不正な DenyCooldown が採用された: %s", got)
	}
	p = &ApprovalPolicy{DecisionTimeout: "abc", DenyCooldown: "25h"}
	if got := p.DecisionTimeoutResolved(); got != DefaultDecisionTimeout {
		t.Errorf("構文不正な DecisionTimeout が採用された: %s", got)
	}
	if got := p.DenyCooldownResolved(); got != DefaultDenyCooldown {
		t.Errorf("範囲外の DenyCooldown が採用された: %s", got)
	}
}

func TestApprovalLoadValid(t *testing.T) {
	cases := []struct {
		name         string
		body         string
		wantDecision time.Duration
		wantCooldown time.Duration
	}{
		{
			name:         "未指定",
			body:         `{}`,
			wantDecision: 10 * time.Minute,
			wantCooldown: 10 * time.Minute,
		},
		{
			name:         "空オブジェクト",
			body:         `{"approval":{}}`,
			wantDecision: 10 * time.Minute,
			wantCooldown: 10 * time.Minute,
		},
		{
			name:         "空文字は既定",
			body:         `{"approval":{"decision_timeout":"","deny_cooldown":""}}`,
			wantDecision: 10 * time.Minute,
			wantCooldown: 10 * time.Minute,
		},
		{
			name:         "カスタム",
			body:         `{"approval":{"decision_timeout":"5m","deny_cooldown":"1h30m"}}`,
			wantDecision: 5 * time.Minute,
			wantCooldown: 90 * time.Minute,
		},
		{
			name:         "前後の空白を許す",
			body:         `{"approval":{"decision_timeout":" 2m ","deny_cooldown":" 45s "}}`,
			wantDecision: 2 * time.Minute,
			wantCooldown: 45 * time.Second,
		},
		{
			name:         "境界値",
			body:         `{"approval":{"decision_timeout":"1m","deny_cooldown":"0s"}}`,
			wantDecision: time.Minute,
			wantCooldown: 0,
		},
		{
			name:         "上限",
			body:         `{"approval":{"decision_timeout":"24h","deny_cooldown":"24h"}}`,
			wantDecision: 24 * time.Hour,
			wantCooldown: 24 * time.Hour,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writeConfigForTest(t, tc.body)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load(%s): %v", tc.body, err)
			}
			if got := cfg.Approval.DecisionTimeoutResolved(); got != tc.wantDecision {
				t.Errorf("DecisionTimeoutResolved = %s, want %s", got, tc.wantDecision)
			}
			if got := cfg.Approval.DenyCooldownResolved(); got != tc.wantCooldown {
				t.Errorf("DenyCooldownResolved = %s, want %s", got, tc.wantCooldown)
			}
		})
	}
}

func TestApprovalLoadInvalid(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantField string
	}{
		{
			name:      "decision_timeout 構文エラー",
			body:      `{"approval":{"decision_timeout":"ten-minutes"}}`,
			wantField: "approval.decision_timeout",
		},
		{
			name:      "decision_timeout 負値",
			body:      `{"approval":{"decision_timeout":"-1m"}}`,
			wantField: "approval.decision_timeout",
		},
		{
			name:      "decision_timeout 下限未満",
			body:      `{"approval":{"decision_timeout":"59s"}}`,
			wantField: "approval.decision_timeout",
		},
		{
			name:      "decision_timeout 上限超過",
			body:      `{"approval":{"decision_timeout":"24h1s"}}`,
			wantField: "approval.decision_timeout",
		},
		{
			name:      "deny_cooldown 構文エラー",
			body:      `{"approval":{"deny_cooldown":"1 week"}}`,
			wantField: "approval.deny_cooldown",
		},
		{
			name:      "deny_cooldown 負値",
			body:      `{"approval":{"deny_cooldown":"-1s"}}`,
			wantField: "approval.deny_cooldown",
		},
		{
			name:      "deny_cooldown 上限超過",
			body:      `{"approval":{"deny_cooldown":"24h1s"}}`,
			wantField: "approval.deny_cooldown",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writeConfigForTest(t, tc.body)
			_, err := Load()
			if err == nil {
				t.Fatalf("不正な設定が通った: %s", tc.body)
			}
			if !strings.Contains(err.Error(), tc.wantField) {
				t.Errorf("エラーに項目名 %q が無い: %v", tc.wantField, err)
			}
		})
	}
}
