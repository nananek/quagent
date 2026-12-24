package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/textutil"
)

// opencodeEventsPath は opencode のプラグインがフォームの通知を送る host 窓口のパス。
// 認証は hostsvc の run ごとの合言葉に任せ、このハンドラは内容だけを見る。
const opencodeEventsPath = "/agent/opencode/events"

const (
	opencodeEventsMaxBody      = 64 << 10
	opencodeMaxActiveForms     = 256
	opencodeMaxNoticeFields    = 12
	opencodeMaxNoticeOptions   = 20
	opencodeMaxFieldRunes      = 2000
	opencodeMaxStatusRunes     = 600
	opencodeMaxAnswerLineRunes = 200
)

var opencodeFormIDRe = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

type opencodeFormOption struct {
	Label       string `json:"label"`
	Value       string `json:"value"`
	Description string `json:"description"`
}

type opencodeFormField struct {
	Key         string               `json:"key"`
	Title       string               `json:"title"`
	Description string               `json:"description"`
	Type        string               `json:"type"`
	Required    bool                 `json:"required"`
	Custom      bool                 `json:"custom"`
	Multiple    bool                 `json:"multiple"`
	Options     []opencodeFormOption `json:"options"`
}

type opencodeFormEvent struct {
	Type      string              `json:"type"`
	Phase     string              `json:"phase"`
	SessionID string              `json:"session_id"`
	FormID    string              `json:"form_id"`
	Title     string              `json:"title"`
	Kind      string              `json:"kind"`
	Fields    []opencodeFormField `json:"fields"`
	Answer    map[string]any      `json:"answer"`
	Message   string              `json:"message"`
}

// opencodeNoticeSink は通知の送り先 (通常は notifyhub.Bridge)。
type opencodeNoticeSink interface {
	Notify(key string, msg console.Msg)
	NotifySettled(key string, msg console.Msg)
}

type opencodeActiveForm struct {
	order   []string
	labels  map[string]string
	kind    string
	created time.Time
}

// opencodeNoticeRelay は opencode のフォーム通知を Discord 向けの通知に変換する。
// 回答の結果に質問文を添えられるよう、作成時の項目を key ごとに覚えておく。
type opencodeNoticeRelay struct {
	sink  opencodeNoticeSink
	now   func() time.Time
	mu    sync.Mutex
	forms map[string]*opencodeActiveForm
}

func newOpencodeNoticeRelay(sink opencodeNoticeSink) *opencodeNoticeRelay {
	return &opencodeNoticeRelay{
		sink:  sink,
		now:   time.Now,
		forms: map[string]*opencodeActiveForm{},
	}
}

func opencodeEventsHandler(relay *opencodeNoticeRelay) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if relay == nil || relay.sink == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, opencodeEventsMaxBody)
		ev, err := decodeOpencodeFormEvent(r.Body)
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				http.Error(w, "opencode event が大きすぎる", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "opencode event が不正", http.StatusBadRequest)
			return
		}
		key := "opencode:" + ev.FormID
		switch ev.Phase {
		case "created":
			relay.Created(key, ev)
		case "replied", "cancelled":
			relay.Settled(key, ev)
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func decodeOpencodeFormEvent(body io.Reader) (opencodeFormEvent, error) {
	var ev opencodeFormEvent
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ev); err != nil {
		return ev, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return ev, errors.New("末尾に余分なデータがある")
	}
	if ev.Type != "form" {
		return ev, errors.New("未対応の種別")
	}
	switch ev.Phase {
	case "created", "replied", "cancelled":
	default:
		return ev, errors.New("未対応の段階")
	}
	if !opencodeFormIDRe.MatchString(ev.FormID) {
		return ev, errors.New("form_id が不正")
	}
	return ev, nil
}

func opencodeNoticeKind(kind string) string {
	switch strings.TrimSpace(kind) {
	case "question":
		return "question"
	case "websearch", "websearch.provider":
		return "websearch"
	default:
		return "form"
	}
}

func (r *opencodeNoticeRelay) Created(key string, ev opencodeFormEvent) {
	if r == nil || r.sink == nil {
		return
	}
	kind := opencodeNoticeKind(ev.Kind)
	fields, order, labels := opencodeNoticeFields(ev, kind)
	r.mu.Lock()
	if len(r.forms) >= opencodeMaxActiveForms {
		r.evictOldestLocked()
	}
	r.forms[key] = &opencodeActiveForm{
		order: order, labels: labels, kind: kind, created: r.now(),
	}
	r.mu.Unlock()
	r.sink.Notify(key, console.Msg{Type: "notice", NoticeKind: kind, NoticeFields: fields})
}

func (r *opencodeNoticeRelay) evictOldestLocked() {
	var oldestKey string
	var oldest time.Time
	for k, f := range r.forms {
		if f == nil {
			delete(r.forms, k)
			continue
		}
		if oldestKey == "" || f.created.Before(oldest) {
			oldestKey, oldest = k, f.created
		}
	}
	if oldestKey != "" {
		delete(r.forms, oldestKey)
	}
}

