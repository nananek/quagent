package notifyhub

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/notify"
)

func TestParseCustomID(t *testing.T) {
	const reqID = "0123456789abcdef0123456789abcdef"
	gotID, action, ok := parseCustomID(customID(reqID, "a"))
	if !ok || gotID != reqID || action != "a" {
		t.Fatalf("parseCustomID = %q %q %v", gotID, action, ok)
	}
	for _, act := range []string{"a", "s", "w", "d", "q", "m", "f"} {
		if _, a, ok := parseCustomID(customID(reqID, act)); !ok || a != act {
			t.Errorf("action %q が解釈できない", act)
		}
	}
	for _, bad := range []string{
		"", "qg:", "qg:abc:a", "qg:v2:", "qg:v2::a", "qg:v2:abc",
		"qg:v2:abc:aa", "qg:v2:abc:1", "xx:v2:abc:a", "qg:v2:abc def:a",
		"qg:v2:abc:def:a", "qg:v2:" + strings.Repeat("a", 65) + ":a",
	} {
		if _, _, ok := parseCustomID(bad); ok {
			t.Errorf("不正な custom_id が通った: %q", bad)
		}
	}
}

func TestModalAnswerStrictCustomID(t *testing.T) {
	in := notify.Interaction{Data: notify.InteractionData{
		Components: []notify.InteractionRow{{Components: []notify.InteractionComponent{
			{CustomID: "other", Value: "wrong"},
			{CustomID: "answer", Value: "  本番ですか？  "},
		}}},
	}}
	if got := modalAnswer(in); got != "本番ですか？" {
		t.Errorf("modalAnswer = %q", got)
	}
	in = notify.Interaction{Data: notify.InteractionData{
		Values: []string{"values は使わない"},
		Components: []notify.InteractionRow{{Components: []notify.InteractionComponent{
			{CustomID: "other", Value: "wrong"},
		}}},
	}}
	if got := modalAnswer(in); got != "" {
		t.Errorf("別カスタム ID の値を受け付けた: %q", got)
	}
	if got := modalAnswer(notify.Interaction{}); got != "" {
		t.Errorf("空のモーダル = %q", got)
	}
	long := strings.Repeat("あ", maxModalAnswerRunes+10)
	in.Data.Components = []notify.InteractionRow{{Components: []notify.InteractionComponent{{CustomID: "answer", Value: long}}}}
	if got := modalAnswer(in); len([]rune(got)) != maxModalAnswerRunes {
		t.Errorf("切り詰め後の長さ = %d", len([]rune(got)))
	}
}

func TestApprovalPayloadTruncatesAndSanitizes(t *testing.T) {
	longBody := strings.Repeat("あ", maxEmbedDescription+500) + "\x1b[2J"
	msg := console.Msg{
		Type:   "prrequest",
		Repo:   "repo",
		Branch: "feat/x",
		Base:   "main",
		Title:  strings.Repeat("題", maxEmbedTitleRunes+10),
		Body:   longBody,
	}
	p := buildMessagePayload("prrequest", msg, "req-id", false, console.Msg{})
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
	if strings.Count(p.Embeds[0].Description, "```")%2 != 0 {
		t.Errorf("description のコードブロックが閉じていない: %q", p.Embeds[0].Description)
	}
	if len(p.Components) != 1 || len(p.Components[0].Components) != 3 {
		t.Errorf("PR 承認のボタン = %+v", p.Components)
	}
	if got := p.Components[0].Components[0].CustomID; got != "qg:v2:req-id:a" {
		t.Errorf("custom_id = %q", got)
	}
	if got := p.Components[0].Components[2]; got.CustomID != "qg:v2:req-id:q" || got.Label != "質問" {
		t.Errorf("質問ボタン = %+v", got)
	}

	msg.Note = "回答です"
	prNote := renderApprovalBodyWithMeta(msg, approvalCardMeta{})
	if !strings.Contains(prNote, "**備考**\n回答です\n") {
		t.Errorf("PR の備考が本文に無い: %q", prNote)
	}

	p = buildMessagePayload("prrequest", msg, "req-id", true, console.Msg{Type: "prsettled", Status: access.Denied})
	if len(p.Components) != 0 {
		t.Errorf("決着後もボタンが残っている: %+v", p.Components)
	}
	if !strings.Contains(p.Embeds[0].Description, "**結果:** 拒否") {
		t.Errorf("結果が無い: %q", p.Embeds[0].Description)
	}
	if p.Embeds[0].Color != colorDeny {
		t.Errorf("色 = %#x", p.Embeds[0].Color)
	}
	if !supportsQuestion("request") || !supportsQuestion("relaxrequest") ||
		!supportsQuestion("prrequest") || !supportsQuestion("mcplaunch") || !supportsQuestion("mcpterminate") {
		t.Error("supportsQuestion が不正")
	}
}

