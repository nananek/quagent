package console

import (
	"strings"
	"testing"
)

func TestParseNoticeAnswerTypesAndOptions(t *testing.T) {
	inputs := []NoticeInput{
		{Key: "s", Label: "文字", Type: "string", Required: true, Options: []NoticeOption{{Label: "Alpha", Value: "alpha"}}},
		{Key: "f", Label: "自由", Type: "string", Custom: true, Options: []NoticeOption{{Label: "Alpha", Value: "alpha"}}},
		{Key: "m", Label: "複数", Type: "multiselect", Options: []NoticeOption{{Label: "One", Value: "one"}, {Label: "Two", Value: "two"}}},
		{Key: "b", Label: "真偽", Type: "boolean"},
		{Key: "n", Label: "数値", Type: "number"},
		{Key: "i", Label: "整数", Type: "integer"},
	}
	answer, errText := ParseNoticeAnswer(inputs, map[string]string{
		"s": " 1 ", "f": "other", "m": "1、two", "b": "はい", "n": "1.5", "i": "-3",
	})
	if errText != "" {
		t.Fatalf("ParseNoticeAnswer error: %s", errText)
	}
	if answer["s"] != "alpha" || answer["f"] != "other" || answer["b"] != true ||
		answer["n"] != 1.5 || answer["i"] != int64(-3) {
		t.Errorf("answer = %#v", answer)
	}
	if got, ok := answer["m"].([]string); !ok || len(got) != 2 || got[0] != "one" || got[1] != "two" {
		t.Errorf("multiselect = %#v", answer["m"])
	}

	for _, tc := range []struct {
		name string
		raw  map[string]string
		want string
	}{
		{"選択肢外", map[string]string{"s": "zzz", "f": "other", "m": "1", "b": "true", "n": "1", "i": "1"}, "選択肢"},
		{"数値でない", map[string]string{"s": "alpha", "f": "other", "m": "1", "b": "true", "n": "abc", "i": "1"}, "数値"},
		{"必須が空", map[string]string{"s": " ", "f": "other", "m": "1", "b": "true", "n": "1", "i": "1"}, "必須"},
		{"整数でない", map[string]string{"s": "alpha", "f": "other", "m": "1", "b": "true", "n": "1", "i": "1.5"}, "整数"},
	} {
		if _, msg := ParseNoticeAnswer(inputs, tc.raw); !strings.Contains(msg, tc.want) {
			t.Errorf("%s: エラー = %q, want %q", tc.name, msg, tc.want)
		}
	}
}

func TestParseNoticeAnswerLimitsAndOptional(t *testing.T) {
	long := strings.Repeat("あ", MaxNoticeAnswerRunes+10)
	answer, errText := ParseNoticeAnswer([]NoticeInput{{Key: "q", Type: "string"}}, map[string]string{"q": long})
	if errText != "" {
		t.Fatal(errText)
	}
	if got := len([]rune(answer["q"].(string))); got != MaxNoticeAnswerRunes {
		t.Errorf("切り詰め後 = %d runes, want %d", got, MaxNoticeAnswerRunes)
	}
	if answer, errText := ParseNoticeAnswer([]NoticeInput{{Key: "opt"}}, nil); errText != "" || len(answer) != 0 {
		t.Errorf("任意項目の空欄 = %#v err=%q", answer, errText)
	}
	if _, errText := ParseNoticeAnswer([]NoticeInput{{Key: "req", Required: true}}, nil); !strings.Contains(errText, "必須") {
		t.Errorf("必須項目のエラー = %q", errText)
	}
}

func TestNormalizeNoticeAnswer(t *testing.T) {
	inputs := []NoticeInput{
		{Key: "s", Type: "string", Options: []NoticeOption{{Label: "A", Value: "a"}}},
		{Key: "m", Type: "multiselect", Options: []NoticeOption{{Label: "One", Value: "one"}, {Label: "Two", Value: "two"}}},
		{Key: "b", Type: "boolean"},
		{Key: "i", Type: "integer"},
	}
	answer, errText := NormalizeNoticeAnswer(inputs, map[string]any{
		"s": "a", "m": []any{"one", "2"}, "b": true, "i": float64(-3),
	})
	if errText != "" {
		t.Fatal(errText)
	}
	if answer["s"] != "a" || answer["b"] != true || answer["i"] != int64(-3) {
		t.Errorf("answer = %#v", answer)
	}
	if got, ok := answer["m"].([]string); !ok || len(got) != 2 || got[0] != "one" || got[1] != "two" {
		t.Errorf("multiselect = %#v", answer["m"])
	}
	if _, errText := NormalizeNoticeAnswer(inputs, map[string]any{"s": "zzz"}); !strings.Contains(errText, "選択肢") {
		t.Errorf("不正値のエラー = %q", errText)
	}
}
