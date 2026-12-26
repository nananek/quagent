// Package vmfiles は VM 内のファイル読み出しとエージェントのプロセス状態を
// 確認するための共通プロトコルと操作を提供する。
//
// hub は run が host 側に用意した unix socket へ 1 行の JSON リクエストを送り、
// run は vsock 7000 (guest.Exec) でゲスト内の隠しサブコマンドへ中継する。
// ゲスト側のファイル操作は os.Root を使い、.. や /work /tmp の外を指す symlink
// でルートの外へ出られないようにする。
package vmfiles

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	// GuestCommand は VM 内でファイル操作とプロセス確認を受け付ける隠しサブコマンド。
	GuestCommand = "__files"
	// OpAgentStatus はエージェント本体のプロセスが動いているかを確認する操作。
	OpAgentStatus = "agent_status"
	// GuestPath は VM 内に置かれる quagent バイナリのパス。
	GuestPath = "/usr/local/bin/quagent-guest"

	// MaxRequestBytes は 1 リクエストの JSON の上限。
	MaxRequestBytes = 64 << 10
	// DefaultReadBytes は read_file の limit 省略時の既定値。
	DefaultReadBytes = 64 << 10
	// MaxReadBytes は read_file が 1 回で返す上限。
	MaxReadBytes = 256 << 10
	// MaxListEntries は list_dir が 1 回で返すエントリ数の上限。
	MaxListEntries = 1000
	// MaxPullBytes は pull_file が返せるファイルサイズの上限。
	MaxPullBytes = 8 << 20
)

// Request は run の unix socket とゲストの隠しコマンドがやり取りする要求。
type Request struct {
	Op     string `json:"op"`
	Path   string `json:"path"`
	Offset int64  `json:"offset,omitempty"`
	Limit  int64  `json:"limit,omitempty"`
	// Agent は OpAgentStatus で生存を確かめるエージェント名。
	Agent string `json:"agent,omitempty"`
}

// Entry は list_dir が返す 1 件分の情報。
type Entry struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Size int64  `json:"size"`
}

// Response は要求に対する応答。Error が空でなければ操作は失敗している。
type Response struct {
	Content   string  `json:"content,omitempty"`
	EOF       bool    `json:"eof,omitempty"`
	Size      int64   `json:"size,omitempty"`
	Entries   []Entry `json:"entries,omitempty"`
	Truncated bool    `json:"truncated,omitempty"`
	Encoding  string  `json:"encoding,omitempty"`
	Data      string  `json:"data,omitempty"`
	Running   bool    `json:"running,omitempty"`
	Error     string  `json:"error,omitempty"`
}

// ルートの接頭辞。VM 内のパスはこのどちらかの下に限定する。
var defaultRootPrefixes = []string{"/work", "/tmp"}

type rootSpec struct {
	prefix string
	dir    string
}

// Handler は 1 つのルート集合に対するファイル操作とプロセス確認を実行する。
type Handler struct {
	roots   []rootSpec
	procDir string // 空なら /proc
}

// DefaultHandler は VM 内の /work と /tmp を対象にする Handler を返す。
func DefaultHandler() *Handler {
	roots := make([]rootSpec, 0, len(defaultRootPrefixes))
	for _, p := range defaultRootPrefixes {
		roots = append(roots, rootSpec{prefix: p, dir: p})
	}
	return &Handler{roots: roots}
}

// ValidatePath はパスが /work または /tmp の下を指す絶対パスかを確かめる。
func ValidatePath(raw string) error {
	_, _, err := splitPath(raw, defaultRootPrefixes)
	return err
}

// splitPath は raw をルート接頭辞とその下の相対パスに分ける。
func splitPath(raw string, prefixes []string) (matched, rel string, err error) {
	if strings.TrimSpace(raw) == "" {
		return "", "", errors.New("path を指定してください")
	}
	if strings.ContainsRune(raw, 0) {
		return "", "", errors.New("path に NUL は使えない")
	}
	if !filepath.IsAbs(raw) {
		return "", "", fmt.Errorf("path は絶対パスで指定してください: %s", raw)
	}
	clean := filepath.Clean(raw)
	for _, root := range prefixes {
		if clean == root {
			return root, ".", nil
		}
		if strings.HasPrefix(clean, root+"/") {
			rel := strings.TrimPrefix(clean, root+"/")
			if rel == "" {
				rel = "."
			}
			return root, rel, nil
		}
	}
	return "", "", fmt.Errorf("path は /work または /tmp の下だけを指定できます: %s", raw)
}

