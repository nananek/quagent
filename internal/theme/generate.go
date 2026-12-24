package theme

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
)

// 生成資産のファイル名。
const (
	GeneratedCSSName = "theme.css"
	GeneratedJSName  = "theme-data.js"
)

const generatedNotice = "このファイルは internal/theme のパレットから go generate で生成する。手で編集しない。"

// RenderCSS は hub のテーマ CSS (ダーク既定、明示ライト、auto 用ライトの 3 ブロック) を返す。
func RenderCSS() []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "/* %s */\n\n", generatedNotice)
	b.WriteString("/* 既定はダーク。`data-theme` 属性が無いときは prefers-color-scheme に追従し、\n")
	b.WriteString("   トグルボタンが付ける `data-theme=\"light|dark\"` で明示的に固定する。 */\n")
	b.WriteString(":root {\n  color-scheme: dark;\n")
	for _, v := range Dark.CSS {
		fmt.Fprintf(&b, "  %s: %s;\n", v.Name, v.Value)
	}
	b.WriteString("}\n\n")

	b.WriteString("/* Shirasagi — 白鷺の姫君を思わせるライト配色。白磁色の背景に深い藍・桜色・紅を重ねる。 */\n")
	b.WriteString(":root[data-theme=\"light\"] {\n  color-scheme: light;\n")
	for _, v := range Light.CSS {
		fmt.Fprintf(&b, "  %s: %s;\n", v.Name, v.Value)
	}
	b.WriteString("}\n\n")

	b.WriteString("/* システム追従 (auto)。トグルで固定していないときだけ明るい配色にする。 */\n")
	b.WriteString("@media (prefers-color-scheme: light) {\n  :root:not([data-theme]) {\n    color-scheme: light;\n")
	for _, v := range Light.CSS {
		fmt.Fprintf(&b, "    %s: %s;\n", v.Name, v.Value)
	}
	b.WriteString("  }\n}\n")
	return b.Bytes()
}

// RenderJS は xterm.js の配色を window.quagentTermThemes として公開する JS を返す。
// 各テーマにはスライスに含まれるキーだけを出力し、含まれないキーは未指定にする。
func RenderJS() []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "// %s\n", generatedNotice)
	b.WriteString("window.quagentTermThemes = {\n")
	for _, entry := range []struct {
		name   string
		colors []TermColor
	}{{"dark", Dark.Term}, {"light", Light.Term}} {
		fmt.Fprintf(&b, "  %s: {\n", entry.name)
		for _, c := range entry.colors {
			fmt.Fprintf(&b, "    %s: %q,\n", c.Name, c.Value)
		}
		b.WriteString("  },\n")
	}
	b.WriteString("};\n")
	return b.Bytes()
}

// WriteAssets は outDir に theme.css と theme-data.js を書き出す。
func WriteAssets(outDir string) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	files := []struct {
		name string
		data []byte
	}{
		{GeneratedCSSName, RenderCSS()},
		{GeneratedJSName, RenderJS()},
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(outDir, f.name), f.data, 0o644); err != nil {
			return err
		}
	}
	return nil
}
