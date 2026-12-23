package hub

import (
	"bytes"
	"html/template"
	"regexp"
	"strings"
	"testing"
)

// TestSessionDetailsDialogFields は端末画面とセッション詳細画面の
// セッション詳細ダイアログが同じ項目 ID と同じラベルを持つことを確かめる。
func TestSessionDetailsDialogFields(t *testing.T) {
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

	screens := []struct {
		name string
		tmpl *template.Template
	}{
		{name: "index", tmpl: indexTemplate},
		{name: "session_detail", tmpl: sessionDetailTemplate},
	}

	fieldsByScreen := make(map[string]map[string]string, len(screens))
	for _, screen := range screens {
		var buf bytes.Buffer
		if err := screen.tmpl.Execute(&buf, data); err != nil {
			t.Fatalf("%s: 描画できない: %v", screen.name, err)
		}
		fields := dialogFields(t, screen.name, buf.String())
		fieldsByScreen[screen.name] = fields
	}

	indexFields := fieldsByScreen["index"]
	detailFields := fieldsByScreen["session_detail"]

	if len(indexFields) != 12 {
		t.Errorf("index の項目数 = %d, want 12: %v", len(indexFields), indexFields)
	}
	if len(detailFields) != 12 {
		t.Errorf("session_detail の項目数 = %d, want 12: %v", len(detailFields), detailFields)
	}
	for id, indexLabel := range indexFields {
		detailLabel, ok := detailFields[id]
		if !ok {
			t.Errorf("session_detail に項目 %s が無い", id)
			continue
		}
		if detailLabel != indexLabel {
			t.Errorf("項目 %s のラベル = %q, want %q", id, detailLabel, indexLabel)
		}
	}
	for id := range detailFields {
		if _, ok := indexFields[id]; !ok {
			t.Errorf("index に項目 %s が無い", id)
		}
	}
}

var (
	detailDialogRe = regexp.MustCompile(`(?s)<dialog id="session-details-dialog".*?</dialog>`)
	detailListRe   = regexp.MustCompile(`(?s)<dl\b[^>]*>.*?</dl>`)
	detailItemRe   = regexp.MustCompile(`(?s)<dt>(.*?)</dt>\s*<dd id="([^"]+)">`)
)

// dialogFields は #session-details-dialog 内の <dl> から項目 ID とラベルの対応を返す。
func dialogFields(t *testing.T, screen, html string) map[string]string {
	t.Helper()
	dialog := detailDialogRe.FindString(html)
	if dialog == "" {
		t.Fatalf("%s: #session-details-dialog が無い:\n%s", screen, html)
	}
	fields := make(map[string]string)
	for _, list := range detailListRe.FindAllString(dialog, -1) {
		for _, item := range detailItemRe.FindAllStringSubmatch(list, -1) {
			id := item[2]
			if _, dup := fields[id]; dup {
				t.Errorf("%s: 項目 %s が重複している", screen, id)
			}
			fields[id] = strings.TrimSpace(item[1])
		}
	}
	return fields
}
