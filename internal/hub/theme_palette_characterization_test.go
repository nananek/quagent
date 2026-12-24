package hub

import (
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// このファイルのテストは DRY 項目 14 の第 1 段階として、テーマ配色とテーマ
// ボタン UI の現状値を固定する。JS のテスト基盤がこのリポジトリに無いため、
// 配信される HTML/JS/CSS の本文を Go 側で検証する。ダークの端末カーソルは
// xterm.js の既定値に任せる現状 (TERM_THEMES.dark に cursor が無い) のまま固定する。

var pinnedThemeDarkCSS = map[string]string{
	"--bg":             "#11131a",
	"--fg":             "#e6e6e6",
	"--muted":          "#8b93a7",
	"--card":           "#1b1f2a",
	"--line":           "#2a3040",
	"--accent":         "#5b8cff",
	"--surface":        "#0e1016",
	"--tab-bg":         "#161a24",
	"--tab-fg":         "#8b93a7",
	"--tab-active-bg":  "#5b8cff",
	"--tab-active-fg":  "#ffffff",
	"--btn-bg":         "#232a39",
	"--btn-primary-fg": "#ffffff",
	"--code-bg":        "#000000",
	"--danger-bg":      "#3a1f24",
	"--danger-line":    "#5b2a31",
	"--danger-fg":      "#e6e6e6",
	"--ok":             "#4ade80",
	"--ng":             "#f87171",
}

var pinnedThemeLightCSS = map[string]string{
	"--bg":             "#f9f8f5",
	"--fg":             "#243a58",
	"--muted":          "#617386",
	"--card":           "#f9f8f5",
	"--line":           "#b8ced2",
	"--accent":         "#31547f",
	"--surface":        "#eff5f5",
	"--tab-bg":         "#dcebed",
	"--tab-fg":         "#41556f",
	"--tab-active-bg":  "#31547f",
	"--tab-active-fg":  "#f9f8f5",
	"--btn-bg":         "#eff5f5",
	"--btn-primary-fg": "#f9f8f5",
	"--code-bg":        "#dcebed",
	"--danger-bg":      "#f7e7ee",
	"--danger-line":    "#9d3e68",
	"--danger-fg":      "#9d3e68",
	"--ok":             "#28705d",
	"--ng":             "#9d3e68",
}

// extractCSSRuleBlock は selector + " {" から対応する "}" までのブロック本文を返す。
func extractCSSRuleBlock(t *testing.T, css, selector string) string {
	t.Helper()
	const marker = " {"
	start := strings.Index(css, selector+marker)
	if start < 0 {
		t.Fatalf("app.css に %q のブロックが無い", selector)
	}
	rest := css[start+len(selector)+len(marker):]
	end := strings.Index(rest, "}")
	if end < 0 {
		t.Fatalf("app.css の %q のブロックが閉じていない", selector)
	}
	return rest[:end]
}

// parseCSSVariables はブロック内のカスタムプロパティを読み取る。重複があれば失敗する。
func parseCSSVariables(t *testing.T, block string) map[string]string {
	t.Helper()
	vars := map[string]string{}
	for _, line := range strings.Split(block, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "--") {
			continue
		}
		line = strings.TrimSuffix(line, ";")
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			t.Fatalf("app.css の変数定義を読めない: %q", line)
		}
		name = strings.TrimSpace(name)
		if _, dup := vars[name]; dup {
			t.Errorf("app.css に %s が重複している", name)
		}
		vars[name] = strings.TrimSpace(value)
	}
	return vars
}

func assertCSSVariables(t *testing.T, label string, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s の変数数 = %d, want %d", label, len(got), len(want))
	}
	for name, wantValue := range want {
		if gotValue, ok := got[name]; !ok {
			t.Errorf("%s に %s が無い", label, name)
		} else if gotValue != wantValue {
			t.Errorf("%s の %s = %q, want %q", label, name, gotValue, wantValue)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("%s に想定外の変数 %s がある", label, name)
		}
	}
}

// TestThemePaletteCSSCharacterization は theme.css の 3 ブロック (ダーク既定、
// 明示ライト、auto 用ライト) の 19 変数を固定し、ライトの 2 ブロックが全件一致する
// ことも確認する。変数定義は app.css から分離済みであることも確認する。
func TestThemePaletteCSSCharacterization(t *testing.T) {
	css := readAsset(t, "assets/theme.css")
	dark := parseCSSVariables(t, extractCSSRuleBlock(t, css, ":root"))
	explicitLight := parseCSSVariables(t, extractCSSRuleBlock(t, css, `:root[data-theme="light"]`))
	autoLight := parseCSSVariables(t, extractCSSRuleBlock(t, css, ":root:not([data-theme])"))

	assertCSSVariables(t, "ダーク既定 (:root)", dark, pinnedThemeDarkCSS)
	assertCSSVariables(t, "明示ライト (:root[data-theme=\"light\"])", explicitLight, pinnedThemeLightCSS)
	assertCSSVariables(t, "auto ライト (:root:not([data-theme]))", autoLight, pinnedThemeLightCSS)
	if !reflect.DeepEqual(explicitLight, autoLight) {
		t.Errorf("明示ライトと auto ライトの変数が一致しない: %v != %v", explicitLight, autoLight)
	}

	appCSS := readAsset(t, "assets/app.css")
	for _, selector := range []string{":root {", `:root[data-theme="light"]`, ":root:not([data-theme])"} {
		if strings.Contains(appCSS, selector) {
			t.Errorf("app.css にテーマ定義ブロック %q が残っている", selector)
		}
	}
}

