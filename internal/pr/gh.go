package pr

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// GHForge は gh CLI で GitHub / GitHub Enterprise の PR を扱う。
type GHForge struct {
	Dir string
	// Run は gh を実行する。nil なら RunGH。テストで差し替える。
	Run func(dir string, args ...string) ([]byte, error)
}

func (f *GHForge) run(args ...string) ([]byte, error) {
	run := f.Run
	if run == nil {
		run = RunGH
	}
	return run(f.Dir, args...)
}

// OpenPR は branch に開いている PR を返す。無ければ ok=false。
func (f *GHForge) OpenPR(branch string) (PullRequest, bool, error) {
	out, err := f.run("pr", "view", branch, "--json", "url,state,title,body,number,isDraft")
	if err != nil {
		// gh は PR が無いときにも終了コードを変えるので、出力の文言で見分ける。
		low := strings.ToLower(string(out))
		if strings.Contains(low, "no pull requests found") ||
			strings.Contains(low, "no open pull requests found") {
			return PullRequest{}, false, nil
		}
		return PullRequest{}, false, fmt.Errorf("gh pr view: %v: %s", err, strings.TrimSpace(string(out)))
	}
	var v struct {
		URL     string `json:"url"`
		State   string `json:"state"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		Number  int    `json:"number"`
		IsDraft bool   `json:"isDraft"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return PullRequest{}, false, fmt.Errorf("gh pr view の出力を読めない: %w", err)
	}
	if v.State != "OPEN" || v.URL == "" {
		return PullRequest{}, false, nil
	}
	return PullRequest{URL: v.URL, Number: v.Number, Title: v.Title, Body: v.Body, Draft: v.IsDraft}, true, nil
}

// CreatePR は PR を作成して返す。
func (f *GHForge) CreatePR(branch, base, title, body string, draft bool) (PullRequest, error) {
	args := []string{"pr", "create", "--head", branch, "--base", base,
		"--title", title, "--body", body}
	if draft {
		args = append(args, "--draft")
	}
	out, err := f.run(args...)
	if err != nil {
		return PullRequest{}, fmt.Errorf("gh pr create: %v: %s", err, strings.TrimSpace(string(out)))
	}
	url := strings.TrimSpace(lastLine(string(out)))
	if url == "" {
		return PullRequest{}, fmt.Errorf("gh pr create が URL を返さない: %s", strings.TrimSpace(string(out)))
	}
	return PullRequest{URL: url, Title: title, Body: body, Draft: draft}, nil
}

// EditPR は既存 PR のタイトル・本文を更新する。
//
// gh pr edit は内部の GraphQL 照会に廃止された Projects classic の項目
// (projectCards) が含まれ、現在の GitHub では失敗する。gh の版に依存しない
// よう、REST の PATCH を gh api で叩く。
func (f *GHForge) EditPR(pr PullRequest, title, body string) error {
	if pr.URL == "" {
		return fmt.Errorf("PR の URL が無い")
	}
	owner, repo, number, err := parsePullRequestURL(pr.URL)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("repos/%s/%s/pulls/%d", owner, repo, number)
	out, err := f.run("api", "--method", "PATCH", endpoint,
		"--raw-field", "title="+title, "--raw-field", "body="+body)
	if err != nil {
		return fmt.Errorf("gh api (PATCH %s): %v: %s", endpoint, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// parsePullRequestURL は PR の URL を owner / repo / 番号へ分解する。
// https://<ホスト>/<owner>/<repo>/pull/<番号> の形だけを受け付け、
// それ以外はエラーにする (他の手段へのフォールバックはしない)。
func parsePullRequestURL(raw string) (owner, repo string, number int, err error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", 0, fmt.Errorf("PR の URL を読めない: %w", err)
	}
	parts := strings.Split(u.Path, "/")
	if u.Scheme != "https" || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Port() != "" ||
		len(parts) != 5 || parts[0] != "" || parts[3] != "pull" ||
		!validPRPathName(parts[1], false) || !validPRPathName(parts[2], true) {
		return "", "", 0, fmt.Errorf("PR の URL の形が違う: %s", raw)
	}
	if !isPRNumber(parts[4]) {
		return "", "", 0, fmt.Errorf("PR の URL の番号が読めない: %s", raw)
	}
	number, err = strconv.Atoi(parts[4])
	if err != nil || number <= 0 {
		return "", "", 0, fmt.Errorf("PR の URL の番号が読めない: %s", raw)
	}
	return parts[1], parts[2], number, nil
}

// validPRPathName は PR の URL の owner / repo に使える文字だけか確かめる。
// GitHub のログイン名は英数字とハイフン、リポジトリ名はそれに "." と "_"
// を加えた文字だけで構成される。制御文字や区切りが紛れ込んだ URL から
// 意図しないエンドポイントを組み立てないための締め付けである。
func validPRPathName(s string, repo bool) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		switch {
		case 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z', '0' <= r && r <= '9', r == '-':
		case repo && (r == '.' || r == '_'):
		default:
			return false
		}
	}
	return true
}

// isPRNumber は PR 番号の部分が 10 進の数字だけか確かめる。
// strconv.Atoi は先頭の符号も受け付けるため、そのままでは通さない。
func isPRNumber(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// SetDraft は既存 PR のドラフト状態を変える。解除には gh 2.32 以降が必要。
func (f *GHForge) SetDraft(pr PullRequest, draft bool) error {
	if pr.URL == "" {
		return fmt.Errorf("PR の URL が無い")
	}
	args := []string{"pr", "ready", pr.URL}
	if draft {
		args = append(args, "--undo")
	}
	out, err := f.run(args...)
	if err != nil {
		return fmt.Errorf("gh pr ready: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
