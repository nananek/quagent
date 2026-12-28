package main

import (
	"context"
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

// opencodeEventsWaitPath はプラグインが Discord からの回答を待つ long-poll のパス。
const opencodeEventsWaitPath = opencodeEventsPath + "/wait"

const (
	opencodeEventsMaxBody       = 64 << 10
	opencodeWaitMaxBody         = 4 << 10
	opencodeWaitChunk           = 25 * time.Second
	opencodeMaxActiveForms      = 256
	opencodeMaxInteractiveForms = 8
	opencodeMaxNoticeFields     = 12
	opencodeMaxNoticeOptions    = 20
	opencodeMaxModalInputs      = 5
	opencodeMaxFieldRunes       = 2000
	opencodeMaxStatusRunes      = 600
	opencodeMaxAnswerLineRunes  = 200
)

// opencodeNoticeAnswerDecision は Discord から返ったフォーム回答を run 側の
// 中継へ渡す console.Msg.Type。
const opencodeNoticeAnswerDecision = "noticeanswer"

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

type opencodeWaitRequest struct {
	SessionID string `json:"session_id"`
	FormID    string `json:"form_id"`
}

type opencodeWaitResult struct {
	Status  string         `json:"status"` // pending / unavailable / settled / answered / cancelled
	Answer  map[string]any `json:"answer,omitempty"`
	Message string         `json:"message,omitempty"`
}

// opencodeNoticeSink は通知の送り先 (通常は notifyhub.Bridge)。
type opencodeNoticeSink interface {
	Notify(key string, msg console.Msg)
	NotifySettled(key string, msg console.Msg)
}

var _ opencodeNoticeSink = (*console.Server)(nil)

type opencodeActiveForm struct {
	order       []string
	labels      map[string]string
	kind        string
	sessionID   string
	title       string
	summary     string
	created     time.Time
	interactive bool
	result      *opencodeWaitResult
	waiters     map[chan opencodeWaitResult]struct{}
}

// opencodeNoticeRelay は opencode のフォーム通知を Discord 向けの通知に変換する。
// 回答の結果に質問文を添えられるよう、作成時の項目を key ごとに覚えておく。
type opencodeNoticeRelay struct {
	sinks         []opencodeNoticeSink
	now           func() time.Time
	mu            sync.Mutex
	forms         map[string]*opencodeActiveForm
	formsObserver func([]console.OpenCodeForm)
}

func newOpencodeNoticeRelay(sink opencodeNoticeSink) *opencodeNoticeRelay {
	r := &opencodeNoticeRelay{
		now:   time.Now,
		forms: map[string]*opencodeActiveForm{},
	}
	if sink != nil {
		r.sinks = []opencodeNoticeSink{sink}
	}
	return r
}

// SetSink は通知の送り先を差し替える。run は Bridge を作る前に中継を作り、
// Bridge の判断受け口から中継を呼ぶため、接続後に呼ぶ。
func (r *opencodeNoticeRelay) hasSink() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sinks) > 0
}

// SetSink は通知の送り先を 1 つだけに差し替える。
func (r *opencodeNoticeRelay) SetSink(sink opencodeNoticeSink) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if sink == nil {
		r.sinks = nil
	} else {
		r.sinks = []opencodeNoticeSink{sink}
	}
	r.mu.Unlock()
}

// AddSink は通知の送り先を追加する (Discord Bridge と承認コンソールの両方へ配る)。
func (r *opencodeNoticeRelay) AddSink(sink opencodeNoticeSink) {
	if r == nil || sink == nil {
		return
	}
	r.mu.Lock()
	r.sinks = append(r.sinks, sink)
	r.mu.Unlock()
}

func copyNoticeSinks(sinks []opencodeNoticeSink) []opencodeNoticeSink {
	if len(sinks) == 0 {
		return nil
	}
	return append([]opencodeNoticeSink(nil), sinks...)
}

func notifyNoticeSinks(sinks []opencodeNoticeSink, key string, msg console.Msg) {
	for _, sink := range sinks {
		sink.Notify(key, msg)
	}
}

