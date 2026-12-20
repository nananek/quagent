package notify

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
)

func TestNewBotValidation(t *testing.T) {
	base := BotConfig{Token: "t", ChannelID: "c"}
	if _, err := NewBot(BotConfig{ChannelID: "c"}); err == nil {
		t.Error("トークンが空なのに成功した")
	}
	if _, err := NewBot(BotConfig{Token: "t"}); err == nil {
		t.Error("channel_id が空なのに成功した")
	}
	for _, bad := range []string{
		"ftp://example.com/api/v10",
		"https://",
		"https://example.com/api/v10?x=1",
		"https://example.com/api/v10#frag",
		"https://user:pass@example.com/api/v10",
	} {
		if _, err := NewBot(BotConfig{Token: "t", ChannelID: "c", BaseURL: bad}); err == nil {
			t.Errorf("不正な base URL が通った: %q", bad)
		}
	}

	// 既定は本物の Discord API v10。
	b, err := NewBot(base)
	if err != nil {
		t.Fatal(err)
	}
	if b.BaseURL() != "https://discord.com/api/v10" {
		t.Errorf("既定の BaseURL = %q", b.BaseURL())
	}
	if b.ChannelID() != "c" {
		t.Errorf("ChannelID = %q", b.ChannelID())
	}

	// 明示したときだけ互換サービスの拠点になる (末尾の / は落とす)。
	b, err = NewBot(BotConfig{Token: "t", ChannelID: "c", BaseURL: " http://127.0.0.1:8080/api/v10/ "})
	if err != nil {
		t.Fatal(err)
	}
	if b.BaseURL() != "http://127.0.0.1:8080/api/v10" {
		t.Errorf("BaseURL = %q", b.BaseURL())
	}
}