// parseJSObjectLiteralBody は marker で始まるオブジェクトリテラルの "{...}" の中身を返す。
// 文字列リテラル内の波括弧を数えないよう、引用符の状態を見ながら対応する "}" を探す。
func parseJSObjectLiteralBody(t *testing.T, src, marker string) string {
	t.Helper()
	start := strings.Index(src, marker)
	if start < 0 {
		t.Fatalf("JS に %q が無い", marker)
	}
	body := src[start+len(marker):]
	depth := 1
	var quote byte
	escaped := false
	for i := 0; i < len(body); i++ {
		c := body[i]
		if quote != 0 {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return body[:i]
			}
		}
	}
	t.Fatalf("JS の %q が閉じていない", marker)
	return ""
}

// parseJSFlatStringProperties は key: "value" の並びを読み取る。解釈できない
// 残りがあれば失敗し、余分なキーを見逃さない。
func parseJSFlatStringProperties(t *testing.T, body string) map[string]string {
	t.Helper()
	re := regexp.MustCompile(`(\w+)\s*:\s*"([^"]*)"`)
	out := map[string]string{}
	for _, m := range re.FindAllStringSubmatchIndex(body, -1) {
		key := body[m[2]:m[3]]
		val := body[m[4]:m[5]]
		if _, dup := out[key]; dup {
			t.Errorf("JS のオブジェクトに %s が重複している", key)
		}
		out[key] = val
	}
	left := re.ReplaceAllString(body, "")
	left = strings.ReplaceAll(left, ",", "")
	if strings.TrimSpace(left) != "" {
		t.Fatalf("JS のオブジェクトに解釈できない内容がある: %q", left)
	}
	return out
}

// parseJSNestedStringObjects は theme: { key: "value", ... } の形を読み取る。
func parseJSNestedStringObjects(t *testing.T, body string) map[string]map[string]string {
	t.Helper()
	re := regexp.MustCompile(`(?s)(\w+)\s*:\s*\{([^{}]*)\}`)
	out := map[string]map[string]string{}
	for _, m := range re.FindAllStringSubmatch(body, -1) {
		name := m[1]
		if _, dup := out[name]; dup {
			t.Errorf("JS のテーマ %s が重複している", name)
		}
		out[name] = parseJSFlatStringProperties(t, m[2])
	}
	left := re.ReplaceAllString(body, "")
	left = strings.ReplaceAll(left, ",", "")
	if strings.TrimSpace(left) != "" {
		t.Fatalf("JS のテーマ定義に解釈できない内容がある: %q", left)
	}
	return out
}