func notifyNoticeSettledSinks(sinks []opencodeNoticeSink, key string, msg console.Msg) {
	for _, sink := range sinks {
		sink.NotifySettled(key, msg)
	}
}

// SetFormsObserver は未回答フォームの一覧が変わるたびに呼ぶ関数を設定する。
// 設定時点の一覧も 1 回渡す。
func (r *opencodeNoticeRelay) SetFormsObserver(fn func([]console.OpenCodeForm)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.formsObserver = fn
	r.mu.Unlock()
	if fn != nil {
		fn(r.ActiveForms())
	}
}

// ActiveForms は未回答のフォーム (回答待ち・未決着) を順に返す。
func (r *opencodeNoticeRelay) ActiveForms() []console.OpenCodeForm {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activeFormsLocked()
}

func (r *opencodeNoticeRelay) activeFormsLocked() []console.OpenCodeForm {
	type item struct {
		created time.Time
		form    console.OpenCodeForm
	}
	items := make([]item, 0, len(r.forms))
	for key, f := range r.forms {
		if f == nil || f.result != nil {
			continue
		}
		id := strings.TrimPrefix(key, "opencode:")
		items = append(items, item{
			created: f.created,
			form: console.OpenCodeForm{
				ID: id, SessionID: f.sessionID, Title: f.title, Summary: f.summary,
			},
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].created.Equal(items[j].created) {
			return items[i].created.Before(items[j].created)
		}
		return items[i].form.ID < items[j].form.ID
	})
	out := make([]console.OpenCodeForm, 0, len(items))
	for _, it := range items {
		out = append(out, it.form)
	}
	return out
}

func (r *opencodeNoticeRelay) notifyForms() {
	if r == nil {
		return
	}
	r.mu.Lock()
	obs := r.formsObserver
	var forms []console.OpenCodeForm
	if obs != nil {
		forms = r.activeFormsLocked()
	}
	r.mu.Unlock()
	if obs != nil {
		obs(forms)
	}
}

func opencodeNoticeFormSummary(fields []console.NoticeField) string {
	parts := make([]string, 0, len(fields))
	for _, f := range fields {
		text := normalizeAnswerText(f.Text)
		if text == "" {
			continue
		}
		if f.Label != "" {
			text = f.Label + ": " + text
		}
		parts = append(parts, text)
	}
	return truncateNoticeText(strings.Join(parts, " / "), 300)
}

func opencodeNoticeFormTitle(ev opencodeFormEvent, kind string) string {
	if title := strings.TrimSpace(ev.Title); title != "" {
		return truncateNoticeText(title, 200)
	}
	switch kind {
	case "question":
		return "質問"
	case "websearch":
		return "Web 検索の許可"
	default:
		return "OpenCode の入力待ち"
	}
}

func opencodeEventsHandler(relay *opencodeNoticeRelay) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if relay == nil {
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
		case "replied", "cancelled", "failed":
			relay.Settled(key, ev)
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// opencodeWaitHandler はプラグインが Discord からの回答を待つ long-poll。
// 回答が来るか 25 秒経つと JSON を返し、プラグインは pending なら張り直す。
func opencodeWaitHandler(relay *opencodeNoticeRelay) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if relay == nil || !relay.hasSink() {
			writeOpencodeWaitResult(w, opencodeWaitResult{Status: "unavailable"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, opencodeWaitMaxBody)
		req, err := decodeOpencodeWaitRequest(r.Body)
		if err != nil {
			http.Error(w, "opencode wait が不正", http.StatusBadRequest)
			return
		}
		res, ok := relay.Wait(r.Context(), "opencode:"+req.FormID, opencodeWaitChunk)
		if !ok {
			return
		}
		writeOpencodeWaitResult(w, res)
	})
}

func writeOpencodeWaitResult(w http.ResponseWriter, res opencodeWaitResult) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(res)
}