func TestNormalizeGatewayURL(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"wss://gateway.discord.gg", "wss://gateway.discord.gg?encoding=json&v=10"},
		{"https://gateway.discord.gg/", "wss://gateway.discord.gg/?encoding=json&v=10"},
		{"ws://127.0.0.1:8080/gateway", "ws://127.0.0.1:8080/gateway?encoding=json&v=10"},
		{"ws://127.0.0.1:8080/gateway?v=10&encoding=json", "ws://127.0.0.1:8080/gateway?encoding=json&v=10"},
		{"ws://127.0.0.1:8080/gateway?v=9&encoding=etf", "ws://127.0.0.1:8080/gateway?encoding=etf&v=9"},
	}
	for _, tc := range cases {
		got, err := normalizeGatewayURL(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("normalizeGatewayURL(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "ftp://example.com", "://bad"} {
		if _, err := normalizeGatewayURL(bad); err == nil {
			t.Errorf("不正な Gateway URL が通った: %q", bad)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	if d := retryAfter(&http.Response{}, []byte(`{"retry_after":0.25}`)); d != 250*time.Millisecond {
		t.Errorf("JSON retry_after = %v", d)
	}
	h := http.Header{}
	h.Set("X-RateLimit-Reset-After", "1.5")
	if d := retryAfter(&http.Response{Header: h}, []byte(`{}`)); d != 1500*time.Millisecond {
		t.Errorf("header retry_after = %v", d)
	}
	if d := retryAfter(&http.Response{Header: h}, []byte(`{"retry_after":2}`)); d != 2*time.Second {
		t.Errorf("JSON 優先になっていない: %v", d)
	}
	if d := retryAfter(&http.Response{}, []byte(`{}`)); d != 0 {
		t.Errorf("無指定 = %v", d)
	}
}

func TestDoJSONRetries429AndAuthenticates(t *testing.T) {
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bot tok" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("User-Agent"); got != discordUserAgent {
			t.Errorf("User-Agent = %q", got)
		}
		if n := count.Add(1); n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"rate limited","retry_after":0.01}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"m1"}`))
	}))
	defer srv.Close()
	b, err := NewBot(BotConfig{Token: "tok", ChannelID: "c", BaseURL: srv.URL + "/api/v10", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, err := b.CreateMessage(ctx, map[string]any{"content": "x"})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	if id != "m1" || count.Load() != 2 {
		t.Errorf("id=%q count=%d", id, count.Load())
	}
}

type errTransport struct{}

func (errTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return nil, &url.Error{Op: "Post", URL: r.URL.String(), Err: errors.New("接続失敗")}
}

// TestInteractionCallbackRedactsToken は interaction callback のエラーに
// URL 内の interaction token を含めないことを確かめる。
func TestInteractionCallbackRedactsToken(t *testing.T) {
	const secretToken = "SECRET-INTERACTION-TOKEN-12345"
	b, err := NewBot(BotConfig{
		Token: "bot-token", ChannelID: "c", BaseURL: "http://127.0.0.1:1/api/v10",
		HTTPClient: &http.Client{Transport: errTransport{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = b.InteractionCallback(ctx, "inter-1", secretToken, map[string]any{"type": 6})
	if err == nil {
		t.Fatal("失敗するはずの callback が成功した")
	}
	if strings.Contains(err.Error(), secretToken) {
		t.Fatalf("エラーに interaction token が含まれている: %v", err)
	}
	if strings.Contains(err.Error(), "interactions/inter-1") {
		t.Fatalf("エラーに interaction URL が含まれている: %v", err)
	}
}

func TestParseCustomID(t *testing.T) {
	nonce, action, ok := parseCustomID(customID("abcdef0123456789", "a"))
	if !ok || nonce != "abcdef0123456789" || action != "a" {
		t.Fatalf("parseCustomID = %q %q %v", nonce, action, ok)
	}
	for _, bad := range []string{"", "qg:", "qg:abc", "qg:abc:aa", "qg::a", "xx:abc:a", "qg:abc:1"} {
		if _, _, ok := parseCustomID(bad); ok {
			t.Errorf("不正な custom_id が通った: %q", bad)
		}
	}
}

func TestModalAnswerStrictCustomID(t *testing.T) {
	in := Interaction{Data: InteractionData{
		Components: []InteractionRow{{Components: []InteractionComponent{
			{CustomID: "other", Value: "wrong"},
			{CustomID: "answer", Value: "  本番ですか？  "},
		}}},
	}}
	if got := modalAnswer(in); got != "本番ですか？" {
		t.Errorf("modalAnswer = %q", got)
	}
	// custom_id "answer" 以外の値や select の values では受け付けない。
	in = Interaction{Data: InteractionData{
		Values: []string{"values は使わない"},
		Components: []InteractionRow{{Components: []InteractionComponent{
			{CustomID: "other", Value: "wrong"},
		}}},
	}}
	if got := modalAnswer(in); got != "" {
		t.Errorf("別カスタム ID の値を受け付けた: %q", got)
	}
	if got := modalAnswer(Interaction{}); got != "" {
		t.Errorf("空のモーダル = %q", got)
	}
	// 上限を超える回答は切り詰める。
	long := strings.Repeat("あ", maxModalAnswerRunes+10)
	in.Data.Components = []InteractionRow{{Components: []InteractionComponent{{CustomID: "answer", Value: long}}}}
	if got := modalAnswer(in); len([]rune(got)) != maxModalAnswerRunes {
		t.Errorf("切り詰め後の長さ = %d", len([]rune(got)))
	}
}

func TestApprovalPayloadTruncatesAndSanitizes(t *testing.T) {
	longBody := strings.Repeat("あ", maxEmbedDescription+500) + "\x1b[2J"
	item := &workItem{
		msg: console.Msg{
			Type:   "prrequest",
			Repo:   "repo",
			Branch: "feat/x",
			Base:   "main",
			Title:  strings.Repeat("題", maxEmbedTitleRunes+10),
			Body:   longBody,
		},
		nonce: "0123456789abcdef",
	}
	p := buildMessagePayload(item)
	if len(p.Embeds) != 1 {
		t.Fatalf("embeds = %d", len(p.Embeds))
	}
	if n := len([]rune(p.Embeds[0].Title)); n > maxEmbedTitleRunes {
		t.Errorf("title の長さ = %d", n)
	}
	if n := len([]rune(p.Embeds[0].Description)); n > maxEmbedDescription {
		t.Errorf("description の長さ = %d", n)
	}
	if strings.ContainsRune(p.Embeds[0].Description, 0x1b) {
		t.Error("description に制御文字が残っている")
	}
	if len(p.Components) != 1 || len(p.Components[0].Components) != 2 {
		t.Errorf("PR 承認のボタン = %+v", p.Components)
	}

	// 決着済みはボタンを消し、結果を追記する。
	item.settled = true
	item.settleMsg = console.Msg{Type: "prrequest", Status: access.Denied}
	p = buildMessagePayload(item)
	if len(p.Components) != 0 {
		t.Errorf("決着後もボタンが残っている: %+v", p.Components)
	}
	if !strings.Contains(p.Embeds[0].Description, "**結果:** 拒否") {
		t.Errorf("結果が無い: %q", p.Embeds[0].Description)
	}
	if p.Embeds[0].Color != colorDeny {
		t.Errorf("色 = %#x", p.Embeds[0].Color)
	}

	// 質問できるのは接続先申請とヘッダ緩和だけ。
	if supportsQuestion("request") != true || supportsQuestion("relaxrequest") != true || supportsQuestion("prrequest") {
		t.Error("supportsQuestion が不正")
	}
	if len(buildButtons("request", "n")[0].Components) != 3 {
		t.Error("request に質問ボタンが無い")
	}
	if len(buildButtons("prrequest", "n")[0].Components) != 2 {
		t.Error("prrequest に質問ボタンが付いている")
	}
}