// TestTermThemesCharacterization は theme-data.js の window.quagentTermThemes について、
// ダーク 3 キー・ライト 22 キーの全キーと値を固定する。ダークは cursor を
// OSC 応答と同じ #e6e6e6 に揃え、残りのキーは未指定のまま固定する。
func TestTermThemesCharacterization(t *testing.T) {
	dataJS := readAsset(t, "assets/theme-data.js")
	body := parseJSObjectLiteralBody(t, dataJS, "window.quagentTermThemes = {")
	got := parseJSNestedStringObjects(t, body)

	want := map[string]map[string]string{
		"dark": {
			"background": "#11131a",
			"foreground": "#e6e6e6",
			"cursor":     "#e6e6e6",
		},
		"light": {
			"background":          "#f9f8f5",
			"foreground":          "#243a58",
			"cursor":              "#9d3e68",
			"cursorAccent":        "#f9f8f5",
			"selectionBackground": "#f0dce5",
			"selectionForeground": "#243a58",
			"black":               "#243a58",
			"red":                 "#9d3e68",
			"green":               "#28705d",
			"yellow":              "#8c6b25",
			"blue":                "#31547f",
			"magenta":             "#76527e",
			"cyan":                "#3e7580",
			"white":               "#eff5f5",
			"brightBlack":         "#617386",
			"brightRed":           "#b6517b",
			"brightGreen":         "#3c8873",
			"brightYellow":        "#a88232",
			"brightBlue":          "#4b6f9b",
			"brightMagenta":       "#91699a",
			"brightCyan":          "#59919b",
			"brightWhite":         "#f9f8f5",
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("TERM_THEMES = %#v, want %#v", got, want)
	}
	appJS := readAsset(t, "assets/app.js")
	if strings.Contains(appJS, "const TERM_THEMES = {") {
		t.Error("app.js に TERM_THEMES のリテラルが残っている")
	}
	if !strings.Contains(appJS, "window.quagentTermThemes") {
		t.Error("app.js が生成された window.quagentTermThemes を参照していない")
	}
}

// TestThemeUICharacterization は theme.js のモード順と THEME_UI の文言 (記号とラベル)
// を固定し、app.js / login.js に THEME_UI の複製が残っていないこと、両者が共通関数を
// 使っていることを確認する。
func TestThemeUICharacterization(t *testing.T) {
	themeJS := readAsset(t, "assets/theme.js")
	modesRE := regexp.MustCompile(`const MODES = \[([^\]]*)\]`)
	m := modesRE.FindStringSubmatch(themeJS)
	if m == nil {
		t.Fatal("theme.js に MODES の定義が無い")
	}
	var modes []string
	for _, q := range regexp.MustCompile(`"([^"]*)"`).FindAllStringSubmatch(m[1], -1) {
		modes = append(modes, q[1])
	}
	if want := []string{"auto", "light", "dark"}; !reflect.DeepEqual(modes, want) {
		t.Errorf("theme.js の MODES = %v, want %v", modes, want)
	}

	wantUI := map[string]map[string]string{
		"auto":  {"label": "◐", "title": "テーマ: システムに合わせる"},
		"light": {"label": "☀", "title": "テーマ: ライト"},
		"dark":  {"label": "☾", "title": "テーマ: ダーク"},
	}
	body := parseJSObjectLiteralBody(t, themeJS, "const THEME_UI = {")
	got := parseJSNestedStringObjects(t, body)
	if !reflect.DeepEqual(got, wantUI) {
		t.Errorf("theme.js の THEME_UI = %#v, want %#v", got, wantUI)
	}

	for _, file := range []string{"assets/app.js", "assets/login.js"} {
		src := readAsset(t, file)
		if strings.Contains(src, "const THEME_UI") {
			t.Errorf("%s に THEME_UI の定義が残っている", file)
		}
		for _, ui := range wantUI {
			if strings.Contains(src, ui["title"]) {
				t.Errorf("%s に THEME_UI の文言 %q が複製されている", file, ui["title"])
			}
		}
		if !strings.Contains(src, "initButton(") {
			t.Errorf("%s が theme.js の共通関数 initButton を使っていない", file)
		}
	}
	loginJS := readAsset(t, "assets/login.js")
	for _, want := range []string{"window.quagentTheme.initButton(", "document.getElementById(\"theme-toggle\")"} {
		if !strings.Contains(loginJS, want) {
			t.Errorf("login.js に %q が無い", want)
		}
	}
}

// TestThemeScriptLoadOrderCharacterization は partials.html の head 内で
// theme.js が同期読み込みされ、生成資産と既存資産が所定の順序で続くことを固定する。
func TestThemeScriptLoadOrderCharacterization(t *testing.T) {
	html := readAsset(t, "assets/partials.html")
	headStart := strings.Index(html, "<head>")
	headEnd := strings.Index(html, "</head>")
	if headStart < 0 || headEnd <= headStart {
		t.Fatal("partials.html に head が無い")
	}
	head := html[headStart:headEnd]

	for _, tc := range []struct {
		name   string
		re     *regexp.Regexp
		syncJS bool
	}{
		{"theme.js", regexp.MustCompile(`<script\b[^>]*\bsrc="/assets/theme\.js"[^>]*>`), true},
		{"theme-data.js", regexp.MustCompile(`<script\b[^>]*\bsrc="/assets/theme-data\.js"[^>]*>`), true},
		{"theme.css", regexp.MustCompile(`<link\b[^>]*\bhref="/assets/theme\.css"[^>]*>`), false},
		{"app.css", regexp.MustCompile(`<link\b[^>]*\bhref="/assets/app\.css"[^>]*>`), false},
	} {
		loc := tc.re.FindStringIndex(head)
		if loc == nil {
			t.Fatalf("head に %s が無い", tc.name)
		}
		if tc.syncJS {
			tag := head[loc[0]:loc[1]]
			for _, attr := range []string{"async", "defer", `type="module"`} {
				if strings.Contains(tag, attr) {
					t.Errorf("%s が同期読み込みではない (%s): %s", tc.name, attr, tag)
				}
			}
			if strings.Index(head[loc[1]:], "</script>") < 0 {
				t.Errorf("%s の script が閉じていない: %s", tc.name, tag)
			}
		}
		// 後続の資産より前に現れることを、上記の順序どおりに検索して確認する。
		head = head[loc[1]:]
	}
}
