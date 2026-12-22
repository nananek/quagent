package hub

import (
	"bufio"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nananek/quagent/internal/paths"
	"golang.org/x/sys/unix"
)

// ホストのリソース状況 (CPU・メモリ・ストレージ) を集める。Web のリソース
// 画面 (GET /resources) と JSON API (GET /api/resources)、MCP の
// get_resources が同じ結果を返す。取得できない項目はエラーにせず、使用率を
// nil (JSON では欠落) にして「不明」として扱う。

// hostResources はホストのリソース状況一式。
type hostResources struct {
	CPU       cpuResource    `json:"cpu"`
	Memory    memResource    `json:"memory"`
	Disks     []diskResource `json:"disks"`
	UpdatedAt string         `json:"updated_at"`
}

// cpuResource は CPU の使用率と load average。
type cpuResource struct {
	// Percent は直近の短い区間の CPU 使用率 (%)。測れなければ nil。
	Percent *float64 `json:"percent,omitempty"`
	// LoadAvg は 1 / 5 / 15 分の load average。読めなければ nil。
	LoadAvg []float64 `json:"loadavg,omitempty"`
	// Cores は論理 CPU 数。0 は不明。
	Cores int `json:"cores,omitempty"`
}

// memResource はメモリの総量・利用可能量・使用量 (バイト数) と使用率。
type memResource struct {
	TotalBytes     uint64   `json:"total_bytes,omitempty"`
	AvailableBytes uint64   `json:"available_bytes,omitempty"`
	UsedBytes      uint64   `json:"used_bytes,omitempty"`
	Percent        *float64 `json:"percent,omitempty"`
}

// diskResource は 1 つのファイルシステムの総量・空き・使用量 (バイト数)。
// Statfs に失敗した対象は容量がすべて 0 で使用率が nil になる。
type diskResource struct {
	Label      string   `json:"label"`
	Path       string   `json:"path"`
	TotalBytes uint64   `json:"total_bytes,omitempty"`
	FreeBytes  uint64   `json:"free_bytes,omitempty"`
	UsedBytes  uint64   `json:"used_bytes,omitempty"`
	Percent    *float64 `json:"percent,omitempty"`
}

// cpuTimes は /proc/stat の "cpu" 行の累計。idle は idle + iowait。
type cpuTimes struct {
	idle  uint64
	total uint64
}

// parseProcStatCPU は /proc/stat の内容から先頭の "cpu" 行の累計を読む。
func parseProcStatCPU(r io.Reader) (cpuTimes, error) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)
		// fields[0] は "cpu"、続いて user nice system idle iowait irq
		// softirq steal guest guest_nice の順に累計が並ぶ。
		if len(fields) < 6 {
			return cpuTimes{}, errors.New("/proc/stat の cpu 行が短い")
		}
		var t cpuTimes
		for i, f := range fields[1:] {
			v, err := strconv.ParseUint(f, 10, 64)
			if err != nil {
				return cpuTimes{}, err
			}
			t.total += v
			if i == 3 || i == 4 { // idle, iowait
				t.idle += v
			}
		}
		return t, nil
	}
	if err := sc.Err(); err != nil {
		return cpuTimes{}, err
	}
	return cpuTimes{}, errors.New("/proc/stat に cpu 行が無い")
}

// cpuPercentBetween は 2 回の累計から区間の使用率 (%) を出す。カウンタが
// 進んでいなければ nil。
func cpuPercentBetween(a, b cpuTimes) *float64 {
	if b.total <= a.total {
		return nil
	}
	totalDelta := b.total - a.total
	idleDelta := b.idle - a.idle
	if idleDelta > totalDelta {
		idleDelta = totalDelta
	}
	p := math.Round(float64(totalDelta-idleDelta)/float64(totalDelta)*1000) / 10
	return &p
}

// parseMeminfo は /proc/meminfo の内容をバイト数に直して返す。読めない行は
// 飛ばす。
func parseMeminfo(r io.Reader) map[string]uint64 {
	out := map[string]uint64{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		name, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		v, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			continue
		}
		if len(fields) >= 2 && fields[1] == "kB" {
			v *= 1024
		}
		out[name] = v
	}
	return out
}