// TestRenderApprovalBodyFormats は申請種別ごとの本文整形を確かめる。
func TestRenderApprovalBodyFormats(t *testing.T) {
	const deadline = int64(1760000000)
	const repoURL = "https://github.com/nananek/quagent"
	meta := approvalCardMeta{Repo: repoURL, DeadlineUnix: deadline}
	repoHead := "**リポジトリ**\n```\n" + repoURL + "\n```\n"

	request := renderApprovalBodyWithMeta(console.Msg{
		Type: "request", Domains: []string{"a.example.com", "b.example.com"}, Reason: "接続の理由",
	}, meta)
	if !strings.HasPrefix(request, repoHead) {
		t.Errorf("request の冒頭にリポジトリが無い: %q", request)
	}
	if !strings.Contains(request, "**ドメイン**\n```\na.example.com\nb.example.com\n```\n") {
		t.Errorf("ドメインが 1 行に 1 つ並んでいない: %q", request)
	}
	if strings.Contains(request, "a.example.com, b.example.com") || strings.Contains(request, "ドメイン:") {
		t.Errorf("ドメインが平文のカンマ区切りで残っている: %q", request)
	}
	if !strings.Contains(request, "**理由**\n接続の理由\n") {
		t.Errorf("理由の見出しが不正: %q", request)
	}
	if !strings.Contains(request, "**期限**\n<t:1760000000:R> (<t:1760000000:f>)\n") {
		t.Errorf("期限の時刻マークアップが不正: %q", request)
	}

	relax := renderApprovalBodyWithMeta(console.Msg{
		Type: "relaxrequest", RelaxHost: "api.example.com",
		RelaxHeaders: []string{"Authorization", "X-Trace"}, RelaxMethods: []string{"GET", "POST"},
		AllowBody: true, Reason: "認証するため",
	}, meta)
	for _, want := range []string{
		"**ホスト**\n```\napi.example.com\n```\n",
		"**ヘッダ**\n```\nAuthorization\nX-Trace\n```\n",
		"**メソッド**\n```\nGET\nPOST\n```\n",
		"**リクエスト本文**\n許可\n",
		"**理由**\n認証するため\n",
	} {
		if !strings.Contains(relax, want) {
			t.Errorf("relaxrequest に %q が無い: %q", want, relax)
		}
	}

	batch := renderApprovalBodyWithMeta(console.Msg{
		Type: "batchrequest", BatchEcosystem: "go",
		BatchItems: []console.BatchItem{{Ecosystem: "go", Name: "github.com/a/b", Version: "v1.0.0"}, {Ecosystem: "go", Name: "example.com/c", Version: "v2"}},
	}, meta)
	if !strings.Contains(batch, "**エコシステム**\n```\ngo\n```\n") {
		t.Errorf("batchrequest のエコシステムが不正: %q", batch)
	}
	if !strings.Contains(batch, "**パッケージ (2 件)**\n```\ngo github.com/a/b v1.0.0\ngo example.com/c v2\n```\n") {
		t.Errorf("batchrequest の項目が不正: %q", batch)
	}
	metaBatch := renderApprovalBodyWithMeta(console.Msg{
		Type: "batchrequest", BatchEcosystem: "npm", BatchMetadata: true,
	}, meta)
	if !strings.Contains(metaBatch, "**対象**\nパッケージのメタデータ参照\n") {
		t.Errorf("メタデータ参照の本文が不正: %q", metaBatch)
	}

	pr := renderApprovalBodyWithMeta(console.Msg{
		Type: "prrequest", Repo: "quagent", Branch: "feat/x", Base: "main", FromBranch: "existing-pr",
		Title: "PR の題", Body: "本文です", Draft: nil,
	}, meta)
	for _, want := range []string{
		"**対象リポジトリ**\n```\nquagent\n```\n",
		"**ブランチ**\n```\nfeat/x → main\n```\n",
		"**起動元ブランチ**\n```\nexisting-pr\n```\n",
		"**タイトル**\nPR の題\n",
		"**本文**\n本文です\n",
	} {
		if !strings.Contains(pr, want) {
			t.Errorf("prrequest に %q が無い: %q", want, pr)
		}
	}
	draft := true
	prDraft := renderApprovalBodyWithMeta(console.Msg{Type: "prrequest", Branch: "feat/x", Base: "main", Draft: &draft}, approvalCardMeta{Repo: repoURL})
	if !strings.Contains(prDraft, "**ドラフト**\n作成して維持\n") {
		t.Errorf("prrequest のドラフト表示が不正: %q", prDraft)
	}

	docker := renderApprovalBodyWithMeta(console.Msg{
		Type: "dockerrequest", DockerRegistry: "docker.io", DockerRepository: "library/golang", DockerReference: "1.27.5",
	}, meta)
	if !strings.Contains(docker, "**イメージ**\n```\ndocker.io/library/golang:1.27.5\n```\n") {
		t.Errorf("dockerrequest のイメージが不正: %q", docker)
	}

	clip := renderApprovalBodyWithMeta(console.Msg{Type: "clip", Size: 7, Text: "echo hi"}, meta)
	if !strings.Contains(clip, "**サイズ**\n7 バイト\n") || !strings.Contains(clip, "**プレビュー**\necho hi\n") {
		t.Errorf("clip の本文が不正: %q", clip)
	}
}

func TestRenderApprovalBodyRepoFallbackAndSettledDeadline(t *testing.T) {
	fallback := renderApprovalBodyWithMeta(console.Msg{Type: "request", Domains: []string{"x.example.com"}},
		approvalCardMeta{SessionID: "sess-1"})
	if !strings.Contains(fallback, "**リポジトリ**\n```\n未登録 (セッション: sess-1)\n```\n") {
		t.Errorf("repo 未登録時のフォールバックが不正: %q", fallback)
	}
	if got := renderApprovalBodyWithMeta(console.Msg{Type: "request", Domains: []string{"x.example.com"}}, approvalCardMeta{}); strings.Contains(got, "**リポジトリ**") {
		t.Errorf("識別情報が無いのにリポジトリ見出しが出た: %q", got)
	}

	const deadline = int64(1760000000)
	pending := buildMessagePayloadWithMeta("request", console.Msg{Type: "request", Domains: []string{"x.example.com"}},
		"req-id", false, console.Msg{}, approvalCardMeta{Repo: "owner/repo", DeadlineUnix: deadline})
	pendingDesc := embedDescription(t, pending)
	if !strings.Contains(pendingDesc, "<t:1760000000:R>") || !strings.Contains(pendingDesc, "<t:1760000000:f>") {
		t.Errorf("未決の期限に相対・絶対の両方が無い: %q", pendingDesc)
	}
	settled := buildMessagePayloadWithMeta("request", console.Msg{Type: "request", Domains: []string{"x.example.com"}},
		"req-id", true, console.Msg{Type: "settled", Status: access.Approved, Kind: access.Once},
		approvalCardMeta{Repo: "owner/repo", DeadlineUnix: deadline})
	settledDesc := embedDescription(t, settled)
	if strings.Contains(settledDesc, ":R>") {
		t.Errorf("決着後に相対時刻が残っている: %q", settledDesc)
	}
	if !strings.Contains(settledDesc, "<t:1760000000:f>") {
		t.Errorf("決着後の期限が絶対表示でない: %q", settledDesc)
	}
	if !strings.Contains(settledDesc, "**結果:** 承認 (今回のみ)") {
		t.Errorf("決着後の結果が消えた: %q", settledDesc)
	}
}

func TestTruncateRunesStrictClosesCodeFence(t *testing.T) {
	body := "**リポジトリ**\n```\nrepo\n```\n\n**ドメイン**\n```\n" +
		strings.Repeat("a.example.com\n", 200) + "```\n"
	for _, n := range []int{60, 100, 500} {
		got := truncateRunesStrict(body, n)
		if utf8.RuneCountInString(got) > n {
			t.Errorf("n=%d: 長さ %d が上限を超えた", n, utf8.RuneCountInString(got))
		}
		if strings.Count(got, "```")%2 != 0 {
			t.Errorf("n=%d: コードブロックが閉じていない: %q", n, got)
		}
		if !strings.HasSuffix(got, "…\n```") {
			t.Errorf("n=%d: 省略記号の後に閉じフェンスが無い: %q", n, got)
		}
	}
	if got := truncateRunesStrict(strings.Repeat("あ", 20), 5); got != "ああああ…" {
		t.Errorf("フェンスの無い切り詰め = %q", got)
	}
}

func TestHubShowsRegisteredRepoAndFallback(t *testing.T) {
	t.Run("登録した repo", func(t *testing.T) {
		const repoURL = "https://github.com/nananek/quagent"
		env, _ := startHubEnvWithSessionRepos(t, 1, []string{repoURL})
		if _, err := env.mgr.Submit([]string{"repo-card.example.com"}, "リポジトリ表示の確認"); err != nil {
			t.Fatal(err)
		}
		posted := env.f.waitPosted(t, 1)[0]
		desc := embedDescription(t, posted.Payload)
		if !strings.HasPrefix(desc, "**リポジトリ**\n```\n"+repoURL+"\n```\n") {
			t.Errorf("登録した repo が本文冒頭に無い: %q", desc)
		}
		if !strings.Contains(desc, "<t:") || !strings.Contains(desc, ":R>") {
			t.Errorf("期限の時刻マークアップが無い: %q", desc)
		}
	})

	t.Run("repo 未登録", func(t *testing.T) {
		env := startHubEnv(t)
		if _, err := env.mgr.Submit([]string{"fallback-card.example.com"}, "フォールバックの確認"); err != nil {
			t.Fatal(err)
		}
		posted := env.f.waitPosted(t, 1)[0]
		desc := embedDescription(t, posted.Payload)
		want := "**リポジトリ**\n```\n未登録 (セッション: " + env.bridge.SessionID() + ")\n```\n"
		if !strings.HasPrefix(desc, want) {
			t.Errorf("repo 未登録時の識別情報が冒頭に無い: %q", desc)
		}
	})

	t.Run("複数 repo", func(t *testing.T) {
		const repoA = "https://github.com/nananek/quagent"
		const repoB = "https://github.com/nananek/noticord"
		body := renderApprovalBodyWithMeta(console.Msg{
			Type: "request", Domains: []string{"multi.example.com"}, Reason: "複数 repo の確認",
		}, approvalCardMeta{Repo: repoA + "\n" + repoB, DeadlineUnix: 1760000000})
		want := "**リポジトリ**\n```\n" + repoA + "\n" + repoB + "\n```\n"
		if !strings.HasPrefix(body, want) {
			t.Errorf("複数 repo が 1 行 1 件で冒頭に無い: %q", body)
		}
	})
}

