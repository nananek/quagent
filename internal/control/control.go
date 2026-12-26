// Package control は guest 内の quagent CLI が host の承認・PR サービスを呼ぶための
// HTTP API (host 窓口の /cli/) を提供する。MCP ツールと同じ access.Manager と
// PRPublisher を使うので、承認フローや制限は MCP と共有される。
package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/exttool"
	"github.com/nananek/quagent/internal/pr"
)

// Prefix は host 窓口上の API の先頭パス。
const Prefix = "/cli"

// waitChunk は 1 リクエストで待つ上限。CLI 側が pending なら wait を繰り返す。
const waitChunk = 50 * time.Second

// NetRequest はネットワーク許可の申請。
type NetRequest struct {
	Domains []string `json:"domains"`
	Reason  string   `json:"reason"`
}

// WaitRequest は申請の待機・緩和の待機に使う。
type WaitRequest struct {
	RequestID int `json:"request_id"`
}

// ReleaseNetRequest はネットワーク許可の解放。
type ReleaseNetRequest struct {
	Domains []string `json:"domains"`
}

// NetReleaseResult は解放結果。
type NetReleaseResult struct {
	Released []string `json:"released"`
}

// Grant は現在有効な許可 1 件。
type Grant struct {
	Domain    string `json:"domain"`
	ExpiresAt string `json:"expires_at,omitempty"`
}

// NetListResult は有効な許可の一覧。
type NetListResult struct {
	Grants []Grant `json:"grants"`
}

// HeaderRequest はヘッダ・メソッド緩和の申請。
type HeaderRequest struct {
	Host      string   `json:"host"`
	Headers   []string `json:"headers,omitempty"`
	Methods   []string `json:"methods,omitempty"`
	AllowBody bool     `json:"allow_body,omitempty"`
	Reason    string   `json:"reason"`
}

// HeaderReleaseRequest はヘッダ緩和の解放。
type HeaderReleaseRequest struct {
	Host string `json:"host"`
}

// HeaderInfo は有効なヘッダ緩和 1 件。
type HeaderInfo struct {
	Host             string   `json:"host"`
	AllowedHeaders   []string `json:"allowed_headers,omitempty"`
	AllowedMethods   []string `json:"allowed_methods,omitempty"`
	AllowRequestBody bool     `json:"allow_request_body"`
	UserAgent        string   `json:"user_agent,omitempty"`
}

// HeaderListResult は有効なヘッダ緩和の一覧。
type HeaderListResult struct {
	Relaxations []HeaderInfo `json:"relaxations"`
}

