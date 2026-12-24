package theme

import "testing"

func TestPaletteShape(t *testing.T) {
	for name, scheme := range map[string]Scheme{"light": Light, "dark": Dark} {
		if got := len(scheme.CSS); got != 19 {
			t.Errorf("%s の CSS 変数 = %d, want 19", name, got)
		}
		if got := len(scheme.Term); got == 0 {
			t.Errorf("%s の xterm テーマが空", name)
		}
		if scheme.Terminal.Foreground == "" || scheme.Terminal.Background == "" || scheme.Terminal.Cursor == "" {
			t.Errorf("%s の OSC 配色が欠けている: %+v", name, scheme.Terminal)
		}
	}
	wantDarkKeys := []string{"background", "foreground", "cursor"}
	if got := len(Dark.Term); got != len(wantDarkKeys) {
		t.Fatalf("dark の xterm キー数 = %d, want %d", got, len(wantDarkKeys))
	}
	for i, want := range wantDarkKeys {
		if Dark.Term[i].Name != want {
			t.Errorf("dark の xterm キー[%d] = %q, want %q", i, Dark.Term[i].Name, want)
		}
	}
}

func TestOSCRGB(t *testing.T) {
	for hex, want := range map[string]string{
		"#243a58": "rgb:2424/3a3a/5858",
		"#e6e6e6": "rgb:e6e6/e6e6/e6e6",
		"#000000": "rgb:0000/0000/0000",
	} {
		if got := OSCRGB(hex); got != want {
			t.Errorf("OSCRGB(%q) = %q, want %q", hex, got, want)
		}
	}
}