func TestApprovalCardOmissionAndSplit(t *testing.T) {
	const deadline = int64(1760000000)
	meta := approvalCardMeta{Repo: "https://github.com/nananek/quagent", DeadlineUnix: deadline}
	domains := make([]string, 300)
	for i := range domains {
		domains[i] = fmt.Sprintf("d%03d.example.com", i)
	}
	msg := console.Msg{Type: "request", Domains: domains, Reason: "長い承認カードの確認"}
	checkCard := func(t *testing.T, p discordMessagePayload) string {
		t.Helper()
		desc := embedDescription(t, p)
		if n := utf8.RuneCountInString(desc); n > maxEmbedDescription {
			t.Errorf("description の長さ = %d (上限 %d)", n, maxEmbedDescription)
		}
		if strings.Count(desc, "```")%2 != 0 {
			t.Errorf("コードブロックが閉じていない: %q", desc)
		}
		return desc
	}

	t.Run("既定は分割せず省略を明示する", func(t *testing.T) {
		payloads := buildMessagePayloadsWithMeta("request", msg, "req-id", false, console.Msg{}, meta, false)
		if len(payloads) != 1 {
			t.Fatalf("既定で分割された: %d 通", len(payloads))
		}
		desc := checkCard(t, payloads[0])
		if !strings.HasPrefix(desc, "**リポジトリ**\n```\n"+meta.Repo+"\n```\n") {
			t.Errorf("リポジトリが冒頭に無い: %q", desc)
		}
		if !strings.HasSuffix(desc, "…\n```") {
			t.Errorf("省略記号と閉じフェンスで終わっていない: %q", desc)
		}
		if strings.Contains(desc, splitContinuationHeading) {
			t.Errorf("続きの見出しが混ざっている: %q", desc)
		}
	})

	t.Run("分割オプションは続きへ分割する", func(t *testing.T) {
		payloads := buildMessagePayloadsWithMeta("request", msg, "req-id", false, console.Msg{}, meta, true)
		if len(payloads) < 2 || len(payloads) > maxCardMessages {
			t.Fatalf("分割数 = %d, want 2..%d", len(payloads), maxCardMessages)
		}
		first := checkCard(t, payloads[0])
		if !strings.HasPrefix(first, "**リポジトリ**\n```\n"+meta.Repo+"\n```\n") {
			t.Errorf("1 通目の冒頭にリポジトリが無い: %q", first)
		}
		if len(payloads[0].Components) == 0 {
			t.Error("1 通目にボタンが無い")
		}
		if strings.Contains(first, "…") {
			t.Errorf("分割できるのに省略された: %q", first)
		}
		for i, p := range payloads[1:] {
			desc := checkCard(t, p)
			if !strings.HasPrefix(desc, splitContinuationHeading) {
				t.Errorf("続き %d 通目に見出しが無い: %q", i+2, desc)
			}
			if len(p.Components) != 0 {
				t.Errorf("続き %d 通目にボタンが付いた: %+v", i+2, p.Components)
			}
			if strings.Contains(desc, "…") {
				t.Errorf("続き %d 通目で省略された: %q", i+2, desc)
			}
		}
		last := embedDescription(t, payloads[len(payloads)-1])
		if !strings.Contains(last, domains[len(domains)-1]) {
			t.Errorf("最後のドメインが末尾の通に無い: %q", last)
		}
	})

	t.Run("分割上限を超えた分は省略する", func(t *testing.T) {
		many := make([]string, 1500)
		for i := range many {
			many[i] = fmt.Sprintf("d%04d.example.com", i)
		}
		payloads := buildMessagePayloadsWithMeta("request",
			console.Msg{Type: "request", Domains: many, Reason: "上限超過"},
			"req-id", false, console.Msg{}, meta, true)
		if len(payloads) != maxCardMessages {
			t.Fatalf("分割数 = %d, want %d", len(payloads), maxCardMessages)
		}
		last := checkCard(t, payloads[len(payloads)-1])
		if !strings.HasSuffix(last, "…\n```") {
			t.Errorf("上限超過の最後で省略が明示されていない: %q", last)
		}
	})
}

func TestHubSplitLongCardsPostsContinuations(t *testing.T) {
	env, _ := startHubEnvSplit(t, 1)
	body := strings.Repeat("説明の行です。\n", 550) + "末尾の目印\n"
	done := make(chan error, 1)
	go func() {
		done <- env.srv.AskPR(console.PRInfo{
			Repo: "quagent", Branch: "feat/long", Base: "main", Title: "分割の確認", Body: body,
		})
	}()
	env.f.waitPosted(t, 2)
	msgs := env.f.postedMessages()
	if len(msgs) != 2 {
		t.Fatalf("分割投稿の通数 = %d, want 2", len(msgs))
	}
	for i, m := range msgs {
		desc := embedDescription(t, m.Payload)
		if n := utf8.RuneCountInString(desc); n > maxEmbedDescription {
			t.Errorf("%d 通目の長さ = %d", i+1, n)
		}
		if strings.Count(desc, "```")%2 != 0 {
			t.Errorf("%d 通目のコードブロックが閉じていない: %q", i+1, desc)
		}
		if i > 0 {
			if !strings.HasPrefix(desc, splitContinuationHeading) {
				t.Errorf("%d 通目に続きの見出しが無い: %q", i+1, desc)
			}
			if len(m.Payload.Components) != 0 {
				t.Errorf("%d 通目にボタンが付いた: %+v", i+1, m.Payload.Components)
			}
		}
	}
	last := embedDescription(t, msgs[1].Payload)
	if !strings.Contains(last, "末尾の目印") {
		t.Fatalf("続きの末尾に本文の最後が無い: %q", last)
	}

	// 決着時は 1 通目だけでなく続きのメッセージも編集して揃える。
	ids := buttonCustomIDs(t, msgs[0].Payload)
	env.f.button(t, "int-split-deny", "tok-split-deny", msgs[0].ID, ids["d"])
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("拒否したのに AskPR が成功した")
		}
	case <-time.After(8 * time.Second):
		t.Fatal("AskPR の決着を待っているがタイムアウト")
	}
	edited := env.f.waitEdit(t, msgs[0].ID, func(p discordMessagePayload) bool {
		return strings.Contains(embedDescription(t, p), "**結果:** 拒否")
	})
	if desc := embedDescription(t, edited); strings.Contains(desc, ":R>") {
		t.Errorf("決着後の 1 通目に相対時刻が残っている: %q", desc)
	}
	editedLast := env.f.waitEdit(t, msgs[1].ID, func(p discordMessagePayload) bool {
		desc := embedDescription(t, p)
		return strings.Contains(desc, "末尾の目印") && !strings.Contains(desc, ":R>")
	})
	if desc := embedDescription(t, editedLast); !strings.HasPrefix(desc, splitContinuationHeading) {
		t.Errorf("続きの編集で見出しが消えた: %q", desc)
	}
}