// parseLoadavg は /proc/loadavg の内容から 1 / 5 / 15 分の load average を読む。
func parseLoadavg(s string) ([]float64, error) {
	fields := strings.Fields(s)
	if len(fields) < 3 {
		return nil, errors.New("/proc/loadavg が短い")
	}
	out := make([]float64, 0, 3)
	for _, f := range fields[:3] {
		v, err := strconv.ParseFloat(f, 64)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// usedPercent は使用率 (%) を小数第 1 位までで出す。総量が 0 なら nil。
func usedPercent(used, total uint64) *float64 {
	if total == 0 {
		return nil
	}
	p := math.Round(float64(used)/float64(total)*1000) / 10
	return &p
}

// diskTarget はストレージの表示対象 1 件。
type diskTarget struct {
	label string
	path  string
}

// resourceDiskTargets はストレージの表示対象 (hub の状態ディレクトリと
// ホーム) を返す。
func resourceDiskTargets() []diskTarget {
	targets := []diskTarget{{label: "状態ディレクトリ", path: paths.StateDir()}}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		targets = append(targets, diskTarget{label: "ホーム", path: home})
	}
	return targets
}

// statfsDev は対象パスのファイルシステムのデバイス番号を返す。
func statfsDev(path string) (uint64, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Dev, true
}

// diskResourceFor は対象パスのファイルシステムの容量を集める。Statfs に
// 失敗したら容量はすべて 0 で使用率は nil になる。
func diskResourceFor(t diskTarget) diskResource {
	d := diskResource{Label: t.label, Path: t.path}
	var sfs unix.Statfs_t
	if err := unix.Statfs(t.path, &sfs); err != nil {
		return d
	}
	d.TotalBytes = sfs.Blocks * uint64(sfs.Bsize)
	d.FreeBytes = sfs.Bavail * uint64(sfs.Bsize)
	if d.TotalBytes >= d.FreeBytes {
		d.UsedBytes = d.TotalBytes - d.FreeBytes
	}
	d.Percent = usedPercent(d.UsedBytes, d.TotalBytes)
	return d
}

// cpuSampleInterval は CPU 使用率を測る 2 回の読み取りの間隔。
var cpuSampleInterval = 200 * time.Millisecond

// collectHostResources はホストのリソース状況を集める。個々の取得に失敗して
// も全体は返し、失敗した項目は不明 (使用率 nil・容量 0) になる。状態
// ディレクトリとホームが同じファイルシステムなら片方だけを出す。
func collectHostResources() hostResources {
	res := hostResources{
		Disks:     []diskResource{},
		UpdatedAt: time.Now().Format(time.RFC3339),
	}
	res.CPU = collectCPU()
	res.Memory = collectMemory()
	seenDev := map[uint64]bool{}
	for _, t := range resourceDiskTargets() {
		if dev, ok := statfsDev(t.path); ok {
			if seenDev[dev] {
				continue
			}
			seenDev[dev] = true
		}
		res.Disks = append(res.Disks, diskResourceFor(t))
	}
	return res
}

// collectCPU は /proc/stat の差分から CPU 使用率を出し、/proc/loadavg の
// load average と論理 CPU 数を添える。
func collectCPU() cpuResource {
	c := cpuResource{Cores: runtime.NumCPU()}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		if la, err := parseLoadavg(string(b)); err == nil {
			c.LoadAvg = la
		}
	}
	first, err := readProcStatCPU()
	if err != nil {
		return c
	}
	time.Sleep(cpuSampleInterval)
	second, err := readProcStatCPU()
	if err != nil {
		return c
	}
	c.Percent = cpuPercentBetween(first, second)
	return c
}

// readProcStatCPU は /proc/stat の "cpu" 行の累計を読む。
func readProcStatCPU() (cpuTimes, error) {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return cpuTimes{}, err
	}
	defer f.Close()
	return parseProcStatCPU(f)
}

// collectMemory は /proc/meminfo からメモリの総量・利用可能量・使用率を出す。
// 使用量は総量から利用可能量を引いた値とする。
func collectMemory() memResource {
	var m memResource
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return m
	}
	defer f.Close()
	info := parseMeminfo(f)
	m.TotalBytes = info["MemTotal"]
	m.AvailableBytes = info["MemAvailable"]
	if m.TotalBytes >= m.AvailableBytes {
		m.UsedBytes = m.TotalBytes - m.AvailableBytes
	}
	m.Percent = usedPercent(m.UsedBytes, m.TotalBytes)
	return m
}

// handleResourcesPage はログイン済みの運用者にリソース画面を返す。設定画面と
// 同じく運用者だけに見せる。
func (s *Server) handleResourcesPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "GET で呼んでください", http.StatusMethodNotAllowed)
		return
	}
	kind, _ := s.authenticate(r)
	switch kind {
	case authOperator:
		s.renderResources(w)
	case authNone:
		s.renderLogin(w, http.StatusUnauthorized)
	default:
		s.unauthorized(w)
	}
}

// renderResources はリソース画面を返す。中身は JS が /api/resources から取る。
func (s *Server) renderResources(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = resourcesTemplate.Execute(w, map[string]string{"Host": s.displayHost()})
}

// handleResourcesAPI はホストのリソース状況を返す (GET /api/resources)。
// 運用者専用で、セッションに束縛された端末や MCP のトークンからは使えない。
func (s *Server) handleResourcesAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "GET で呼んでください", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireOperator(w, r) {
		return
	}
	writeJSON(w, collectHostResources())
}
