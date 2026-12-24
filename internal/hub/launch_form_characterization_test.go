package hub

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/paths"
)

// このファイルのテストは DRY 項目 7 の起動フォームの現行挙動 (options 応答、
// 表示項目と順序、初期値、送信ペイロード) を固定する。第 1 段階で現状を固定し、
// 第 2 段階で agents / defaults の追加に合わせて更新した。
// JS の実行基盤がこのリポジトリに無いため、HTML/JS は配信される本文と
// 同梱資産を Go 側で検証する。

type pinnedLaunchAgent struct {
	Name    string `json:"name"`
	Label   string `json:"label"`
	Default bool   `json:"default"`
}

type pinnedLaunchDefaults struct {
	Agent      string `json:"agent"`
	CPUs       int    `json:"cpus"`
	MemMiB     int    `json:"mem_mib"`
	Remote     bool   `json:"remote"`
	NestedVirt bool   `json:"nested_virt"`
	PRApproval bool   `json:"pr_approval"`
}

type pinnedLaunchOptions struct {
	AllowedHosts []string `json:"allowed_hosts"`
	DefaultURLs  []string `json:"default_urls"`
	Tools        []struct {
		Name    string `json:"name"`
		Enabled bool   `json:"enabled"`
	} `json:"tools"`
	Recipes []struct {
		Name  string `json:"name"`
		Label string `json:"label"`
		Built bool   `json:"built"`
	} `json:"recipes"`
	DefaultRecipe string               `json:"default_recipe"`
	Agents        []pinnedLaunchAgent  `json:"agents"`
	Defaults      pinnedLaunchDefaults `json:"defaults"`
}

func isolateImagePaths(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
}