func TestBuildButtonsScopes(t *testing.T) {
	type wantButton struct {
		label  string
		action string
		style  int
	}
	cases := []struct {
		kind string
		want []wantButton
	}{
		{"request", []wantButton{
			{"承認（今回のみ）", "a", 3},
			{"承認（このセッション）", "s", 3},
			{"承認（以後確認しない）", "w", 1},
			{"拒否", "d", 4},
			{"質問", "q", 2},
		}},
		{"relaxrequest", []wantButton{
			{"承認（今回のみ）", "a", 3},
			{"承認（このセッション）", "s", 3},
			{"拒否", "d", 4},
			{"質問", "q", 2},
		}},
		{"batchrequest", []wantButton{
			{"承認（今回のみ）", "a", 3},
			{"承認（このセッション）", "s", 3},
			{"拒否", "d", 4},
		}},
		{"prrequest", []wantButton{
			{"承認", "a", 3},
			{"拒否", "d", 4},
			{"質問", "q", 2},
		}},
		{"dockerrequest", []wantButton{
			{"承認", "a", 3},
			{"拒否", "d", 4},
		}},
		{"clip", []wantButton{
			{"承認", "a", 3},
			{"拒否", "d", 4},
		}},
		{"mcplaunch", []wantButton{
			{"承認", "a", 3},
			{"拒否", "d", 4},
			{"質問", "q", 2},
		}},
		{"mcpterminate", []wantButton{
			{"承認", "a", 3},
			{"拒否", "d", 4},
			{"質問", "q", 2},
		}},
	}
	const reqID = "req-1"
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			rows := buildButtons(tc.kind, reqID)
			if len(rows) != 1 || rows[0].Type != 1 {
				t.Fatalf("action row が 1 行でない: %+v", rows)
			}
			got := rows[0].Components
			if len(got) > 5 {
				t.Errorf("1 行のボタンが 5 個を超えた: %d", len(got))
			}
			if len(got) != len(tc.want) {
				t.Fatalf("ボタン数 = %d, want %d: %+v", len(got), len(tc.want), got)
			}
			for i, w := range tc.want {
				b := got[i]
				if b.Type != 2 {
					t.Errorf("[%d] type = %d, want 2", i, b.Type)
				}
				if b.Label != w.label {
					t.Errorf("[%d] label = %q, want %q", i, b.Label, w.label)
				}
				if b.Style != w.style {
					t.Errorf("[%d] style = %d, want %d", i, b.Style, w.style)
				}
				if wantID := customID(reqID, w.action); b.CustomID != wantID {
					t.Errorf("[%d] custom_id = %q, want %q", i, b.CustomID, wantID)
				}
			}
		})
	}
}

func TestBuildButtonsBatchMetadata(t *testing.T) {
	const reqID = "req-1"
	rows := buildButtonsFor("batchrequest", reqID, true)
	if len(rows) != 1 || len(rows[0].Components) != 2 {
		t.Fatalf("メタデータ参照のボタン = %+v", rows)
	}
	want := []struct{ label, action string }{
		{"承認（このセッション）", "s"},
		{"拒否", "d"},
	}
	for i, w := range want {
		b := rows[0].Components[i]
		if b.Label != w.label || b.CustomID != customID(reqID, w.action) {
			t.Errorf("[%d] button = %+v, want label=%q action=%q", i, b, w.label, w.action)
		}
	}

	// メッセージ生成でもメタデータ参照カードは明示ボタンを使う。
	p := buildMessagePayload("batchrequest", console.Msg{
		Type: "batchrequest", BatchEcosystem: "npm", BatchMetadata: true,
	}, reqID, false, console.Msg{})
	if len(p.Components) != 1 || len(p.Components[0].Components) != 2 {
		t.Fatalf("メタデータ参照の payload ボタン = %+v", p.Components)
	}
	if got := p.Components[0].Components[0].CustomID; got != customID(reqID, "s") {
		t.Errorf("先頭ボタンの custom_id = %q", got)
	}
}

func TestDecisionForButtonScopes(t *testing.T) {
	type want struct {
		typ    string
		status access.Status
		kind   access.Kind
		ok     bool
	}
	cases := []struct {
		kind   string
		action string
		want   want
	}{
		{"request", "a", want{"decide", access.Approved, access.Once, true}},
		{"request", "s", want{"decide", access.Approved, access.Session, true}},
		{"request", "w", want{"decide", access.Approved, access.Always, true}},
		{"request", "d", want{"decide", access.Denied, "", true}},
		{"relaxrequest", "a", want{"relaxdecide", access.Approved, access.Once, true}},
		{"relaxrequest", "s", want{"relaxdecide", access.Approved, access.Session, true}},
		{"relaxrequest", "w", want{"", "", "", false}},
		{"relaxrequest", "d", want{"relaxdecide", access.Denied, "", true}},
		{"batchrequest", "a", want{"batchdecide", access.Approved, access.Once, true}},
		{"batchrequest", "s", want{"batchdecide", access.Approved, access.Session, true}},
		{"batchrequest", "w", want{"", "", "", false}},
		{"batchrequest", "d", want{"batchdecide", access.Denied, "", true}},
		{"prrequest", "a", want{"prdecide", access.Approved, "", true}},
		{"prrequest", "s", want{"", "", "", false}},
		{"prrequest", "d", want{"prdecide", access.Denied, "", true}},
		{"dockerrequest", "a", want{"dockerdecide", access.Approved, "", true}},
		{"dockerrequest", "s", want{"", "", "", false}},
		{"dockerrequest", "d", want{"dockerdecide", access.Denied, "", true}},
		{"clip", "a", want{"clipdecide", access.Approved, "", true}},
		{"clip", "w", want{"", "", "", false}},
		{"clip", "d", want{"clipdecide", access.Denied, "", true}},
		{"request", "q", want{"", "", "", false}},
		{"unknown", "a", want{"", "", "", false}},
	}
	const id = 42
	const revision = 7
	for _, tc := range cases {
		t.Run(tc.kind+"/"+tc.action, func(t *testing.T) {
			msg, ok := decisionForButton(tc.kind, id, tc.action, revision)
			if ok != tc.want.ok {
				t.Fatalf("ok = %v, want %v (msg=%+v)", ok, tc.want.ok, msg)
			}
			if !ok {
				return
			}
			if msg.Type != tc.want.typ || msg.ID != id || msg.Status != tc.want.status || msg.Kind != tc.want.kind {
				t.Errorf("msg = %+v, want type=%q id=%d status=%q kind=%q", msg, tc.want.typ, id, tc.want.status, tc.want.kind)
			}
			if tc.kind == "batchrequest" && msg.BatchRevision != revision {
				t.Errorf("BatchRevision = %d, want %d", msg.BatchRevision, revision)
			}
		})
	}
}