func decodeOpencodeWaitRequest(body io.Reader) (opencodeWaitRequest, error) {
	var req opencodeWaitRequest
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return req, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return req, errors.New("末尾に余分なデータがある")
	}
	if !opencodeFormIDRe.MatchString(req.FormID) {
		return req, errors.New("form_id が不正")
	}
	return req, nil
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
	case "created", "replied", "cancelled", "failed":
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
	if r == nil {
		return
	}
	kind := opencodeNoticeKind(ev.Kind)
	fields, order, labels := opencodeNoticeFields(ev, kind)
	inputs := opencodeNoticeInputs(ev)
	summary := opencodeNoticeFormSummary(fields)
	title := opencodeNoticeFormTitle(ev, kind)
	interactive := opencodeNoticeInteractive(inputs)
	r.mu.Lock()
	sinks := copyNoticeSinks(r.sinks)
	if interactive {
		activeCount := 0
		for _, f := range r.forms {
			if f != nil && f.interactive && f.result == nil {
				activeCount++
			}
		}
		if activeCount >= opencodeMaxInteractiveForms {
			interactive = false
		}
	}
	if len(r.forms) >= opencodeMaxActiveForms {
		r.evictOldestLocked()
	}
	r.forms[key] = &opencodeActiveForm{
		order: order, labels: labels, kind: kind,
		sessionID: strings.TrimSpace(ev.SessionID), title: title, summary: summary,
		created: r.now(), interactive: interactive,
		waiters: map[chan opencodeWaitResult]struct{}{},
	}
	r.mu.Unlock()
	notifyNoticeSinks(sinks, key, console.Msg{
		Type: "notice", NoticeKey: key, NoticeKind: kind, NoticeFields: fields,
		NoticeInteractive: interactive, NoticeInputs: inputs,
	})
	r.notifyForms()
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
	if r == nil {
		return
	}
	r.mu.Lock()
	sinks := copyNoticeSinks(r.sinks)
	active := r.forms[key]
	if active != nil {
		wakeOpencodeWaitersLocked(active, opencodeWaitResult{Status: "settled"})
		delete(r.forms, key)
	}
	r.mu.Unlock()
	if active != nil {
		r.notifyForms()
	}
	if len(sinks) == 0 {
		return
	}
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
	case "failed":
		statusText = "回答を送信できなかった"
		if msg := normalizeAnswerText(ev.Message); msg != "" {
			statusText += ": " + truncateNoticeText(msg, 300)
		}
		status = access.Denied
	default:
		return
	}
	statusText = truncateNoticeText(statusText, opencodeMaxStatusRunes)
	notifyNoticeSettledSinks(sinks, key, console.Msg{
		Type: "noticesettled", NoticeKey: key, NoticeKind: kind, NoticeStatus: statusText, Status: status,
	})
}

// Wait は Discord からの回答 (またはフォームの決着) を timeout まで待つ。
// ok=false は呼び出し元のリクエストが切断されたことを表す。
func (r *opencodeNoticeRelay) Wait(ctx context.Context, key string, timeout time.Duration) (opencodeWaitResult, bool) {
	if r == nil {
		return opencodeWaitResult{Status: "unavailable"}, true
	}
	ch := make(chan opencodeWaitResult, 1)
	r.mu.Lock()
	if len(r.sinks) == 0 {
		r.mu.Unlock()
		return opencodeWaitResult{Status: "unavailable"}, true
	}
	active := r.forms[key]
	if active == nil {
		r.mu.Unlock()
		return opencodeWaitResult{Status: "settled"}, true
	}
	if !active.interactive {
		r.mu.Unlock()
		return opencodeWaitResult{Status: "unavailable"}, true
	}
	if active.result != nil {
		res := *active.result
		r.mu.Unlock()
		return res, true
	}
	if active.waiters == nil {
		active.waiters = map[chan opencodeWaitResult]struct{}{}
	}
	active.waiters[ch] = struct{}{}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		if active.waiters != nil {
			delete(active.waiters, ch)
		}
		r.mu.Unlock()
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res, true
	case <-timer.C:
		return opencodeWaitResult{Status: "pending"}, true
	case <-ctx.Done():
		return opencodeWaitResult{}, false
	}
}