func getLaunchOptionsRaw(t *testing.T, s *Server) (*http.Response, []byte) {
	t.Helper()
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	oc := operatorClient(t, ts)
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/launch/options", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := oc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

// TestLaunchOptionsResponsePinned は GET /api/launch/options の項目名・並び・
// 初期内容を固定する。存在しない値は null ではなく空配列で返る。
func TestLaunchOptionsResponsePinned(t *testing.T) {
	t.Run("材料あり・未作成", func(t *testing.T) {
		isolateImagePaths(t)
		s := newLaunchTestServer(t, &fakeLaunchProcess{}, []string{"github.com", "gitea.example.com:8443"})
		s.cfg.RemoteRepos.URLs = []string{"https://github.com/nananek/quagent", "https://gitea.example.com/team/app"}
		s.cfg.ExternalTools = []config.ExternalTool{
			{Name: "github", Kind: config.ExternalToolMCP, Enabled: true},
			{Name: "docs", Kind: config.ExternalToolOpenAPI, Enabled: false},
		}
		// AgentCatalog と同じ名前順で渡し、表示順リストに無い名前も末尾に残ることを見る。
		s.cfg.Agents = []AgentInfo{
			{Name: "aaa", Description: "extra-1"},
			{Name: "agy", Description: "VM 内で Antigravity CLI (agy) を自動起動する"},
			{Name: "claude", Description: "VM 内で Claude Code を自動起動する"},
			{Name: "codex", Description: "VM 内で Codex CLI を自動起動する"},
			{Name: "none", Description: "VM 内ではエージェントを自動起動せず、API 中継も提供しない"},
			{Name: "opencode", Description: "VM 内で opencode を自動起動する", Default: true},
			{Name: "zeta", Description: "extra-2"},
		}
		resp, body := getLaunchOptionsRaw(t, s)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/launch/options = %d: %s", resp.StatusCode, body)
		}
		if got := resp.Header.Get("Content-Type"); got != "application/json; charset=utf-8" {
			t.Errorf("Content-Type = %q", got)
		}

		var raw map[string]json.RawMessage
		if err := json.Unmarshal(body, &raw); err != nil {
			t.Fatalf("JSON を読めない: %v: %s", err, body)
		}
		var keys []string
		for k := range raw {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		wantKeys := []string{"agents", "allowed_hosts", "default_recipe", "default_urls", "defaults", "recipes", "tools"}
		if !reflect.DeepEqual(keys, wantKeys) {
			t.Errorf("応答の項目 = %v, want %v", keys, wantKeys)
		}

		var got pinnedLaunchOptions
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("応答を読めない: %v", err)
		}
		if !reflect.DeepEqual(got.AllowedHosts, []string{"github.com", "gitea.example.com:8443"}) {
			t.Errorf("allowed_hosts = %v", got.AllowedHosts)
		}
		if !reflect.DeepEqual(got.DefaultURLs, []string{"https://github.com/nananek/quagent", "https://gitea.example.com/team/app"}) {
			t.Errorf("default_urls = %v", got.DefaultURLs)
		}
		if len(got.Tools) != 2 || got.Tools[0].Name != "github" || !got.Tools[0].Enabled ||
			got.Tools[1].Name != "docs" || got.Tools[1].Enabled {
			t.Errorf("tools = %+v", got.Tools)
		}
		if got.DefaultRecipe != "arch" {
			t.Errorf("default_recipe = %q, want arch", got.DefaultRecipe)
		}
		wantAgents := []pinnedLaunchAgent{
			{Name: "opencode", Label: "opencode", Default: true},
			{Name: "claude", Label: "claude", Default: false},
			{Name: "codex", Label: "codex", Default: false},
			{Name: "agy", Label: "agy", Default: false},
			{Name: "none", Label: "none (自動起動しない)", Default: false},
			{Name: "aaa", Label: "aaa", Default: false},
			{Name: "zeta", Label: "zeta", Default: false},
		}
		if !reflect.DeepEqual(got.Agents, wantAgents) {
			t.Errorf("agents = %+v, want %+v", got.Agents, wantAgents)
		}
		wantDefaults := pinnedLaunchDefaults{
			Agent: "opencode", CPUs: 4, MemMiB: 8192, Remote: false, NestedVirt: false, PRApproval: true,
		}
		if !reflect.DeepEqual(got.Defaults, wantDefaults) {
			t.Errorf("defaults = %+v, want %+v", got.Defaults, wantDefaults)
		}
		if len(got.Recipes) != 1 {
			t.Fatalf("recipes = %+v, want 1 件", got.Recipes)
		}
		wantRecipe := struct {
			Name  string `json:"name"`
			Label string `json:"label"`
			Built bool   `json:"built"`
		}{
			Name:  "arch",
			Label: "arch — Arch Linux (hardened) [未作成: 管理画面で焼く]",
			Built: false,
		}
		if !reflect.DeepEqual(got.Recipes[0], wantRecipe) {
			t.Errorf("recipes[0] = %+v, want %+v", got.Recipes[0], wantRecipe)
		}
	})

	t.Run("空設定でも配列は空配列", func(t *testing.T) {
		isolateImagePaths(t)
		s := newLaunchTestServer(t, &fakeLaunchProcess{}, nil)
		s.cfg.RemoteRepos = nil
		s.cfg.ExternalTools = nil
		resp, body := getLaunchOptionsRaw(t, s)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/launch/options = %d: %s", resp.StatusCode, body)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(body, &raw); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"allowed_hosts", "default_urls", "tools", "agents"} {
			if got := strings.TrimSpace(string(raw[key])); got != "[]" {
				t.Errorf("%s = %s, want []", key, got)
			}
		}
		var got pinnedLaunchOptions
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if got.DefaultRecipe != "arch" || len(got.Recipes) != 1 || got.Recipes[0].Name != "arch" || got.Recipes[0].Built {
			t.Errorf("空設定の recipes/default_recipe = %+v / %q", got.Recipes, got.DefaultRecipe)
		}
		wantDefaults := pinnedLaunchDefaults{
			Agent: "", CPUs: 4, MemMiB: 8192, Remote: false, NestedVirt: false, PRApproval: true,
		}
		if !reflect.DeepEqual(got.Defaults, wantDefaults) {
			t.Errorf("空設定の defaults = %+v, want %+v", got.Defaults, wantDefaults)
		}
	})

	t.Run("既定フラグが無ければ agent は空文字", func(t *testing.T) {
		isolateImagePaths(t)
		s := newLaunchTestServer(t, &fakeLaunchProcess{}, []string{"github.com"})
		s.cfg.Agents = []AgentInfo{{Name: "claude", Description: "VM 内で Claude Code を自動起動する"}}
		_, body := getLaunchOptionsRaw(t, s)
		var got pinnedLaunchOptions
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if got.Defaults.Agent != "" {
			t.Errorf("defaults.agent = %q, want empty", got.Defaults.Agent)
		}
		wantAgents := []pinnedLaunchAgent{{Name: "claude", Label: "claude", Default: false}}
		if !reflect.DeepEqual(got.Agents, wantAgents) {
			t.Errorf("agents = %+v, want %+v", got.Agents, wantAgents)
		}
	})

	t.Run("作成済みイメージのラベル", func(t *testing.T) {
		isolateImagePaths(t)
		dir := paths.ImagesDir()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "base-arch-20260102-030405.qcow2"), []byte("img"), 0o644); err != nil {
			t.Fatal(err)
		}
		s := newLaunchTestServer(t, &fakeLaunchProcess{}, []string{"github.com"})
		_, body := getLaunchOptionsRaw(t, s)
		var got pinnedLaunchOptions
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if len(got.Recipes) != 1 || !got.Recipes[0].Built ||
			got.Recipes[0].Label != "arch — Arch Linux (hardened) [2026-01-02 に作成]" {
			t.Errorf("作成済みレシピ = %+v", got.Recipes)
		}
	})
}