func TestSettledResultShowsApprovalScope(t *testing.T) {
	cases := []struct {
		kind string
		m    console.Msg
		want string
	}{
		{"request", console.Msg{Status: access.Approved, Kind: access.Once}, "承認 (今回のみ)"},
		{"request", console.Msg{Status: access.Approved, Kind: access.Session}, "承認 (このセッション)"},
		{"request", console.Msg{Status: access.Approved, Kind: access.Always}, "承認 (以後確認しない)"},
		{"relaxrequest", console.Msg{Status: access.Approved, Kind: access.Session}, "承認 (このセッション)"},
		{"batchrequest", console.Msg{Status: access.Approved, Kind: access.Once}, "承認 (今回のみ)"},
		{"batchrequest", console.Msg{Status: access.Approved, Kind: access.Session}, "承認 (このセッション)"},
		{"prrequest", console.Msg{Status: access.Approved}, "承認"},
		{"dockerrequest", console.Msg{Status: access.Approved}, "承認"},
		{"clip", console.Msg{Status: access.Approved}, "承認"},
	}
	for _, tc := range cases {
		got, color := settledResult(tc.kind, tc.m)
		if got != tc.want {
			t.Errorf("%s %q: settledResult = %q, want %q", tc.kind, tc.m.Kind, got, tc.want)
		}
		if color != colorApprove {
			t.Errorf("%s: color = %#x, want %#x", tc.kind, color, colorApprove)
		}
	}

	p := buildMessagePayload("request", console.Msg{Type: "request", Domains: []string{"x.example.com"}}, "req-id", true,
		console.Msg{Type: "settled", Status: access.Approved, Kind: access.Always})
	desc := embedDescription(t, p)
	if !strings.Contains(desc, "**結果:** 承認 (以後確認しない)") {
		t.Errorf("決着後の文面に選んだスコープが無い: %q", desc)
	}
	if p.Embeds[0].Color != colorApprove {
		t.Errorf("決着後の色 = %#x", p.Embeds[0].Color)
	}
}

func TestHubScopedApprovalButtons(t *testing.T) {
	env := startHubEnv(t)

	// セッション承認のボタン。
	reqS, err := env.mgr.Submit([]string{"session.example.com"}, "セッション承認の確認")
	if err != nil {
		t.Fatal(err)
	}
	mS := env.f.waitPosted(t, 1)[0]
	buttonsS := buttonCustomIDs(t, mS.Payload)
	if buttonsS["s"] == "" {
		t.Fatalf("セッション承認のボタンが無い: %+v", mS.Payload.Components)
	}
	env.f.button(t, "int-session", "itok-session", mS.ID, buttonsS["s"])
	if got := callbackType(t, env.f.waitCallback(t, "int-session")); got != 6 {
		t.Fatalf("セッション承認の応答 type = %d", got)
	}
	resS := waitSettled(t, env.mgr, reqS.ID, access.Approved)
	if resS.Kind != access.Session {
		t.Errorf("承認 kind = %q, want session", resS.Kind)
	}
	editedS := env.f.waitEdit(t, mS.ID, func(p discordMessagePayload) bool {
		return len(p.Components) == 0 && strings.Contains(embedDescription(t, p), "**結果:**")
	})
	if desc := embedDescription(t, editedS); !strings.Contains(desc, "承認 (このセッション)") {
		t.Errorf("セッション承認の文面 = %q", desc)
	}

	// 以後確認しない承認のボタン。
	reqW, err := env.mgr.Submit([]string{"always.example.com"}, "恒久承認の確認")
	if err != nil {
		t.Fatal(err)
	}
	mW := env.f.waitPosted(t, 2)[1]
	buttonsW := buttonCustomIDs(t, mW.Payload)
	if buttonsW["w"] == "" {
		t.Fatalf("恒久承認のボタンが無い: %+v", mW.Payload.Components)
	}
	env.f.button(t, "int-always", "itok-always", mW.ID, buttonsW["w"])
	if got := callbackType(t, env.f.waitCallback(t, "int-always")); got != 6 {
		t.Fatalf("恒久承認の応答 type = %d", got)
	}
	resW := waitSettled(t, env.mgr, reqW.ID, access.Approved)
	if resW.Kind != access.Always {
		t.Errorf("承認 kind = %q, want always", resW.Kind)
	}
	editedW := env.f.waitEdit(t, mW.ID, func(p discordMessagePayload) bool {
		return len(p.Components) == 0 && strings.Contains(embedDescription(t, p), "**結果:**")
	})
	if desc := embedDescription(t, editedW); !strings.Contains(desc, "承認 (以後確認しない)") {
		t.Errorf("恒久承認の文面 = %q", desc)
	}
}

