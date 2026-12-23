package config

import (
	"fmt"
	"strings"
	"time"

	"github.com/nananek/quagent/internal/access"
)

// ApprovalPolicy は承認待ちと再申請の時間設定。
// 未指定または空文字なら既定値 (どちらも 10 分) を使う。
type ApprovalPolicy struct {
	// DecisionTimeout は承認待ちのタイムアウト (Go の time.ParseDuration 形式)。
	// 範囲は 1m〜24h。
	DecisionTimeout string `json:"decision_timeout,omitempty"`
	// DenyCooldown は拒否またはタイムアウト後に同じドメインを再申請できない期間。
	// 範囲は 0s〜24h。0s の明示指定はクールダウン無効として扱う。
	DenyCooldown string `json:"deny_cooldown,omitempty"`
}

const (
	// DefaultDecisionTimeout は承認待ちタイムアウトの既定値。
	DefaultDecisionTimeout = access.DecisionTimeout
	// DefaultDenyCooldown は拒否・タイムアウト後の再申請禁止期間の既定値。
	DefaultDenyCooldown = access.DenyCooldown

	// MinDecisionTimeout と MaxDecisionTimeout は承認待ちタイムアウトの許容範囲。
	MinDecisionTimeout = access.MinDecisionTimeout
	MaxDecisionTimeout = access.MaxDecisionTimeout
	// MinDenyCooldown と MaxDenyCooldown は再申請禁止期間の許容範囲。
	MinDenyCooldown = access.MinDenyCooldown
	MaxDenyCooldown = access.MaxDenyCooldown
)

func parseApprovalDuration(field, raw string, def, min, max time.Duration) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return def, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("%s が不正です (%q): time.ParseDuration 形式で指定してください (例: 10m, 1h)", field, raw)
	}
	if d < min || d > max {
		return 0, fmt.Errorf("%s が範囲外です (%q): %s〜%s の範囲で指定してください", field, raw, min, max)
	}
	return d, nil
}

func (p *ApprovalPolicy) validate() error {
	if p == nil {
		return nil
	}
	if _, err := parseApprovalDuration("approval.decision_timeout", p.DecisionTimeout,
		DefaultDecisionTimeout, MinDecisionTimeout, MaxDecisionTimeout); err != nil {
		return err
	}
	if _, err := parseApprovalDuration("approval.deny_cooldown", p.DenyCooldown,
		DefaultDenyCooldown, MinDenyCooldown, MaxDenyCooldown); err != nil {
		return err
	}
	return nil
}

// DecisionTimeoutResolved は承認待ちタイムアウトを返す。未指定・空文字なら既定値。
func (p *ApprovalPolicy) DecisionTimeoutResolved() time.Duration {
	if p == nil {
		return DefaultDecisionTimeout
	}
	d, err := parseApprovalDuration("approval.decision_timeout", p.DecisionTimeout,
		DefaultDecisionTimeout, MinDecisionTimeout, MaxDecisionTimeout)
	if err != nil {
		return DefaultDecisionTimeout
	}
	return d
}

// DenyCooldownResolved は再申請禁止期間を返す。未指定・空文字なら既定値。
// 明示的な 0s は 0 を返す (クールダウン無効)。
func (p *ApprovalPolicy) DenyCooldownResolved() time.Duration {
	if p == nil {
		return DefaultDenyCooldown
	}
	d, err := parseApprovalDuration("approval.deny_cooldown", p.DenyCooldown,
		DefaultDenyCooldown, MinDenyCooldown, MaxDenyCooldown)
	if err != nil {
		return DefaultDenyCooldown
	}
	return d
}
