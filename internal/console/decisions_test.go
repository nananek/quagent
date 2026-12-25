package console

import (
	"reflect"
	"testing"

	"github.com/nananek/quagent/internal/access"
)

// TestDecisionOptionsFor は申請種別ごとの判断の選択肢 (並び順・ラベル・style
// 込み) と、申請でないメッセージでは nil になることを確かめる。
func TestDecisionOptionsFor(t *testing.T) {
	cases := []struct {
		name string
		msg  Msg
		want []DecisionOption
	}{
		{
			name: "request",
			msg:  Msg{Type: "request"},
			want: []DecisionOption{
				{Status: access.Approved, Kind: access.Once, Label: "今回だけ", Style: "primary"},
				{Status: access.Approved, Kind: access.Session, Label: "このセッション中"},
				{Status: access.Approved, Kind: access.Always, Label: "今後ずっと"},
				{Status: access.Denied, Label: "拒否", Style: "danger"},
				{Status: access.Question, Label: "質問"},
			},
		},
		{
			name: "relaxrequest",
			msg:  Msg{Type: "relaxrequest"},
			want: []DecisionOption{
				{Status: access.Approved, Kind: access.Once, Label: "許可", Style: "primary"},
				{Status: access.Approved, Kind: access.Session, Label: "このセッション中"},
				{Status: access.Denied, Label: "拒否", Style: "danger"},
				{Status: access.Question, Label: "質問"},
			},
		},
		{
			name: "prrequest",
			msg:  Msg{Type: "prrequest"},
			want: []DecisionOption{
				{Status: access.Approved, Label: "作成", Style: "primary"},
				{Status: access.Denied, Label: "中止", Style: "danger"},
				{Status: access.Question, Label: "質問"},
			},
		},
		{
			name: "dockerrequest",
			msg:  Msg{Type: "dockerrequest"},
			want: []DecisionOption{
				{Status: access.Approved, Label: "取得", Style: "primary"},
				{Status: access.Denied, Label: "拒否", Style: "danger"},
			},
		},
		{
			name: "batchrequest",
			msg:  Msg{Type: "batchrequest"},
			want: []DecisionOption{
				{Status: access.Approved, Kind: access.Once, Label: "取得", Style: "primary"},
				{Status: access.Approved, Kind: access.Session, Label: "この run 中まとめて許可"},
				{Status: access.Denied, Label: "拒否", Style: "danger"},
			},
		},
		{
			name: "batchrequest/metadata",
			msg:  Msg{Type: "batchrequest", BatchMetadata: true},
			want: []DecisionOption{
				{Status: access.Approved, Kind: access.Session, Label: "この run 中許可", Style: "primary"},
				{Status: access.Denied, Label: "拒否", Style: "danger"},
			},
		},
		{
			name: "clip",
			msg:  Msg{Type: "clip"},
			want: []DecisionOption{
				{Status: access.Approved, Label: "コピー", Style: "primary"},
				{Status: access.Denied, Label: "拒否", Style: "danger"},
			},
		},
		{
			name: "log",
			msg:  Msg{Type: "log"},
		},
		{
			name: "settled",
			msg:  Msg{Type: "settled"},
		},
		{
			name: "decide",
			msg:  Msg{Type: "decide"},
		},
		{
			name: "empty",
			msg:  Msg{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DecisionOptionsFor(tc.msg)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("DecisionOptionsFor(%+v) = %#v, want %#v", tc.msg, got, tc.want)
			}
		})
	}
}

// TestDecisionTypeFor は申請種別から判断メッセージの種別への対応を確かめる。
func TestDecisionTypeFor(t *testing.T) {
	cases := map[string]string{
		"request":       "decide",
		"relaxrequest":  "relaxdecide",
		"prrequest":     "prdecide",
		"dockerrequest": "dockerdecide",
		"batchrequest":  "batchdecide",
		"clip":          "clipdecide",
	}
	for reqType, want := range cases {
		got, ok := DecisionTypeFor(reqType)
		if !ok || got != want {
			t.Errorf("DecisionTypeFor(%q) = %q, %v, want %q, true", reqType, got, ok, want)
		}
	}
	if got, ok := DecisionTypeFor("log"); ok || got != "" {
		t.Errorf("DecisionTypeFor(\"log\") = %q, %v, want \"\", false", got, ok)
	}
}
