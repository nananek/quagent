package guest

import (
	"reflect"
	"testing"
)

// このファイルのテストは DRY 項目 14 の第 1 段階として、OSC 10/11/12 の応答に
// 使う現状の配色を固定する。既存テストは背景 (OSC 11) の一部だけを見ていたため、
// 前景とカーソルを含む全フィールドと応答をここで固定する。

// TestTerminalColorsCharacterization はライトとダークの前景・背景・カーソルを
// 全件固定する。
func TestTerminalColorsCharacterization(t *testing.T) {
	want := map[string]TerminalColors{
		ThemeLight: {
			Foreground: "rgb:2424/3a3a/5858",
			Background: "rgb:f9f9/f8f8/f5f5",
			Cursor:     "rgb:9d9d/3e3e/6868",
		},
		ThemeDark: {
			Foreground: "rgb:e6e6/e6e6/e6e6",
			Background: "rgb:1111/1313/1a1a",
			Cursor:     "rgb:e6e6/e6e6/e6e6",
		},
	}
	for scheme, wantColors := range want {
		got := TerminalColorsForScheme(scheme)
		if got == nil {
			t.Fatalf("TerminalColorsForScheme(%q) が nil", scheme)
		}
		if !reflect.DeepEqual(*got, wantColors) {
			t.Errorf("TerminalColorsForScheme(%q) = %+v, want %+v", scheme, *got, wantColors)
		}
	}
}

// TestOSCColorReplyCharacterization は OSC 10/11/12 の前景・背景・カーソルの
// 応答バイト列をライトとダークの両方で固定する。
func TestOSCColorReplyCharacterization(t *testing.T) {
	want := map[string]string{
		ThemeLight: "\x1b]10;rgb:2424/3a3a/5858\x1b\\" +
			"\x1b]11;rgb:f9f9/f8f8/f5f5\x1b\\" +
			"\x1b]12;rgb:9d9d/3e3e/6868\x1b\\",
		ThemeDark: "\x1b]10;rgb:e6e6/e6e6/e6e6\x1b\\" +
			"\x1b]11;rgb:1111/1313/1a1a\x1b\\" +
			"\x1b]12;rgb:e6e6/e6e6/e6e6\x1b\\",
	}
	for scheme, wantReply := range want {
		c := TerminalColorsForScheme(scheme)
		if c == nil {
			t.Fatalf("TerminalColorsForScheme(%q) が nil", scheme)
		}
		got, ok := c.replyColorQuery("10;?;11;?;12;?")
		if !ok {
			t.Errorf("%s の OSC 10/11/12 問い合わせに応答しない", scheme)
			continue
		}
		if string(got) != wantReply {
			t.Errorf("%s の OSC 色応答 = %q, want %q", scheme, got, wantReply)
		}
	}
}