// ApplyDecision は Discord のモーダルから返ったフォーム回答を待ち手へ配る。
// 対象のフォームがもう無い (画面側で決着済みなど) 場合は false を返す。
func (r *opencodeNoticeRelay) ApplyDecision(msg console.Msg) (bool, error) {
	if msg.Type != opencodeNoticeAnswerDecision {
		return false, nil
	}
	if r == nil {
		return false, nil
	}
	key := strings.TrimSpace(msg.NoticeKey)
	if key == "" {
		return false, nil
	}
	r.mu.Lock()
	active := r.forms[key]
	if active == nil || !active.interactive || active.result != nil {
		r.mu.Unlock()
		return false, nil
	}
	res := opencodeWaitResult{Status: "answered", Answer: msg.NoticeAnswer}
	if msg.Status == access.Denied {
		res = opencodeWaitResult{Status: "cancelled", Message: msg.NoticeStatus}
	}
	active.result = &res
	wakeOpencodeWaitersLocked(active, res)
	r.mu.Unlock()
	r.notifyForms()
	return true, nil
}

func wakeOpencodeWaitersLocked(active *opencodeActiveForm, res opencodeWaitResult) {
	if active == nil {
		return
	}
	for ch := range active.waiters {
		select {
		case ch <- res:
		default:
		}
	}
}

// opencodeDecisionApplier は Bridge からの判断を、フォーム回答なら中継へ、
// それ以外は従来どおり承認コンソールへ渡す。
type opencodeDecisionApplier struct {
	approvals decisionApplier
	relay     *opencodeNoticeRelay
}

type decisionApplier interface {
	ApplyDecision(console.Msg) (bool, error)
}

func (a opencodeDecisionApplier) ApplyDecision(msg console.Msg) (bool, error) {
	if msg.Type == opencodeNoticeAnswerDecision {
		return a.relay.ApplyDecision(msg)
	}
	if a.approvals == nil {
		return false, nil
	}
	return a.approvals.ApplyDecision(msg)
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
		label := opencodeFieldLabel(f, i)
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

func opencodeFieldLabel(f opencodeFormField, i int) string {
	key := strings.TrimSpace(f.Key)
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
	return truncateNoticeText(label, 80)
}

func opencodeNoticeInputs(ev opencodeFormEvent) []console.NoticeInput {
	inputs := make([]console.NoticeInput, 0, len(ev.Fields))
	for i, f := range ev.Fields {
		if i >= opencodeMaxNoticeFields {
			break
		}
		key := strings.TrimSpace(f.Key)
		if key == "" {
			continue
		}
		typ := strings.TrimSpace(f.Type)
		if typ == "" {
			typ = "string"
		}
		opts := make([]console.NoticeOption, 0, len(f.Options))
		for j, opt := range f.Options {
			if j >= opencodeMaxNoticeOptions {
				break
			}
			label := strings.TrimSpace(opt.Label)
			value := strings.TrimSpace(opt.Value)
			if value == "" {
				value = label
			}
			if label == "" {
				label = value
			}
			if label == "" && value == "" {
				continue
			}
			opts = append(opts, console.NoticeOption{
				Label: label, Value: value, Description: strings.TrimSpace(opt.Description),
			})
		}
		inputs = append(inputs, console.NoticeInput{
			Key: key, Label: opencodeFieldLabel(f, i), Type: typ,
			Required: f.Required, Custom: f.Custom, Multiple: f.Multiple,
			Options: opts,
		})
	}
	return inputs
}

func opencodeNoticeInteractive(inputs []console.NoticeInput) bool {
	if len(inputs) == 0 || len(inputs) > opencodeMaxModalInputs {
		return false
	}
	for _, in := range inputs {
		switch in.Type {
		case "string", "number", "integer", "boolean", "multiselect":
		default:
			return false
		}
	}
	return true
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