var (
	launchDialogRe = regexp.MustCompile(`(?s)<dialog id="launch-dialog".*?</dialog>`)
	launchIDRe     = regexp.MustCompile(`id="(launch-[^"]+)"`)
	agentSelectRe  = regexp.MustCompile(`(?s)<select id="launch-agent">(.*?)</select>`)
	optionTagRe    = regexp.MustCompile(`(?s)<option value="([^"]+)"([^>]*)>([^<]*)</option>`)
)

func launchTagByID(t *testing.T, html, id string) string {
	t.Helper()
	re := regexp.MustCompile(`(?s)<[a-z]+[^>]*id="` + regexp.QuoteMeta(id) + `"[^>]*>`)
	tag := re.FindString(html)
	if tag == "" {
		t.Fatalf("id=%q のタグが無い:\n%s", id, html)
	}
	return tag
}

func hasHTMLAttr(tag, attr string) bool {
	re := regexp.MustCompile(`\s` + regexp.QuoteMeta(attr) + `(?:\s|=|/?>|$)`)
	return re.MatchString(tag)
}

func renderedSessionsPage(t *testing.T) string {
	t.Helper()
	s := newPasskeyTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	oc := operatorClient(t, ts)
	resp, err := oc.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / = %d: %s", resp.StatusCode, body)
	}
	return string(body)
}

