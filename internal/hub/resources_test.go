package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestParseProcStatCPU は /proc/stat の "cpu" 行から idle (idle + iowait) と
// 合計の累計を読み、2 回の累計から使用率を出すことを確かめる。
func TestParseProcStatCPU(t *testing.T) {
	fixture := "cpu  100 0 100 800 200 0 0 0 0 0\n" +
		"cpu0 50 0 50 400 100 0 0 0 0 0\n" +
		"intr 12345\n"
	got, err := parseProcStatCPU(strings.NewReader(fixture))
	if err != nil {
		t.Fatal(err)
	}
	if got.total != 1200 || got.idle != 1000 {
		t.Errorf("cpu 累計 = %+v, want total=1200 idle=1000", got)
	}

	a := cpuTimes{idle: 1000, total: 1200}
	b := cpuTimes{idle: 1900, total: 2400}
	p := cpuPercentBetween(a, b)
	if p == nil || *p != 25.0 {
		t.Errorf("使用率 = %v, want 25.0", p)
	}
	if p := cpuPercentBetween(a, a); p != nil {
		t.Errorf("進んでいない累計の使用率 = %v, want nil", *p)
	}
	if _, err := parseProcStatCPU(strings.NewReader("intr 1\n")); err == nil {
		t.Error("cpu 行が無い入力でエラーにならない")
	}
}

// TestParseMeminfo は /proc/meminfo の kB 表記をバイト数へ直し、使用率が
// 総量と利用可能量から出ることを確かめる。
func TestParseMeminfo(t *testing.T) {
	fixture := "MemTotal:       16384000 kB\n" +
		"MemFree:         2048000 kB\n" +
		"MemAvailable:    8192000 kB\n" +
		"HugePages_Total:       0\n"
	info := parseMeminfo(strings.NewReader(fixture))
	if info["MemTotal"] != 16384000*1024 {
		t.Errorf("MemTotal = %d, want %d", info["MemTotal"], 16384000*1024)
	}
	if info["MemAvailable"] != 8192000*1024 {
		t.Errorf("MemAvailable = %d, want %d", info["MemAvailable"], 8192000*1024)
	}
	used := info["MemTotal"] - info["MemAvailable"]
	p := usedPercent(used, info["MemTotal"])
	if p == nil || *p != 50.0 {
		t.Errorf("メモリ使用率 = %v, want 50.0", p)
	}
	if p := usedPercent(0, 0); p != nil {
		t.Errorf("総量 0 の使用率 = %v, want nil", *p)
	}
}

// TestParseLoadavg は /proc/loadavg から 1 / 5 / 15 分の値を読むことを確かめる。
func TestParseLoadavg(t *testing.T) {
	got, err := parseLoadavg("0.52 0.58 0.59 2/1234 5678\n")
	if err != nil {
		t.Fatal(err)
	}
	want := []float64{0.52, 0.58, 0.59}
	if len(got) != len(want) {
		t.Fatalf("loadavg = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("loadavg[%d] = %v, want %v", i, got[i], want[i])
		}
	}
	if _, err := parseLoadavg("0.52 0.58\n"); err == nil {
		t.Error("短い入力でエラーにならない")
	}
}

// TestDiskResourceFor は実在するディレクトリでは容量と使用率が取れ、無い
// パスでは使用率が不明 (nil) になることを確かめる。
func TestDiskResourceFor(t *testing.T) {
	d := diskResourceFor(diskTarget{label: "テスト", path: t.TempDir()})
	if d.TotalBytes == 0 || d.Percent == nil {
		t.Errorf("実在するディレクトリの容量が取れない: %+v", d)
	}
	if d.UsedBytes+d.FreeBytes != d.TotalBytes {
		t.Errorf("使用量 + 空き != 総量: %+v", d)
	}
	missing := diskResourceFor(diskTarget{label: "テスト", path: "/nonexistent/quagent-test"})
	if missing.Percent != nil || missing.TotalBytes != 0 {
		t.Errorf("無いパスの容量が不明にならない: %+v", missing)
	}
}

