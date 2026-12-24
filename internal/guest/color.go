package guest

import (
	"os"
	"strings"

	"github.com/nananek/quagent/internal/theme"
)

// TerminalColors は端末が OSC 10/11/12 (前景・背景・カーソル色の問い合わせ) に
// 返す色。TUI はこれを使って自分の配色を端末の明暗に合わせる。値は xterm.js と同じ
// "rgb:RRRR/GGGG/BBBB" (各チャンネル 16 bit) で表す。
type TerminalColors struct {
	Foreground string
	Background string
	Cursor     string
}

// quagent hub のブラウザ UI と同じ配色 (internal/theme のパレットを参照する)。
var (
	colorsLight = colorsFromPalette(theme.Light.Terminal)
	colorsDark  = colorsFromPalette(theme.Dark.Terminal)
)

func colorsFromPalette(c theme.TerminalColors) *TerminalColors {
	return &TerminalColors{
		Foreground: theme.OSCRGB(c.Foreground),
		Background: theme.OSCRGB(c.Background),
		Cursor:     theme.OSCRGB(c.Cursor),
	}
}

// ThemeLight / ThemeDark は配色名。run が検出した端末の配色 (--theme) と、hub が
// 書き込むテーマファイルの値の両方で使う。
const (
	ThemeLight = "light"
	ThemeDark  = "dark"
)

// TerminalColorsForScheme は ThemeLight / ThemeDark の配色を返す。どちらでもなければ
// nil を返し、色問い合わせは素通しする (端末や tmux クライアントに任せる)。
func TerminalColorsForScheme(scheme string) *TerminalColors {
	switch scheme {
	case ThemeLight:
		return colorsLight
	case ThemeDark:
		return colorsDark
	}
	return nil
}

// ThemeFileScheme はテーマファイルを読んで配色 (light / dark) を返す。ファイルが無い、
// 読めない、値が不正のいずれでも "" を返す。テーマファイルは hub がブラウザの配色を
// 書き込むもので、__attach は run が検出した配色 (--theme) が無いときだけこれを読む。
func ThemeFileScheme(path string) string {
	if path == "" {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	switch s := strings.TrimSpace(string(b)); s {
	case ThemeLight, ThemeDark:
		return s
	default:
		return ""
	}
}

// replyColorQuery は OSC の本文 (例 "11;?") が色の問い合わせなら応答バイト列を返す。
// 問い合わせでなければ ok=false を返し、呼び出し側は素通しする。
func (c *TerminalColors) replyColorQuery(body string) (reply []byte, ok bool) {
	parts := strings.Split(body, ";")
	for i := 0; i+1 < len(parts); i += 2 {
		code, val := parts[i], parts[i+1]
		if val != "?" {
			return nil, false // 色の設定 (問い合わせ以外) は素通しする
		}
		var color string
		switch code {
		case "10":
			color = c.Foreground
		case "11":
			color = c.Background
		case "12":
			color = c.Cursor
		default:
			return nil, false
		}
		reply = append(reply, []byte("\x1b]"+code+";"+color+"\x1b\\")...)
	}
	if len(reply) == 0 {
		return nil, false
	}
	return reply, true
}
