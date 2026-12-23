package hub

import (
	"bytes"
	"html/template"
	"strings"
	"testing"
)

// TestHubNavAllScreens は全画面の共通ナビが同じ 5 リンクを同じ順で持ち、
// 現在位置の印が画面ごとにちょうど 1 つ付くことを確かめる。
func TestHubNavAllScreens(t *testing.T) {
	screens := []struct {
		name         string
		tmpl         *template.Template
		activeHref   string
		currentLabel string
	}{
		{name: "index", tmpl: indexTemplate, currentLabel: "端末"},
		{name: "sessions", tmpl: sessionListTemplate, activeHref: "/"},
		{name: "approvals", tmpl: approvalsTemplate, activeHref: "/approvals"},
		{name: "resources", tmpl: resourcesTemplate, activeHref: "/resources"},
		{name: "images", tmpl: imagesTemplate, activeHref: "/images"},
		{name: "settings", tmpl: settingsTemplate, activeHref: "/settings"},
		{name: "session_detail", tmpl: sessionDetailTemplate, currentLabel: "セッション"},
		{name: "startup", tmpl: startupTemplate, currentLabel: "起動ログ"},
	}
	links := []struct {
		href  string
		label string
	}{
		{href: "/", label: "セッション一覧"},
		{href: "/approvals", label: "承認待ち"},
		{href: "/resources", label: "リソース"},
		{href: "/images", label: "イメージ"},
		{href: "/settings", label: "設定"},
	}
	data := map[string]any{
		"Host":     "hub.example",
		"ID":       "r1",
		"Name":     "alpha",
		"Agent":    "opencode",
		"Remote":   "true",
		"Username": "operator",
		"Sessions": []map[string]string{
			{"ID": "r1", "Name": "alpha", "Href": "/sessions/r1", "Agent": "opencode", "Repo": "/repo/a"},
		},
	}

	for _, screen := range screens {
		t.Run(screen.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := screen.tmpl.Execute(&buf, data); err != nil {
				t.Fatalf("描画できない: %v", err)
			}
			html := buf.String()
			start := strings.Index(html, `<nav class="hub-nav"`)
			if start < 0 {
				t.Fatalf("ナビが無い:\n%s", html)
			}
			end := strings.Index(html[start:], "</nav>")
			if end < 0 {
				t.Fatalf("ナビが閉じられていない:\n%s", html[start:])
			}
			nav := html[start : start+end+len("</nav>")]

			if got := strings.Count(nav, "<a "); got != len(links) {
				t.Errorf("リンク数 = %d, want %d: %s", got, len(links), nav)
			}
			prev := -1
			for _, link := range links {
				anchor := `<a href="` + link.href + `">` + link.label + `</a>`
				if link.href == screen.activeHref {
					anchor = `<a href="` + link.href + `" class="active" aria-current="page">` + link.label + `</a>`
				}
				idx := strings.Index(nav, anchor)
				if idx < 0 {
					t.Errorf("ナビに %s が無い: %s", anchor, nav)
					continue
				}
				if idx <= prev {
					t.Errorf("ナビの並び順が違う (%s の位置 %d <= %d)", link.href, idx, prev)
				}
				prev = idx
			}

			if got := strings.Count(nav, `aria-current="page"`); got != 1 {
				t.Errorf("現在位置の印の数 = %d, want 1: %s", got, nav)
			}
			if screen.activeHref != "" {
				want := `<a href="` + screen.activeHref + `" class="active" aria-current="page"`
				if !strings.Contains(nav, want) {
					t.Errorf("現在位置のリンクが %s でない: %s", screen.activeHref, nav)
				}
				if strings.Contains(nav, `class="nav-current"`) {
					t.Errorf("リンク画面に nav-current が出ている: %s", nav)
				}
			} else {
				want := `<span class="nav-current" aria-current="page">` + screen.currentLabel + `</span>`
				if !strings.Contains(nav, want) {
					t.Errorf("現在地ラベルが %s でない: %s", want, nav)
				}
				if strings.Contains(nav, `class="active"`) {
					t.Errorf("現在地ラベル画面に active リンクが出ている: %s", nav)
				}
			}
		})
	}
}