// TestCollectHostResources は収集一式が構造として返ることを確かめる
// (値は環境依存なので、形と最低限の妥当性だけを見る)。
func TestCollectHostResources(t *testing.T) {
	res := collectHostResources()
	if res.UpdatedAt == "" {
		t.Error("updated_at が空")
	}
	if res.CPU.Cores <= 0 {
		t.Errorf("論理 CPU 数 = %d, want > 0", res.CPU.Cores)
	}
	if res.Memory.TotalBytes == 0 {
		t.Error("メモリ総量が取れない")
	}
	if len(res.Disks) == 0 {
		t.Error("ストレージの対象が無い")
	}
}

// TestResourcesPageAuthorization は /resources が運用者認証を必須にし、
// 未認証とワンタイム URL の端末セッションを拒否することを確かめる。
func TestResourcesPageAuthorization(t *testing.T) {
	s := newPasskeyTestServer(t)
	sess := mustTestSession(t, "r1", "repo-one", "/repo/a", "opencode")
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	// 1. 未認証はログイン画面を 401 で返す。
	status, page := getBodyStatus(t, newJarClient(t), ts.URL+"/resources")
	if status != http.StatusUnauthorized {
		t.Errorf("未認証の /resources = %d, want 401", status)
	}
	if !strings.Contains(page, `id="passkey-login"`) {
		t.Errorf("未認証の /resources がログイン画面ではない: %s", page)
	}

	// 2. ワンタイム URL を交換した端末セッションは運用者ではない。
	lc := newJarClient(t)
	resp, err := lc.Get(ts.URL + "/s/" + sess.secret)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	status, page = getBodyStatus(t, lc, ts.URL+"/resources")
	if status != http.StatusUnauthorized {
		t.Errorf("端末セッションの /resources = %d, want 401", status)
	}
	if strings.Contains(page, `data-screen="resources"`) {
		t.Error("端末セッションにリソース画面が返っている")
	}

	// 3. 運用者にはリソース画面を 200 で返す。
	rc := newJarClient(t)
	if resp, body := loginWithPassword(t, rc, ts.URL, testOperatorUsername, testOperatorPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, body)
	}
	status, page = getBodyStatus(t, rc, ts.URL+"/resources")
	if status != http.StatusOK {
		t.Fatalf("運用者の /resources = %d: %s", status, page)
	}
	for _, want := range []string{
		`data-screen="resources"`,
		`href="/resources" class="active" aria-current="page"`,
		`id="resources-list"`,
		`/assets/resources.js`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("運用者の /resources に %s が無い", want)
		}
	}

	// 4. GET 以外は 405。
	resp, _ = postJSON(t, rc, ts.URL+"/resources", nil, nil)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /resources = %d, want 405", resp.StatusCode)
	}
}

// TestResourcesAPIAuthorization は /api/resources が運用者専用で、運用者には
// CPU・メモリ・ストレージの JSON を返すことを確かめる。
func TestResourcesAPIAuthorization(t *testing.T) {
	s := newPasskeyTestServer(t)
	sess := mustTestSession(t, "r1", "repo-one", "/repo/a", "opencode")
	if err := s.reg.add(sess); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	// 未認証と端末セッションは 401。
	if status, _ := getBodyStatus(t, newJarClient(t), ts.URL+"/api/resources"); status != http.StatusUnauthorized {
		t.Errorf("未認証の /api/resources = %d, want 401", status)
	}
	lc := newJarClient(t)
	resp, err := lc.Get(ts.URL + "/s/" + sess.secret)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if status, _ := getBodyStatus(t, lc, ts.URL+"/api/resources"); status != http.StatusUnauthorized {
		t.Errorf("端末セッションの /api/resources = %d, want 401", status)
	}

	// 運用者にはリソースの JSON が返る。
	rc := newJarClient(t)
	if resp, body := loginWithPassword(t, rc, ts.URL, testOperatorUsername, testOperatorPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, body)
	}
	status, body := getBodyStatus(t, rc, ts.URL+"/api/resources")
	if status != http.StatusOK {
		t.Fatalf("運用者の /api/resources = %d: %s", status, body)
	}
	m := decodeJSONMap(t, body)
	cpu, _ := m["cpu"].(map[string]any)
	if cpu == nil {
		t.Fatalf("cpu が無い: %s", body)
	}
	if cpu["cores"] == nil {
		t.Errorf("cpu.cores が無い: %s", body)
	}
	mem, _ := m["memory"].(map[string]any)
	if mem == nil {
		t.Fatalf("memory が無い: %s", body)
	}
	if total, _ := mem["total_bytes"].(float64); total <= 0 {
		t.Errorf("memory.total_bytes = %v, want > 0", mem["total_bytes"])
	}
	disks, _ := m["disks"].([]any)
	if len(disks) == 0 {
		t.Errorf("disks が空: %s", body)
	}
	if m["updated_at"] == nil || m["updated_at"] == "" {
		t.Errorf("updated_at が無い: %s", body)
	}

	// GET 以外は 405。
	resp, _ = postJSON(t, rc, ts.URL+"/api/resources", nil, nil)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /api/resources = %d, want 405", resp.StatusCode)
	}
}