// PRRequest は PR 作成・更新の依頼。
type PRRequest struct {
	Repo       string `json:"repo,omitempty"`
	Branch     string `json:"branch"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	Base       string `json:"base,omitempty"`
	FromBranch string `json:"from_branch,omitempty"`
	Draft      *bool  `json:"draft,omitempty"`
	Note       string `json:"note,omitempty"`
}

// ToolListResult はこのセッションへ渡されている外部ツールの一覧。
type ToolListResult struct {
	Tools []exttool.Info `json:"tools"`
}

// ToolCallRequest は外部ツールの呼び出し。
type ToolCallRequest struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// Decision はネットワーク申請・ヘッダ緩和申請の結果。access.Result を平坦化し、
// MCP 版と同じ説明文を message に入れる。
type Decision struct {
	access.Result
	Message string `json:"message"`
}

// PRPublisher は PR の作成・更新 (pr.Publisher)。
type PRPublisher interface {
	Publish(pr.Request) (pr.Result, error)
}

// Handler は /cli/ 以下の API ハンドラを返す。tools はこのセッションへ
// 渡されている外部ツール (remote agent が CLI から呼ぶ)。
func Handler(m *access.Manager, pub PRPublisher, logf func(string), tools *exttool.Registry) http.Handler {
	if logf == nil {
		logf = func(string) {}
	}
	mux := http.NewServeMux()

	mux.HandleFunc("POST "+Prefix+"/net/request", func(w http.ResponseWriter, r *http.Request) {
		var in NetRequest
		if !decode(w, r, &in) {
			return
		}
		req, err := m.Submit(in.Domains, in.Reason)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		res, err := m.Wait(r.Context(), req.ID, waitChunk)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, describeNet(res))
	})

	mux.HandleFunc("POST "+Prefix+"/net/wait", func(w http.ResponseWriter, r *http.Request) {
		var in WaitRequest
		if !decode(w, r, &in) {
			return
		}
		res, err := m.Wait(r.Context(), in.RequestID, waitChunk)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, describeNet(res))
	})

	mux.HandleFunc("POST "+Prefix+"/net/release", func(w http.ResponseWriter, r *http.Request) {
		var in ReleaseNetRequest
		if !decode(w, r, &in) {
			return
		}
		released, err := m.Release(in.Domains)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if released == nil {
			released = []string{}
		}
		writeJSON(w, http.StatusOK, NetReleaseResult{Released: released})
	})

	mux.HandleFunc("GET "+Prefix+"/net/list", func(w http.ResponseWriter, r *http.Request) {
		var out NetListResult
		for d, exp := range m.Grants() {
			g := Grant{Domain: d}
			if exp != 0 {
				g.ExpiresAt = time.Unix(exp, 0).Format(time.RFC3339)
			}
			out.Grants = append(out.Grants, g)
		}
		sort.Slice(out.Grants, func(i, j int) bool { return out.Grants[i].Domain < out.Grants[j].Domain })
		if out.Grants == nil {
			out.Grants = []Grant{}
		}
		writeJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("POST "+Prefix+"/header/request", func(w http.ResponseWriter, r *http.Request) {
		var in HeaderRequest
		if !decode(w, r, &in) {
			return
		}
		req, err := m.SubmitRelaxation(access.Relaxation{
			Host: in.Host, Headers: in.Headers, Methods: in.Methods, AllowBody: in.AllowBody,
		}, in.Reason)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		res, err := m.WaitRelaxation(r.Context(), req.ID, waitChunk)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, describeRelaxation(res))
	})

	mux.HandleFunc("POST "+Prefix+"/header/wait", func(w http.ResponseWriter, r *http.Request) {
		var in WaitRequest
		if !decode(w, r, &in) {
			return
		}
		res, err := m.WaitRelaxation(r.Context(), in.RequestID, waitChunk)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, describeRelaxation(res))
	})

	mux.HandleFunc("POST "+Prefix+"/header/release", func(w http.ResponseWriter, r *http.Request) {
		var in HeaderReleaseRequest
		if !decode(w, r, &in) {
			return
		}
		if err := m.ReleaseRelaxation(in.Host); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"released": in.Host})
	})

	mux.HandleFunc("GET "+Prefix+"/header/list", func(w http.ResponseWriter, r *http.Request) {
		var out HeaderListResult
		for host, rule := range m.Relaxations() {
			out.Relaxations = append(out.Relaxations, HeaderInfo{
				Host: host, AllowedHeaders: nonNil(rule.Allow), AllowedMethods: nonNil(rule.AllowedMethods),
				AllowRequestBody: rule.AllowRequestBody, UserAgent: rule.UserAgent,
			})
		}
		sort.Slice(out.Relaxations, func(i, j int) bool { return out.Relaxations[i].Host < out.Relaxations[j].Host })
		if out.Relaxations == nil {
			out.Relaxations = []HeaderInfo{}
		}
		writeJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("POST "+Prefix+"/pr/create", func(w http.ResponseWriter, r *http.Request) {
		var in PRRequest
		if !decode(w, r, &in) {
			return
		}
		if pub == nil {
			writeError(w, http.StatusServiceUnavailable, "PR サービスが無い")
			return
		}
		res, err := pub.Publish(pr.Request{
			Repo: in.Repo, Branch: in.Branch, Title: in.Title, Body: in.Body, Base: in.Base, FromBranch: in.FromBranch, Draft: in.Draft, Note: in.Note,
		})
		if err != nil {
			logf("PR の作成に失敗 (" + in.Branch + "): " + err.Error())
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if res.Status == pr.StatusQuestion {
			logf("PR の承認で質問が返った (" + in.Branch + "): " + res.Question)
			writeJSON(w, http.StatusOK, res)
			return
		}
		verb := "更新"
		if res.Created {
			verb = "作成"
		}
		state := ""
		if res.Draft {
			state = " (ドラフト)"
		}
		logf(fmt.Sprintf("PR を%s: %s (署名 %d コミット, 本文 %d バイト) %s%s", verb, in.Branch, res.Signed, len(in.Body), res.URL, state))
		writeJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc("GET "+Prefix+"/tool/list", func(w http.ResponseWriter, r *http.Request) {
		out := ToolListResult{Tools: []exttool.Info{}}
		if tools != nil {
			out.Tools = tools.List()
		}
		writeJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("POST "+Prefix+"/tool/call", func(w http.ResponseWriter, r *http.Request) {
		var in ToolCallRequest
		if !decode(w, r, &in) {
			return
		}
		if tools == nil {
			writeError(w, http.StatusNotFound, exttool.ErrUnknownTool.Error()+": "+in.Name)
			return
		}
		res, err := tools.Call(r.Context(), in.Name, in.Arguments)
		if errors.Is(err, exttool.ErrUnknownTool) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	return mux
}

// ToolCallResult は外部ツールの呼び出し結果 (MCP の CallToolResult そのまま)。
type ToolCallResult = mcp.CallToolResult

func describeNet(r access.Result) Decision {
	return describeWith(r, "quagent net request", "quagent net wait", true)
}

func describeRelaxation(r access.Result) Decision {
	return describeWith(r, "quagent header request", "quagent header wait", false)
}

func describeWith(r access.Result, requestCmd, waitCmd string, cooldown bool) Decision {
	out := Decision{Result: r}
	switch r.Status {
	case access.Approved:
		switch {
		case r.Auto:
			out.Message = "Approved without review (previously trusted). This never expires: release it as soon as you are done."
		case r.Kind == access.Once:
			out.Message = fmt.Sprintf("Approved for new connections until %s. Release it as soon as you are done, even before then.", r.ExpiresAt)
		default:
			out.Message = "Approved for the rest of this session. This does not expire: release it as soon as you are done."
		}
	case access.Denied:
		if cooldown {
			out.Message = "Denied by the reviewer. These domains cannot be requested again until the cooldown ends; find another way or explain to the user."
		} else {
			out.Message = "Denied by the reviewer. Find another way or explain to the user."
		}
	case access.Question:
		out.Message = fmt.Sprintf("The reviewer has a question instead of a decision. Answer it in the reason of a new %s call.", requestCmd)
	case access.TimedOut:
		if cooldown {
			out.Message = "Denied because the reviewer did not respond in time (timeout, not an explicit denial). " +
				"These domains cannot be requested again until the cooldown ends."
		} else {
			out.Message = "Denied because the reviewer did not respond in time (timeout, not an explicit denial)."
		}
	case access.Pending:
		out.Message = fmt.Sprintf("Still waiting for the reviewer. Call %s with this request_id to keep waiting.", waitCmd)
	}
	return out
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "リクエストが読めない: "+err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