func TestHubApproveDenyQuestionAndLateInteraction(t *testing.T) {
	env := startHubEnv(t)

	// 1. 承認
	req1, err := env.mgr.Submit([]string{"approve.example.com"}, "承認の確認\x1b[2J")
	if err != nil {
		t.Fatal(err)
	}
	msgs := env.f.waitPosted(t, 1)
	time.Sleep(100 * time.Millisecond)
	if n := len(env.f.postedMessages()); n != 1 {
		t.Fatalf("同じ申請が %d 件投稿された", n)
	}
	m1 := msgs[0]
	if m1.Payload.Embeds[0].Title != "quagent: 接続先の申請" {
		t.Errorf("title = %q", m1.Payload.Embeds[0].Title)
	}
	if desc := embedDescription(t, m1.Payload); strings.ContainsRune(desc, 0x1b) || !strings.Contains(desc, `\u001b`) {
		t.Errorf("制御文字が無害化されていない: %q", desc)
	}
	buttons1 := buttonCustomIDs(t, m1.Payload)
	for _, action := range []string{"a", "d", "q"} {
		if buttons1[action] == "" {
			t.Errorf("ボタン %q が無い: %+v", action, m1.Payload.Components)
		}
	}
	reqID1, _, _ := parseCustomID(buttons1["a"])

	env.f.button(t, "int-approve", "itok-approve", m1.ID, buttons1["a"])
	cb := env.f.waitCallback(t, "int-approve")
	if cb.Auth != "" {
		t.Errorf("interaction callback に Authorization が付いている: %q", cb.Auth)
	}
	if got := callbackType(t, cb); got != 6 {
		t.Fatalf("承認ボタンの応答 type = %d, want 6", got)
	}
	res := waitSettled(t, env.mgr, req1.ID, access.Approved)
	if res.Kind != access.Once {
		t.Errorf("承認 kind = %q, want once", res.Kind)
	}
	edited1 := env.f.waitEdit(t, m1.ID, func(p discordMessagePayload) bool {
		return len(p.Components) == 0 && strings.Contains(embedDescription(t, p), "**結果:**")
	})
	if !strings.Contains(embedDescription(t, edited1), "承認") || edited1.Embeds[0].Color != colorApprove {
		t.Errorf("承認結果の編集が不正: %q color=%#x", embedDescription(t, edited1), edited1.Embeds[0].Color)
	}

	// 後着ボタンは無効。
	env.f.button(t, "int-late", "itok-late", m1.ID, buttons1["a"])
	late := env.f.waitCallback(t, "int-late")
	if got := callbackType(t, late); got != 4 {
		t.Fatalf("後着ボタンの応答 type = %d, want 4", got)
	}
	lateData := callbackData(t, late)
	if s, _ := lateData["content"].(string); !strings.Contains(s, "既に処理済み") {
		t.Errorf("後着ボタンの応答 = %q", s)
	}
	if flags, _ := lateData["flags"].(float64); flags != 64 {
		t.Errorf("後着ボタンの flags = %v, want 64", lateData["flags"])
	}
	if res2, _ := env.mgr.Settled(req1.ID); res2.Status != access.Approved {
		t.Errorf("後着ボタンで結果が変わった: %+v", res2)
	}
	for _, e := range env.f.editsFor(m1.ID) {
		if strings.Contains(embedDescription(t, e), "**結果:** 拒否") {
			t.Errorf("後着ボタンで拒否に書き換わった: %q", embedDescription(t, e))
		}
	}

	// 2. 拒否
	req2, err := env.mgr.Submit([]string{"deny.example.com"}, "拒否の確認")
	if err != nil {
		t.Fatal(err)
	}
	msgs = env.f.waitPosted(t, 2)
	m2 := msgs[1]
	buttons2 := buttonCustomIDs(t, m2.Payload)
	env.f.button(t, "int-deny", "itok-deny", m2.ID, buttons2["d"])
	if cb := env.f.waitCallback(t, "int-deny"); callbackType(t, cb) != 6 {
		t.Fatalf("拒否ボタンの応答 type = %d", callbackType(t, cb))
	}
	waitSettled(t, env.mgr, req2.ID, access.Denied)
	edited2 := env.f.waitEdit(t, m2.ID, func(p discordMessagePayload) bool {
		return len(p.Components) == 0 && strings.Contains(embedDescription(t, p), "**結果:** 拒否")
	})
	if edited2.Embeds[0].Color != colorDeny {
		t.Errorf("拒否の色 = %#x", edited2.Embeds[0].Color)
	}

	// 3. 質問ボタン → モーダル → 回答
	req3, err := env.mgr.Submit([]string{"question.example.com"}, "質問の確認")
	if err != nil {
		t.Fatal(err)
	}
	msgs = env.f.waitPosted(t, 3)
	m3 := msgs[2]
	buttons3 := buttonCustomIDs(t, m3.Payload)
	env.f.button(t, "int-question", "itok-question", m3.ID, buttons3["q"])
	modalCB := env.f.waitCallback(t, "int-question")
	if got := callbackType(t, modalCB); got != 9 {
		t.Fatalf("質問ボタンの応答 type = %d, want 9", got)
	}
	modalData := callbackData(t, modalCB)
	reqID3, _, _ := parseCustomID(buttons3["q"])
	modalID := customID(reqID3, "m")
	if got, _ := modalData["custom_id"].(string); got != modalID {
		t.Fatalf("モーダルの custom_id = %q, want %q", got, modalID)
	}
	if _, ok := env.mgr.Settled(req3.ID); ok {
		t.Fatal("質問ボタンだけで申請が決着した")
	}
	if title, _ := modalData["title"].(string); title == "" {
		t.Errorf("モーダルの title が空")
	}
	rows, ok := modalData["components"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("モーダルの components が不正: %+v", modalData["components"])
	}
	row, _ := rows[0].(map[string]any)
	inputs, _ := row["components"].([]any)
	if len(inputs) != 1 {
		t.Fatalf("モーダルの入力欄が 1 個でない: %+v", row)
	}
	input, _ := inputs[0].(map[string]any)
	if input["custom_id"] != "answer" || input["type"] != float64(4) {
		t.Errorf("モーダルの入力欄 = %+v", input)
	}

	const answer = "本番環境ですか？\x1b[2J"
	env.f.modalSubmit(t, "int-modal", "itok-modal", m3.ID, modalID, answer)
	modalResCB := env.f.waitCallback(t, "int-modal")
	if got := callbackType(t, modalResCB); got != 4 {
		t.Fatalf("モーダル送信の応答 type = %d, want 4", got)
	}
	if s, _ := callbackData(t, modalResCB)["content"].(string); !strings.Contains(s, "質問を送信しました") {
		t.Errorf("モーダル送信の応答 = %q", s)
	}
	qres := waitSettled(t, env.mgr, req3.ID, access.Question)
	if qres.Question != answer {
		t.Errorf("質問の内容 = %q, want %q", qres.Question, answer)
	}
	edited3 := env.f.waitEdit(t, m3.ID, func(p discordMessagePayload) bool {
		return len(p.Components) == 0 && strings.Contains(embedDescription(t, p), "**結果:**")
	})
	desc3 := embedDescription(t, edited3)
	if !strings.Contains(desc3, "質問を返した") || !strings.Contains(desc3, "本番環境ですか？") || edited3.Embeds[0].Color != colorAsk {
		t.Errorf("質問結果の編集が不正: %q color=%#x", desc3, edited3.Embeds[0].Color)
	}

	// 4. コンソール先行: コンソールが拒否 → 後着の旧ボタンは無効。
	req4, err := env.mgr.Submit([]string{"console-first.example.com"}, "コンソール先の確認")
	if err != nil {
		t.Fatal(err)
	}
	msgs = env.f.waitPosted(t, 4)
	m4 := msgs[3]
	buttons4 := buttonCustomIDs(t, m4.Payload)
	_, enc, _ := dialConsoleUI(t, env.sock)
	if err := enc.Encode(console.Msg{Type: "decide", ID: req4.ID, Status: access.Denied}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, env.mgr, req4.ID, access.Denied)
	env.f.waitEdit(t, m4.ID, func(p discordMessagePayload) bool {
		return len(p.Components) == 0 && strings.Contains(embedDescription(t, p), "**結果:** 拒否")
	})
	env.f.button(t, "int-console-late", "itok-console-late", m4.ID, buttons4["a"])
	late4 := env.f.waitCallback(t, "int-console-late")
	if got := callbackType(t, late4); got != 4 {
		t.Fatalf("コンソール先行後の旧ボタン応答 type = %d, want 4", got)
	}
	if res, _ := env.mgr.Settled(req4.ID); res.Status != access.Denied {
		t.Fatalf("後着ボタンで結果が変わった: %+v", res)
	}
	for _, e := range env.f.editsFor(m4.ID) {
		if strings.Contains(embedDescription(t, e), "**結果:** 承認") {
			t.Errorf("コンソール先行後に承認へ書き換わった: %q", embedDescription(t, e))
		}
	}

	// ルーティング表: request_id → {session_id, channel_id, message_id, 状態, 期限}
	env.hub.mu.Lock()
	rec := env.hub.requests[reqID1]
	if rec == nil || rec.State != stateResolved || rec.SessionID != env.bridge.SessionID() ||
		rec.ChannelID != env.f.channelID || rec.MessageID != m1.ID || rec.Deadline.IsZero() {
		t.Errorf("ルーティング表の内容が不正: %+v", rec)
	}
	if got := env.hub.byMessage[m1.ID]; got != reqID1 {
		t.Errorf("message_id → request_id = %q, want %q", got, reqID1)
	}
	env.hub.mu.Unlock()
}