// Handle は 1 件の要求を実行して応答を返す。失敗も Response.Error に入れる。
func (h *Handler) Handle(req Request) Response {
	switch req.Op {
	case "read_file":
		return h.readFile(req)
	case "list_dir":
		return h.listDir(req)
	case "pull_file":
		return h.pullFile(req)
	case OpAgentStatus:
		return h.agentStatus(req)
	default:
		return Response{Error: fmt.Sprintf("不明な操作: %q", req.Op)}
	}
}

func (h *Handler) openRoot(raw string) (*os.Root, string, error) {
	prefixes := make([]string, len(h.roots))
	for i, r := range h.roots {
		prefixes[i] = r.prefix
	}
	matched, rel, err := splitPath(raw, prefixes)
	if err != nil {
		return nil, "", err
	}
	for _, r := range h.roots {
		if r.prefix != matched {
			continue
		}
		root, err := os.OpenRoot(r.dir)
		if err != nil {
			return nil, "", fmt.Errorf("ルートを開けない (%s): %w", r.prefix, err)
		}
		return root, rel, nil
	}
	return nil, "", fmt.Errorf("path は /work または /tmp の下だけを指定できます: %s", raw)
}

func (h *Handler) openFile(raw string) (*os.Root, *os.File, error) {
	root, rel, err := h.openRoot(raw)
	if err != nil {
		return nil, nil, err
	}
	f, err := root.Open(rel)
	if err != nil {
		root.Close()
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("ファイルが見つからない: %s", raw)
		}
		return nil, nil, fmt.Errorf("ファイルを開けない (対象外へ出る symlink は拒否): %s: %w", raw, err)
	}
	return root, f, nil
}

func (h *Handler) readFile(req Request) Response {
	if req.Offset < 0 {
		return Response{Error: "offset は 0 以上を指定してください"}
	}
	if req.Limit < 0 {
		return Response{Error: "limit は 0 以上を指定してください"}
	}
	limit := req.Limit
	if limit == 0 {
		limit = DefaultReadBytes
	}
	if limit > MaxReadBytes {
		limit = MaxReadBytes
	}
	root, f, err := h.openFile(req.Path)
	if err != nil {
		return Response{Error: err.Error()}
	}
	defer root.Close()
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Response{Error: fmt.Sprintf("ファイルを調べられない: %v", err)}
	}
	if !info.Mode().IsRegular() {
		return Response{Error: fmt.Sprintf("通常ファイルではない: %s", req.Path)}
	}
	size := info.Size()
	if req.Offset > size {
		return Response{Content: "", EOF: true, Size: size}
	}
	n := min(limit, size-req.Offset)
	if n == 0 {
		return Response{Content: "", EOF: true, Size: size}
	}
	buf := make([]byte, n)
	nRead, err := f.ReadAt(buf, req.Offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return Response{Error: fmt.Sprintf("ファイルを読めない: %v", err)}
	}
	content := ""
	if nRead > 0 {
		content = string(buf[:nRead])
	}
	return Response{
		Content: content,
		EOF:     req.Offset+int64(nRead) >= size,
		Size:    size,
	}
}

func (h *Handler) listDir(req Request) Response {
	root, rel, err := h.openRoot(req.Path)
	if err != nil {
		return Response{Error: err.Error()}
	}
	defer root.Close()
	f, err := root.Open(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Response{Error: fmt.Sprintf("ディレクトリが見つからない: %s", req.Path)}
		}
		return Response{Error: fmt.Sprintf("ディレクトリを開けない: %s: %v", req.Path, err)}
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Response{Error: fmt.Sprintf("ディレクトリを調べられない: %v", err)}
	}
	if !info.IsDir() {
		return Response{Error: fmt.Sprintf("ディレクトリではない: %s", req.Path)}
	}
	items, err := f.ReadDir(MaxListEntries + 1)
	if err != nil {
		return Response{Error: fmt.Sprintf("ディレクトリを読めない: %v", err)}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name() < items[j].Name() })
	truncated := len(items) > MaxListEntries
	if truncated {
		items = items[:MaxListEntries]
	}
	entries := make([]Entry, 0, len(items))
	for _, de := range items {
		e := Entry{Name: de.Name()}
		mode := de.Type()
		if fi, ierr := de.Info(); ierr == nil {
			mode = fi.Mode()
			e.Size = fi.Size()
		}
		switch {
		case mode&os.ModeSymlink != 0:
			e.Type = "symlink"
		case mode.IsDir():
			e.Type = "directory"
		case mode.IsRegular():
			e.Type = "file"
		default:
			e.Type = "other"
		}
		entries = append(entries, e)
	}
	return Response{Entries: entries, Truncated: truncated}
}

