package remote

import (
	"strconv"
	"strings"
	"time"
)

// HistoryFileName は run が作業ディレクトリ (remote.json と同じ場所) へ書き出す
// SSH コマンド履歴のスナップショットのファイル名。remote agent の上ペイン TUI と
// hub のセッション画面が読む。
const HistoryFileName = "remote-history.log"

// HistoryEntry は SSH コマンド履歴の 1 行分。At がゼロ値なら時刻なし。
type HistoryEntry struct {
	At      time.Time
	Command string
}

// ParseHistory はゲストの履歴ログ (epoch<TAB>command 行) を解釈する。
func ParseHistory(raw string) []HistoryEntry {
	var entries []HistoryEntry
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		var e HistoryEntry
		cmd := line
		if tsStr, rest, ok := strings.Cut(line, "\t"); ok {
			if sec, err := strconv.ParseInt(tsStr, 10, 64); err == nil {
				e.At = time.Unix(sec, 0)
				cmd = rest
			}
		}
		if cmd == "" {
			continue
		}
		e.Command = cmd
		entries = append(entries, e)
	}
	return entries
}