func TestHubMultiSessionIsolationAndAtomicResolve(t *testing.T) {
	env, sessions := startHubEnvWithSessions(t, 2)
	a, b := sessions[0], sessions[1]

	reqA, err := a.mgr.Submit([]string{"a.example.com"}, "セッション A")
	if err != nil {
		t.Fatal(err)
	}
	reqB, err := b.mgr.Submit([]string{"b.example.com"}, "セッション B")
	if err != nil {
		t.Fatal(err)
	}
	msgs := env.f.waitPosted(t, 2)
	var msgA, msgB postedMessage
	for _, m := range msgs {
		desc := embedDescription(t, m.Payload)
		switch {
		case strings.Contains(desc, "a.example.com"):
			msgA = m
		case strings.Contains(desc, "b.example.com"):
			msgB = m
		}
	}
	if msgA.ID == "" || msgB.ID == "" {
		t.Fatalf("2 セッション分の投稿を区別できない: %+v", msgs)
	}
	buttonsA := buttonCustomIDs(t, msgA.Payload)
	buttonsB := buttonCustomIDs(t, msgB.Payload)
	reqIDA, _, _ := parseCustomID(buttonsA["a"])
	reqIDB, _, _ := parseCustomID(buttonsB["a"])
	if reqIDA == reqIDB {
		t.Fatalf("異なるリクエストに同じ request_id が振られた: %q", reqIDA)
	}

	// A を承認しても B は未決のまま。
	env.f.button(t, "int-a-approve", "itok-a-approve", msgA.ID, buttonsA["a"])
	if got := callbackType(t, env.f.waitCallback(t, "int-a-approve")); got != 6 {
		t.Fatalf("A 承認の応答 type = %d", got)
	}
	waitSettled(t, a.mgr, reqA.ID, access.Approved)
	if _, ok := b.mgr.Settled(reqB.ID); ok {
		t.Fatal("セッション A のボタンで B が決着した")
	}
	if len(env.f.message(msgB.ID).Components) == 0 {
		t.Fatal("セッション B のメッセージからボタンが消えた")
	}
	env.f.waitEdit(t, msgA.ID, func(p discordMessagePayload) bool {
		return len(p.Components) == 0 && strings.Contains(embedDescription(t, p), "**結果:** 承認")
	})

	// B を拒否しても A の結果は変わらない。
	env.f.button(t, "int-b-deny", "itok-b-deny", msgB.ID, buttonsB["d"])
	if got := callbackType(t, env.f.waitCallback(t, "int-b-deny")); got != 6 {
		t.Fatalf("B 拒否の応答 type = %d", got)
	}
	waitSettled(t, b.mgr, reqB.ID, access.Denied)
	if res, _ := a.mgr.Settled(reqA.ID); res.Status != access.Approved {
		t.Fatalf("セッション A の結果が変わった: %+v", res)
	}
	env.f.waitEdit(t, msgB.ID, func(p discordMessagePayload) bool {
		return len(p.Components) == 0 && strings.Contains(embedDescription(t, p), "**結果:** 拒否")
	})

	// 同じリクエストへの承認と拒否を同時に押しても、片方だけが確定する。
	reqRace, err := a.mgr.Submit([]string{"race.example.com"}, "競合の確認")
	if err != nil {
		t.Fatal(err)
	}
	msgs = env.f.waitPosted(t, 3)
	var msgRace postedMessage
	for _, m := range msgs {
		if strings.Contains(embedDescription(t, m.Payload), "race.example.com") {
			msgRace = m
		}
	}
	buttonsRace := buttonCustomIDs(t, msgRace.Payload)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		env.f.button(t, "int-race-a", "itok-race-a", msgRace.ID, buttonsRace["a"])
	}()
	go func() {
		defer wg.Done()
		env.f.button(t, "int-race-d", "itok-race-d", msgRace.ID, buttonsRace["d"])
	}()
	wg.Wait()
	cbA := env.f.waitCallback(t, "int-race-a")
	cbD := env.f.waitCallback(t, "int-race-d")
	typeA := callbackType(t, cbA)
	typeD := callbackType(t, cbD)
	if !((typeA == 6 && typeD == 4) || (typeA == 4 && typeD == 6)) {
		t.Fatalf("同時押下の応答が 6 と 4 の組でない: approve=%d deny=%d", typeA, typeD)
	}
	want := access.Denied
	if typeA == 6 {
		want = access.Approved
	}
	res := waitSettled(t, a.mgr, reqRace.ID, want)
	if want == access.Approved && res.Kind != access.Once {
		t.Errorf("競合時の承認 kind = %q", res.Kind)
	}
	env.f.waitEdit(t, msgRace.ID, func(p discordMessagePayload) bool {
		return len(p.Components) == 0 && strings.Contains(embedDescription(t, p), "**結果:**")
	})
	for _, e := range env.f.editsFor(msgRace.ID) {
		desc := embedDescription(t, e)
		if want == access.Approved && strings.Contains(desc, "**結果:** 拒否") {
			t.Errorf("同時押下で承認後に拒否の編集がされた: %q", desc)
		}
		if want == access.Denied && strings.Contains(desc, "**結果:** 承認") {
			t.Errorf("同時押下で拒否後に承認の編集がされた: %q", desc)
		}
	}
}

func rawRegister(t *testing.T, sock, sessionID, secret string) (net.Conn, *json.Encoder, *json.Decoder) {
	t.Helper()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	enc, dec := json.NewEncoder(c), json.NewDecoder(c)
	if err := enc.Encode(clientMessage{Type: "register", SessionID: sessionID, Secret: secret}); err != nil {
		c.Close()
		t.Fatal(err)
	}
	return c, enc, dec
}

// readServerMessage はテストが hub の応答を待ち続けないよう期限を付け、何を
// 待っていたかを失敗メッセージに残して読む。
func readServerMessage(t *testing.T, c net.Conn, dec *json.Decoder, what string) serverMessage {
	t.Helper()
	if err := c.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("%s: 読み取り期限を設定できない: %v", what, err)
	}
	var m serverMessage
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	_ = c.SetReadDeadline(time.Time{})
	return m
}