func (r *opencodeNoticeRelay) Settled(key string, ev opencodeFormEvent) {
	if r == nil || r.sink == nil {
		return
	}
	r.mu.Lock()
	active := r.forms[key]
	delete(r.forms, key)
	r.mu.Unlock()
	kind := "form"
	if active != nil {
		kind = active.kind
	}
	var statusText string
	var status access.Status
	switch ev.Phase {
	case "replied":
		statusText = "回答済み"
		if summary := opencodeAnswerSummary(ev.Answer, active); summary != "" {
			statusText += ": " + summary
		}
		status = access.Approved
	case "cancelled":
		statusText = "キャンセル"
		if msg := normalizeAnswerText(ev.Message); msg != "" {
			statusText += ": " + truncateNoticeText(msg, 300)
		}
		status = access.Denied
	default:
		return
	}
	statusText = truncateNoticeText(statusText, opencodeMaxStatusRunes)
	r.sink.NotifySettled(key, console.Msg{
		Type: "noticesettled", NoticeKind: kind, NoticeStatus: statusText, Status: status,
	})
}

func truncateNoticeText(s string, max int) string {
	return textutil.TruncateRunes(s, max, "…")
}

func opencodeNoticeFields(ev opencodeFormEvent, kind string) ([]console.NoticeField, []string, map[string]string) {
	labels := map[string]string{}
	order := make([]string, 0, len(ev.Fields))
	fields := make([]console.NoticeField, 0, len(ev.Fields))
	for i, f := range ev.Fields {
		if i >= opencodeMaxNoticeFields {
			break
		}
		key := strings.TrimSpace(f.Key)
		if key != "" {
			if _, seen := labels[key]; !seen {
				order = append(order, key)
			}
		}
		label := strings.TrimSpace(f.Title)
		if label == "" {
			switch key {
			case "choice":
				label = "選択"
			case "provider":
				label = "プロバイダー"
			default:
				if key != "" {
					label = key
				} else {
					label = fmt.Sprintf("項目 %d", i+1)
				}
			}
		}
		label = truncateNoticeText(label, 80)
		if key != "" {
			labels[key] = label
		}

		var b strings.Builder
		appendLine := func(line string) {
			if strings.TrimSpace(line) == "" {
				return
			}
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(line)
		}
		if desc := strings.TrimSpace(f.Description); desc != "" {
			appendLine(desc)
		}
		for j, opt := range f.Options {
			if j >= opencodeMaxNoticeOptions {
				break
			}
			line := strings.TrimSpace(opt.Label)
			if line == "" {
				line = strings.TrimSpace(opt.Value)
			}
			if line == "" {
				continue
			}
			if d := strings.TrimSpace(opt.Description); d != "" {
				line += " — " + d
			}
			appendLine("- " + line)
		}
		if f.Multiple {
			appendLine("（複数選択可）")
		}
		if f.Custom {
			appendLine("（自由入力可）")
		}
		text := strings.TrimSpace(b.String())
		if text == "" {
			text = strings.TrimSpace(f.Type)
		}
		if text == "" {
			text = "入力待ち"
		}
		fields = append(fields, console.NoticeField{
			Label: label, Text: truncateNoticeText(text, opencodeMaxFieldRunes),
		})
	}
	if len(fields) == 0 {
		text := strings.TrimSpace(ev.Title)
		if text == "" {
			switch kind {
			case "question":
				text = "質問が届いています"
			case "websearch":
				text = "Web 検索の許可またはプロバイダーを求めています"
			default:
				text = "OpenCode が入力を待っています"
			}
		}
		fields = append(fields, console.NoticeField{
			Label: "内容", Text: truncateNoticeText(text, opencodeMaxFieldRunes),
		})
	}
	return fields, order, labels
}

func opencodeAnswerSummary(answer map[string]any, active *opencodeActiveForm) string {
	if len(answer) == 0 {
		return ""
	}
	seen := map[string]bool{}
	var keys []string
	if active != nil {
		for _, key := range active.order {
			if _, ok := answer[key]; ok && !seen[key] {
				seen[key] = true
				keys = append(keys, key)
			}
		}
	}
	var rest []string
	for key := range answer {
		if !seen[key] {
			rest = append(rest, key)
		}
	}
	sort.Strings(rest)
	keys = append(keys, rest...)
	if len(keys) > 20 {
		keys = keys[:20]
	}
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		val := formatOpencodeAnswer(answer[key])
		if val == "" {
			continue
		}
		label := key
		if active != nil && active.labels[key] != "" {
			label = active.labels[key]
		}
		line := truncateNoticeText(label+": "+val, opencodeMaxAnswerLineRunes)
		parts = append(parts, line)
		if len(parts) >= 10 {
			break
		}
	}
	return strings.Join(parts, " / ")
}

func formatOpencodeAnswer(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return normalizeAnswerText(x)
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		if x == float64(int64(x)) {
			return fmt.Sprintf("%d", int64(x))
		}
		return fmt.Sprintf("%v", x)
	case json.Number:
		return x.String()
	case []any:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			if s := formatOpencodeAnswer(item); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ", ")
	case []string:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			if s := normalizeAnswerText(item); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ", ")
	default:
		return normalizeAnswerText(fmt.Sprint(x))
	}
}

func normalizeAnswerText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(s)
}