func (h *Handler) pullFile(req Request) Response {
	root, f, err := h.openFile(req.Path)
	if err != nil {
		return Response{Error: err.Error()}
	}
	defer root.Close()
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Response{Error: fmt.Sprintf("ファイルを調べられない: %v", err)}
	}
	if !info.Mode().IsRegular() {
		return Response{Error: fmt.Sprintf("通常ファイルではない: %s", req.Path)}
	}
	if info.Size() > MaxPullBytes {
		return Response{Error: fmt.Sprintf("ファイルが大きすぎる (%d バイト、上限 %d バイト)", info.Size(), MaxPullBytes)}
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxPullBytes+1))
	if err != nil {
		return Response{Error: fmt.Sprintf("ファイルを読めない: %v", err)}
	}
	if len(data) > MaxPullBytes {
		return Response{Error: fmt.Sprintf("ファイルが大きすぎる (上限 %d バイト)", MaxPullBytes)}
	}
	return Response{
		Size:     int64(len(data)),
		Encoding: "base64",
		Data:     base64.StdEncoding.EncodeToString(data),
	}
}

// agentProcessNames は生存確認の対象にするエージェント本体のプロセス名。
// internal/guest の IsAgentProcess と同じ集合にする。
var agentProcessNames = map[string]bool{
	"opencode": true, "claude": true, "agy": true, "codex": true,
}

// agentStatus は /proc を走査し、指定したエージェント本体のプロセスが生きて
// いるかを返す。ゾンビは生きていないものとして扱う。
func (h *Handler) agentStatus(req Request) Response {
	if !agentProcessNames[req.Agent] {
		return Response{Error: fmt.Sprintf("エージェント名が不正: %q", req.Agent)}
	}
	dir := h.procDir
	if dir == "" {
		dir = "/proc"
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return Response{Error: fmt.Sprintf("プロセス一覧を読めない: %v", err)}
	}
	for _, e := range entries {
		if !e.IsDir() || !isNumeric(e.Name()) {
			continue
		}
		comm, err := os.ReadFile(filepath.Join(dir, e.Name(), "comm"))
		if err != nil || strings.TrimSpace(string(comm)) != req.Agent {
			continue
		}
		if isDeadProc(dir, e.Name()) {
			continue
		}
		return Response{Running: true}
	}
	return Response{Running: false}
}

func isNumeric(s string) bool {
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

// isDeadProc は /proc/<pid>/stat の状態がゾンビ (Z) または死んだ (X/x)
// プロセスか、stat を読めない (既に消えた) かを返す。
func isDeadProc(procDir, pid string) bool {
	b, err := os.ReadFile(filepath.Join(procDir, pid, "stat"))
	if err != nil {
		return true
	}
	i := strings.LastIndexByte(string(b), ')')
	if i < 0 || i+2 >= len(b) {
		return true
	}
	switch b[i+2] {
	case 'Z', 'X', 'x':
		return true
	}
	return false
}

// RunGuest はゲスト内の隠しサブコマンド本体。標準入力の JSON を 1 件読み、
// 結果を標準出力へ 1 行の JSON で書く。
func RunGuest(r io.Reader, w io.Writer) error {
	var req Request
	if err := json.NewDecoder(io.LimitReader(r, MaxRequestBytes)).Decode(&req); err != nil {
		return json.NewEncoder(w).Encode(Response{Error: fmt.Sprintf("リクエストが不正: %v", err)})
	}
	resp := DefaultHandler().Handle(req)
	return json.NewEncoder(w).Encode(resp)
}