func TestHubReconnectFetchesUnackedResult(t *testing.T) {
	env := startHubEnv(t)
	const sessionID = "raw-session"
	const secret = "raw-secret-0123456789abcdef"

	conn, enc, dec := rawRegister(t, env.hub.Socket(), sessionID, secret)
	if reply := readServerMessage(t, conn, dec, "register 応答"); reply.Type != "registered" {
		t.Fatalf("register 応答 = %+v", reply)
	}
	msg := console.Msg{Type: "request", ID: 77, Domains: []string{"reconnect.example.com"}, Reason: "再接続の確認", Deadline: "12:00:00"}
	if err := enc.Encode(clientMessage{Type: "update", Key: "request:77", Msg: &msg, UpdateSeq: 1}); err != nil {
		t.Fatal(err)
	}
	ack := readServerMessage(t, conn, dec, "update 応答")
	if ack.Type != "request_ack" || ack.RequestID == "" {
		t.Fatalf("update 応答 = %+v", ack)
	}
	reqID := ack.RequestID
	posted := env.f.waitPosted(t, 1)[0]
	if desc := embedDescription(t, posted.Payload); !strings.Contains(desc, "<t:") || !strings.Contains(desc, ":R>") {
		t.Errorf("hub が記録した Deadline から時刻マークアップが出ない: %q", desc)
	}
	buttons := buttonCustomIDs(t, posted.Payload)

	// セッションを切断してから interaction を確定させる。
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "セッション切断の反映", func() bool {
		env.hub.mu.Lock()
		defer env.hub.mu.Unlock()
		sess := env.hub.sessions[sessionID]
		return sess != nil && sess.conn == nil
	})
	env.f.button(t, "int-raw-approve", "itok-raw-approve", posted.ID, buttons["a"])
	if got := callbackType(t, env.f.waitCallback(t, "int-raw-approve")); got != 6 {
		t.Fatalf("承認応答 type = %d", got)
	}
	env.f.waitEdit(t, posted.ID, func(p discordMessagePayload) bool {
		return len(p.Components) == 0 && strings.Contains(embedDescription(t, p), "**結果:** 承認")
	})
	env.hub.mu.Lock()
	sess := env.hub.sessions[sessionID]
	if sess == nil || len(sess.Results) != 1 || sess.Results[0].RequestID != reqID {
		env.hub.mu.Unlock()
		t.Fatalf("切断中の結果が配信キューに無い: %+v", sess)
	}
	rec := env.hub.requests[reqID]
	if rec == nil || rec.State != stateResolved || rec.ResolvedBy != "hub" {
		env.hub.mu.Unlock()
		t.Fatalf("リクエストの状態が不正: %+v", rec)
	}
	env.hub.mu.Unlock()

	// 間違った秘密では認証されない。
	bad, _, badDec := rawRegister(t, env.hub.Socket(), sessionID, "wrong-secret")
	badReply := readServerMessage(t, bad, badDec, "誤った秘密の応答")
	if badReply.Type != "error" {
		t.Fatalf("誤った秘密の応答 = %+v", badReply)
	}
	_ = bad.Close()

	// 正しい秘密で再接続すると未受領の結果が流れてくる。
	conn2, enc2, dec2 := rawRegister(t, env.hub.Socket(), sessionID, secret)
	defer conn2.Close()
	if reg2 := readServerMessage(t, conn2, dec2, "再接続の register 応答"); reg2.Type != "registered" {
		t.Fatalf("再接続の register 応答 = %+v", reg2)
	}
	decision := readServerMessage(t, conn2, dec2, "再接続で未受領の結果")
	if decision.Type != "decision" || decision.Decision == nil {
		t.Fatalf("再接続で結果が届かない: %+v", decision)
	}
	if decision.RequestID != reqID || decision.Key != "request:77" ||
		decision.Decision.Status != access.Approved || decision.Decision.Type != "decide" {
		t.Fatalf("再送された判断が不正: %+v", decision)
	}
	if err := enc2.Encode(clientMessage{Type: "ack", AckSeq: decision.Seq}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "結果の ack 反映", func() bool {
		env.hub.mu.Lock()
		defer env.hub.mu.Unlock()
		sess := env.hub.sessions[sessionID]
		return sess != nil && len(sess.Results) == 0
	})
}

func TestHubRestartFailsPendingAndNotifiesSession(t *testing.T) {
	const token = "restart-bot-token-secret"
	const channel = "chan-restart"
	f := newFakeDiscord(t, token, channel)
	dir := t.TempDir()
	sock := filepath.Join(dir, "discord-hub.sock")
	statePath := filepath.Join(dir, "discord-hub.state")
	logs := &logBuffer{}

	newBot := func() *notify.Bot {
		bot, err := notify.NewBot(notify.BotConfig{
			Token: token, ChannelID: channel,
			BaseURL:    f.srv.URL + "/api/v10",
			HTTPClient: &http.Client{Timeout: 5 * time.Second},
		})
		if err != nil {
			t.Fatal(err)
		}
		return bot
	}
	hub1, err := New(Config{Socket: sock, StateFile: statePath, Bot: newBot(), Logger: logs.logf})
	if err != nil {
		t.Fatal(err)
	}
	if err := hub1.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.waitReady(t)

	mgr, err := access.NewManager(hubTestApply{}, filepath.Join(dir, "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := console.NewServer(mgr, filepath.Join(dir, "console.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	const sessionID = "restart-sess"
	const secret = "restart-secret-0123456789abcdef"
	bridge := StartBridge(BridgeConfig{
		Socket: sock, SessionID: sessionID, Secret: secret,
		ReconnectMin: 100 * time.Millisecond, ReconnectMax: time.Second,
	}, srv, logs.logf)
	t.Cleanup(bridge.Close)
	srv.SetApprovalObserver(bridge)

	req, err := mgr.Submit([]string{"restart.example.com"}, "再起動の確認")
	if err != nil {
		t.Fatal(err)
	}
	posted := f.waitPosted(t, 1)[0]
	// hub を止める (未確定のまま状態ファイルへ残る)。
	hub1.Close()
	waitUntil(t, "Gateway 切断", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return !f.ready
	})

	// 新しい hub は未確定リクエストを期限切れとしてセッションへ通知する。
	hub2, err := New(Config{Socket: sock, StateFile: statePath, Bot: newBot(), Logger: logs.logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hub2.Close)
	hub2.mu.Lock()
	var rec *requestRecord
	for _, r := range hub2.requests {
		if r.Key == fmt.Sprintf("request:%d", req.ID) {
			rec = r
		}
	}
	var sess *sessionState
	if rec != nil {
		sess = hub2.sessions[rec.SessionID]
	}
	if rec == nil || rec.State != stateResolved || rec.ResolvedBy != "restart" ||
		rec.Decision.Status != access.TimedOut || rec.MessageID != posted.ID {
		hub2.mu.Unlock()
		t.Fatalf("再起動後のリクエスト状態が不正: %+v", rec)
	}
	if sess == nil || len(sess.Results) != 1 || sess.Results[0].Decision.Status != access.TimedOut {
		hub2.mu.Unlock()
		t.Fatalf("再起動時の失敗通知がキューに無い: %+v", sess)
	}
	hub2.mu.Unlock()

	if err := hub2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.waitReady(t)
	// セッションが再接続して失敗通知を受け取り、コンソールの申請が時間切れで解ける。
	waitSettled(t, mgr, req.ID, access.TimedOut)
	edited := f.waitEdit(t, posted.ID, func(p discordMessagePayload) bool {
		return len(p.Components) == 0 && strings.Contains(embedDescription(t, p), "時間切れ")
	})
	if edited.Embeds[0].Color != colorTimeout {
		t.Errorf("時間切れの色 = %#x", edited.Embeds[0].Color)
	}
	waitUntil(t, "再起動結果の ack 反映", func() bool {
		hub2.mu.Lock()
		defer hub2.mu.Unlock()
		sess := hub2.sessions[sessionID]
		return sess != nil && len(sess.Results) == 0
	})
	if strings.Contains(logs.String(), token) {
		t.Errorf("ログに Bot トークンが出ている: %s", logs.String())
	}
}