// TestLaunchFormHTMLPinned は配信されるセッション一覧画面の起動フォームが
// 9 項目だけを現行の順で出し、エージェント一覧と初期値を固定していることを
// 確かめる。branch / with_tools / without_tools / allow / local_head は出さない。
func TestLaunchFormHTMLPinned(t *testing.T) {
	page := renderedSessionsPage(t)
	dialog := launchDialogRe.FindString(page)
	if dialog == "" {
		t.Fatalf("launch-dialog が無い:\n%s", page)
	}

	var ids []string
	for _, m := range launchIDRe.FindAllStringSubmatch(dialog, -1) {
		ids = append(ids, m[1])
	}
	wantIDs := []string{
		"launch-dialog", "launch-title", "launch-presets",
		"launch-urls", "launch-allowed", "launch-pr-approval",
		"launch-image", "launch-agent", "launch-remote",
		"launch-tools-field", "launch-tools", "launch-cpus", "launch-mem",
		"launch-nested", "launch-status", "launch-cancel", "launch-submit",
	}
	if !reflect.DeepEqual(ids, wantIDs) {
		t.Errorf("起動フォームの要素順 = %v, want %v", ids, wantIDs)
	}
	for _, absent := range []string{`id="launch-branch"`, `id="launch-with-tools"`, `id="launch-without-tools"`, `id="launch-allow"`, `id="launch-local-head"`} {
		if strings.Contains(dialog, absent) {
			t.Errorf("起動フォームに出さないはずの項目 %s がある", absent)
		}
	}

	// エージェント一覧は HTML に固定されている (API から組み立てていない)。
	agentSelect := agentSelectRe.FindStringSubmatch(dialog)
	if agentSelect == nil {
		t.Fatal("launch-agent の select が無い")
	}
	type agentOpt struct {
		value    string
		selected bool
		text     string
	}
	var agentOpts []agentOpt
	for _, m := range optionTagRe.FindAllStringSubmatch(agentSelect[1], -1) {
		agentOpts = append(agentOpts, agentOpt{value: m[1], selected: hasHTMLAttr(m[2], "selected"), text: strings.TrimSpace(m[3])})
	}
	wantAgents := []agentOpt{
		{"opencode", true, "opencode"},
		{"claude", false, "claude"},
		{"codex", false, "codex"},
		{"agy", false, "agy"},
		{"none", false, "none (自動起動しない)"},
	}
	if !reflect.DeepEqual(agentOpts, wantAgents) {
		t.Errorf("エージェント選択肢 = %+v, want %+v", agentOpts, wantAgents)
	}

	// ベースイメージは API 取得前および取得失敗時用に arch だけが静的にある。
	imageStart := strings.Index(dialog, `<select id="launch-image">`)
	if imageStart < 0 {
		t.Fatal("launch-image の select が無い")
	}
	imageEnd := strings.Index(dialog[imageStart:], "</select>")
	if imageEnd < 0 {
		t.Fatal("launch-image の select の終端が無い")
	}
	imageSelect := dialog[imageStart : imageStart+imageEnd]
	var imageVals []string
	for _, m := range optionTagRe.FindAllStringSubmatch(imageSelect, -1) {
		imageVals = append(imageVals, m[1])
	}
	if !reflect.DeepEqual(imageVals, []string{"arch"}) {
		t.Errorf("ベースイメージの静的選択肢 = %v, want [arch]", imageVals)
	}

	// 初期値 (HTML の属性)。
	prTag := launchTagByID(t, dialog, "launch-pr-approval")
	if !hasHTMLAttr(prTag, "checked") {
		t.Errorf("PR 承認の checkbox が初期状態でcheckedでない: %s", prTag)
	}
	if hasHTMLAttr(launchTagByID(t, dialog, "launch-remote"), "checked") {
		t.Error("remote login が初期状態で checked")
	}
	if hasHTMLAttr(launchTagByID(t, dialog, "launch-nested"), "checked") {
		t.Error("nested virt が初期状態で checked")
	}
	cpusTag := launchTagByID(t, dialog, "launch-cpus")
	if !strings.Contains(cpusTag, `value="4"`) || !strings.Contains(cpusTag, `min="1"`) || !strings.Contains(cpusTag, `max="64"`) {
		t.Errorf("CPU の初期値・範囲が違う: %s", cpusTag)
	}
	memTag := launchTagByID(t, dialog, "launch-mem")
	if !strings.Contains(memTag, `value="8192"`) || !strings.Contains(memTag, `min="256"`) || !strings.Contains(memTag, `max="262144"`) || !strings.Contains(memTag, `step="256"`) {
		t.Errorf("メモリの初期値・範囲が違う: %s", memTag)
	}
	toolsField := launchTagByID(t, dialog, "launch-tools-field")
	if !hasHTMLAttr(toolsField, "hidden") {
		t.Errorf("外部ツール欄が初期状態で hidden でない: %s", toolsField)
	}
}

func containsAll(t *testing.T, what, body string, wants []string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Errorf("%s に %q が無い", what, want)
		}
	}
}