// TestResourcesNavLinks は共通ヘッダのナビゲーションが全画面で
// 「セッション一覧 ｜ 承認待ち ｜ リソース ｜ 設定」の順になることを確かめる。
func TestResourcesNavLinks(t *testing.T) {
	for _, name := range []string{
		"assets/index.html",
		"assets/sessions.html",
		"assets/session_detail.html",
		"assets/settings.html",
		"assets/approvals.html",
		"assets/startup.html",
		"assets/resources.html",
	} {
		html := readAsset(t, name)
		ia := strings.Index(html, `href="/approvals"`)
		ir := strings.Index(html, `href="/resources"`)
		is := strings.Index(html, `href="/settings"`)
		if ia < 0 || ir < 0 || is < 0 {
			t.Errorf("%s のナビに承認待ち・リソース・設定のいずれかが無い", name)
			continue
		}
		if !(ia < ir && ir < is) {
			t.Errorf("%s のナビの並び順が違う (承認待ち=%d, リソース=%d, 設定=%d)", name, ia, ir, is)
		}
		if !strings.Contains(html, ">リソース</a>") {
			t.Errorf("%s にリソースリンクの文言が無い", name)
		}
	}
	resources := readAsset(t, "assets/resources.html")
	if !strings.Contains(resources, `href="/resources" class="active" aria-current="page"`) {
		t.Error("resources.html のリソースリンクが現在位置を示していない")
	}
}

// jsonNumber は JSON 由来の数値を float64 へ寄せる (MCP の構造化出力では
// json.Number や int64 で届くことがある)。
func jsonNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	}
	return 0, false
}

// TestMCPGetResources は MCP の get_resources が Web API と同じ形のリソース
// 状況を返すことを確かめる。
func TestMCPGetResources(t *testing.T) {
	s, token := mcpTestServer(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	session := connectMCP(t, ts.URL, token)

	out := mcpStructured(t, callMCPTool(t, session, "get_resources", map[string]any{}))
	cpu, _ := out["cpu"].(map[string]any)
	if cpu == nil {
		t.Fatalf("get_resources に cpu が無い: %v", out)
	}
	if cpu["cores"] == nil {
		t.Errorf("get_resources の cpu.cores が無い: %v", out)
	}
	mem, _ := out["memory"].(map[string]any)
	if mem == nil {
		t.Fatalf("get_resources に memory が無い: %v", out)
	}
	if total, ok := jsonNumber(mem["total_bytes"]); !ok || total <= 0 {
		t.Errorf("get_resources の memory.total_bytes = %v, want > 0", mem["total_bytes"])
	}
	disks, _ := out["disks"].([]any)
	if len(disks) == 0 {
		t.Errorf("get_resources の disks が空: %v", out)
	}
	if out["updated_at"] == nil || out["updated_at"] == "" {
		t.Errorf("get_resources に updated_at が無い: %v", out)
	}
}
