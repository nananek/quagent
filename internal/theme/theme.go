// Package theme は hub のブラウザ UI とゲスト端末が共有する配色パレットを定義する。
// CSS 変数、xterm.js のテーマ、OSC 10/11/12 の応答色をここに集約し、hub の
// theme.css と theme-data.js は go generate でこのパレットから生成する。
package theme

// CSSVariable は CSS カスタムプロパティ 1 件。
type CSSVariable struct {
	Name  string
	Value string
}

// TermColor は xterm.js のテーマキー 1 件。スライスに含まれるキーだけを生成
// テーマへ出力するため、含まれないキーは未指定 (xterm.js の既定値) になる。
type TermColor struct {
	Name  string
	Value string
}

// TerminalColors は OSC 10/11/12 に返す前景・背景・カーソル色 (#rrggbb)。
type TerminalColors struct {
	Foreground string
	Background string
	Cursor     string
}

// Scheme は 1 つの配色 (light または dark) の全トークン。
type Scheme struct {
	CSS      []CSSVariable
	Term     []TermColor
	Terminal TerminalColors
}

// Light と Dark は配色の唯一の定義。
var (
	Light = Scheme{
		CSS: []CSSVariable{
			{"--bg", "#f9f8f5"},
			{"--fg", "#243a58"},
			{"--muted", "#617386"},
			{"--card", "#f9f8f5"},
			{"--line", "#b8ced2"},
			{"--accent", "#31547f"},
			{"--surface", "#eff5f5"},
			{"--tab-bg", "#dcebed"},
			{"--tab-fg", "#41556f"},
			{"--tab-active-bg", "#31547f"},
			{"--tab-active-fg", "#f9f8f5"},
			{"--btn-bg", "#eff5f5"},
			{"--btn-primary-fg", "#f9f8f5"},
			{"--code-bg", "#dcebed"},
			{"--danger-bg", "#f7e7ee"},
			{"--danger-line", "#9d3e68"},
			{"--danger-fg", "#9d3e68"},
			{"--ok", "#28705d"},
			{"--ng", "#9d3e68"},
		},
		Term: []TermColor{
			{"background", "#f9f8f5"},
			{"foreground", "#243a58"},
			{"cursor", "#9d3e68"},
			{"cursorAccent", "#f9f8f5"},
			{"selectionBackground", "#f0dce5"},
			{"selectionForeground", "#243a58"},
			{"black", "#243a58"},
			{"red", "#9d3e68"},
			{"green", "#28705d"},
			{"yellow", "#8c6b25"},
			{"blue", "#31547f"},
			{"magenta", "#76527e"},
			{"cyan", "#3e7580"},
			{"white", "#eff5f5"},
			{"brightBlack", "#617386"},
			{"brightRed", "#b6517b"},
			{"brightGreen", "#3c8873"},
			{"brightYellow", "#a88232"},
			{"brightBlue", "#4b6f9b"},
			{"brightMagenta", "#91699a"},
			{"brightCyan", "#59919b"},
			{"brightWhite", "#f9f8f5"},
		},
		Terminal: TerminalColors{
			Foreground: "#243a58",
			Background: "#f9f8f5",
			Cursor:     "#9d3e68",
		},
	}
	Dark = Scheme{
		CSS: []CSSVariable{
			{"--bg", "#11131a"},
			{"--fg", "#e6e6e6"},
			{"--muted", "#8b93a7"},
			{"--card", "#1b1f2a"},
			{"--line", "#2a3040"},
			{"--accent", "#5b8cff"},
			{"--surface", "#0e1016"},
			{"--tab-bg", "#161a24"},
			{"--tab-fg", "#8b93a7"},
			{"--tab-active-bg", "#5b8cff"},
			{"--tab-active-fg", "#ffffff"},
			{"--btn-bg", "#232a39"},
			{"--btn-primary-fg", "#ffffff"},
			{"--code-bg", "#000000"},
			{"--danger-bg", "#3a1f24"},
			{"--danger-line", "#5b2a31"},
			{"--danger-fg", "#e6e6e6"},
			{"--ok", "#4ade80"},
			{"--ng", "#f87171"},
		},
		Term: []TermColor{
			{"background", "#11131a"},
			{"foreground", "#e6e6e6"},
			{"cursor", "#e6e6e6"},
		},
		Terminal: TerminalColors{
			Foreground: "#e6e6e6",
			Background: "#11131a",
			Cursor:     "#e6e6e6",
		},
	}
)

// OSCRGB は #rrggbb を OSC の 16 bit 表記 rgb:RRRR/GGGG/BBBB に変換する。
func OSCRGB(hex string) string {
	if len(hex) != 7 || hex[0] != '#' {
		panic("theme: invalid hex color: " + hex)
	}
	r, g, b := hex[1:3], hex[3:5], hex[5:7]
	return "rgb:" + r + r + "/" + g + g + "/" + b + b
}
