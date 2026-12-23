// Package notify はホスト側から Discord Bot API v10 と Gateway を扱う。
//
// Bot トークンはホスト側だけで使い、VM には渡さない。REST と Gateway の
// クライアントだけを提供し、承認の投稿・編集や interaction の振り分けは
// internal/notifyhub が行う。
package notify

import "github.com/nananek/quagent/internal/textutil"

func truncateRunes(s string, n int) string { return textutil.TruncateRunes(s, n, "…") }