// TestLaunchFormScriptPinned は app.js の起動フォームが options 応答から
// 選択肢・初期値を組み立て、送信ペイロードを現行どおり作ることを固定する。
func TestLaunchFormScriptPinned(t *testing.T) {
	js := readAsset(t, "assets/app.js")
	start := strings.Index(js, "function initLaunch() {")
	end := strings.Index(js, "\n  initLaunch();")
	if start < 0 || end <= start {
		t.Fatal("app.js に initLaunch の区間が無い")
	}
	launchJS := js[start:end]

	// options はダイアログを開いたときに 1 回だけ取得し、失敗しても
	// 静的な初期値のまま起動を続ける (再取得しない)。
	containsAll(t, "initLaunch", launchJS, []string{
		`let optionsLoaded = false;`,
		`let toolsAvailable = false;`,
		`if (optionsLoaded) return;`,
		`optionsLoaded = true;`,
		`const res = await fetch("/api/launch/options", { credentials: "same-origin" });`,
		`if (!res.ok) return;`,
		`openBtn.addEventListener("click", () => {`,
		`if (!dialog.open) dialog.showModal();`,
		`loadLaunchOptions();`,
	})
	if !regexp.MustCompile(`} catch \(e\) \{\s*// 材料が取れなくても自由入力で起動は続けられる。\s*\}`).MatchString(launchJS) {
		t.Error("options 取得失敗時の catch が現行どおり黙って継続する形でない")
	}
	for _, agentName := range []string{`"opencode"`, `"claude"`, `"codex"`, `"agy"`} {
		if strings.Contains(launchJS, agentName) {
			t.Errorf("起動フォームの JS にエージェント名 %s がハードコードされている", agentName)
		}
	}

	// options 応答の組み立て。
	containsAll(t, "initLaunch (options)", launchJS, []string{
		`const launchDefaults = (data.defaults && typeof data.defaults === "object") ? data.defaults : {};`,
		`const agentList = Array.isArray(data.agents) ? data.agents : [];`,
		`if (agentEl && agentList.length > 0) {`,
		`agentEl.textContent = "";`,
		`opt.value = a.name;`,
		`opt.textContent = a.label || a.name;`,
		`if (a.default) selectedAgent = a.name;`,
		`if (!selectedAgent) selectedAgent = launchDefaults.agent || "";`,
		`if (selectedAgent) agentEl.value = selectedAgent;`,
		`if (Number.isFinite(launchDefaults.cpus)) {`,
		`const cpusEl = document.getElementById("launch-cpus");`,
		`if (cpusEl) cpusEl.value = String(launchDefaults.cpus);`,
		`if (Number.isFinite(launchDefaults.mem_mib)) {`,
		`const memEl = document.getElementById("launch-mem");`,
		`if (memEl) memEl.value = String(launchDefaults.mem_mib);`,
		`const remoteEl = document.getElementById("launch-remote");`,
		`if (remoteEl && typeof launchDefaults.remote === "boolean") remoteEl.checked = launchDefaults.remote;`,
		`const nestedEl = document.getElementById("launch-nested");`,
		`if (nestedEl && typeof launchDefaults.nested_virt === "boolean") nestedEl.checked = launchDefaults.nested_virt;`,
		`const prEl = document.getElementById("launch-pr-approval");`,
		`if (prEl && typeof launchDefaults.pr_approval === "boolean") prEl.checked = launchDefaults.pr_approval;`,
		`const defaults = Array.isArray(data.default_urls) ? data.default_urls : [];`,
		`if (presetsEl && defaults.length > 0) {`,
		`box.className = "launch-preset";`,
		`box.value = u;`,
		`span.textContent = u;`,
		`const hosts = Array.isArray(data.allowed_hosts) ? data.allowed_hosts : [];`,
		`"許可ホスト: " + hosts.join(", ")`,
		`"許可ホストが未設定です。設定 remote_repos.allowed_hosts が必要です。"`,
		`const toolList = Array.isArray(data.tools) ? data.tools : [];`,
		`if (toolsField && toolsBox && toolList.length > 0) {`,
		`toolsAvailable = true;`,
		`toolsField.hidden = false;`,
		`box.className = "launch-tool";`,
		`box.value = t.name;`,
		`box.checked = !!t.enabled;`,
		`span.textContent = t.name;`,
		`const recipeList = Array.isArray(data.recipes) ? data.recipes : [];`,
		`if (imageEl && recipeList.length > 0) {`,
		`imageEl.textContent = "";`,
		`opt.value = r.name;`,
		`opt.textContent = r.label || r.name;`,
		`if (!r.built && r.name !== data.default_recipe) opt.disabled = true;`,
		`if (data.default_recipe) imageEl.value = data.default_recipe;`,
	})

	// URL の合成、数値とチェックの変換、ツールの特殊処理。
	containsAll(t, "initLaunch (payload 組み立て)", launchJS, []string{
		`const presetUrls = Array.from(document.querySelectorAll(".launch-preset:checked"))`,
		`const typedUrls = (urlsEl ? urlsEl.value : "")`,
		`.split("\n")`,
		`.map((u) => u.trim())`,
		`.filter((u) => u !== "");`,
		`const urls = Array.from(new Set(presetUrls.concat(typedUrls)));`,
		`if (urls.length === 0) {`,
		`statusEl.textContent = "リポジトリ URL を入力してください。";`,
		`const num = (id) => {`,
		`const v = el ? parseInt(el.value, 10) : NaN;`,
		`return Number.isFinite(v) && v > 0 ? v : 0;`,
		`const checked = (id) => {`,
		`let tools = "";`,
		`if (toolsAvailable) {`,
		`const checkedTools = Array.from(document.querySelectorAll(".launch-tool:checked"))`,
		`tools = checkedTools.length > 0 ? checkedTools.join(",") : "none";`,
		`const res = await postJSON("/api/launch", {`,
		`if (!res.ok) {`,
		`const detail = await errorBody(res);`,
		`if (data.startup_url) {`,
		`location.assign(data.startup_url);`,
		`throw new Error("起動応答に起動ログ画面の URL がありません。");`,
	})

	// 送信ペイロードは 10 項目だけをこの順で持つ。branch などは送らない。
	payloadStart := strings.Index(launchJS, `const res = await postJSON("/api/launch", {`)
	if payloadStart < 0 {
		t.Fatal("POST /api/launch の呼び出しが無い")
	}
	payloadEnd := strings.Index(launchJS[payloadStart:], "\n          });")
	if payloadEnd < 0 {
		t.Fatal("POST /api/launch のペイロード終端が無い")
	}
	payload := launchJS[payloadStart : payloadStart+payloadEnd]
	kvRe := regexp.MustCompile(`(?m)^\s*([a-z_]+):\s*(.+),$`)
	var payloadKeys []string
	payloadVals := map[string]string{}
	for _, m := range kvRe.FindAllStringSubmatch(payload, -1) {
		payloadKeys = append(payloadKeys, m[1])
		payloadVals[m[1]] = strings.TrimSpace(m[2])
	}
	wantPayloadKeys := []string{"urls", "agent", "remote", "image", "theme", "cpus", "mem_mib", "tools", "nested_virt", "pr_approval_off"}
	if !reflect.DeepEqual(payloadKeys, wantPayloadKeys) {
		t.Errorf("送信ペイロードの項目順 = %v, want %v:\n%s", payloadKeys, wantPayloadKeys, payload)
	}
	wantPayloadVals := map[string]string{
		"urls":            "urls",
		"agent":           `agentEl ? agentEl.value : ""`,
		"remote":          `checked("launch-remote")`,
		"image":           `imageEl ? imageEl.value : ""`,
		"theme":           `resolvedTheme()`,
		"cpus":            `num("launch-cpus")`,
		"mem_mib":         `num("launch-mem")`,
		"tools":           "tools",
		"nested_virt":     `checked("launch-nested")`,
		"pr_approval_off": `!checked("launch-pr-approval")`,
	}
	for key, want := range wantPayloadVals {
		if got := payloadVals[key]; got != want {
			t.Errorf("payload[%s] = %q, want %q", key, got, want)
		}
	}
}
