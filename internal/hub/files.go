package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/nananek/quagent/internal/vmfiles"
)

const (
	filesClientTimeout    = 70 * time.Second
	maxFilesResponseBytes = vmfiles.MaxPullBytes*2 + 1<<20
)

// mcpReadFileIn は read_file の入力。
type mcpReadFileIn struct {
	SessionID string `json:"session_id" jsonschema:"Hub session ID (from list_sessions)"`
	Path      string `json:"path" jsonschema:"Absolute file path in the VM under /work or /tmp"`
	Offset    int    `json:"offset,omitempty" jsonschema:"Byte offset to start reading from (optional, default 0)."`
	Limit     int    `json:"limit,omitempty" jsonschema:"Maximum bytes to return (optional, default 65536, max 262144)."`
}

// mcpListDirIn は list_dir の入力。
type mcpListDirIn struct {
	SessionID string `json:"session_id" jsonschema:"Hub session ID (from list_sessions)"`
	Path      string `json:"path" jsonschema:"Absolute directory path in the VM under /work or /tmp"`
}

// mcpPullFileIn は pull_file の入力。
type mcpPullFileIn struct {
	SessionID string `json:"session_id" jsonschema:"Hub session ID (from list_sessions)"`
	Path      string `json:"path" jsonschema:"Absolute file path in the VM under /work or /tmp"`
}

// mcpReadFileOut は read_file の出力。
type mcpReadFileOut struct {
	Content string `json:"content"`
	EOF     bool   `json:"eof"`
	Size    int64  `json:"size"`
}

// mcpDirEntry は list_dir のエントリ 1 件。
type mcpDirEntry struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Size int64  `json:"size"`
}

// mcpListDirOut は list_dir の出力。
type mcpListDirOut struct {
	Entries   []mcpDirEntry `json:"entries"`
	Truncated bool          `json:"truncated,omitempty"`
}

// mcpPullFileOut は pull_file の出力。内容は base64。
type mcpPullFileOut struct {
	Path          string `json:"path"`
	Size          int64  `json:"size"`
	Encoding      string `json:"encoding"`
	ContentBase64 string `json:"content_base64"`
	DataBase64    string `json:"data_base64"`
	Data          string `json:"data"`
	Content       string `json:"content"`
}

func (s *Server) filesSessionForMCP(sessionID string) (*Session, error) {
	sess, ok := s.reg.get(sessionID)
	if !ok {
		return nil, fmt.Errorf("セッションが見つからない: %s", sessionID)
	}
	if sess.Files == "" {
		return nil, fmt.Errorf("このセッションはファイル操作を使えない: %s", sessionID)
	}
	return sess, nil
}

// validateFilesRequest はファイル操作のパスを中継へ送る前に確かめる。
func validateFilesRequest(req vmfiles.Request) error {
	switch req.Op {
	case "read_file", "list_dir", "pull_file":
		return vmfiles.ValidatePath(req.Path)
	}
	return nil
}

func (s *Server) callSessionFiles(ctx context.Context, sess *Session, req vmfiles.Request) (vmfiles.Response, error) {
	resp, err := s.callSessionFilesRaw(ctx, sess, req)
	if err != nil {
		return resp, err
	}
	if resp.Error != "" {
		return resp, errors.New(resp.Error)
	}
	return resp, nil
}

// callSessionFilesRaw は files.sock へ要求を送り、ゲストの応答をそのまま返す。
// ゲストが Error を返した場合も transport エラーとは分けて呼び出し側へ渡す。
func (s *Server) callSessionFilesRaw(ctx context.Context, sess *Session, req vmfiles.Request) (vmfiles.Response, error) {
	var resp vmfiles.Response
	if err := validateFilesRequest(req); err != nil {
		return resp, err
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", sess.Files)
	if err != nil {
		return resp, fmt.Errorf("ファイル中継に接続できない: %w", err)
	}
	defer c.Close()
	deadline := time.Now().Add(filesClientTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = c.SetDeadline(deadline)
	raw, err := json.Marshal(req)
	if err != nil {
		return resp, err
	}
	if _, err := c.Write(append(raw, '\n')); err != nil {
		return resp, fmt.Errorf("ファイル中継へ要求を送れない: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(c, maxFilesResponseBytes+1))
	if err != nil {
		return resp, fmt.Errorf("ファイル中継の応答を読めない: %w", err)
	}
	if len(data) > maxFilesResponseBytes {
		return resp, errors.New("ファイル中継の応答が大きすぎる")
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return resp, fmt.Errorf("ファイル中継の応答が不正: %w", err)
	}
	return resp, nil
}

func (s *Server) readFileOut(ctx context.Context, in mcpReadFileIn) (mcpReadFileOut, error) {
	if err := vmfiles.ValidatePath(in.Path); err != nil {
		return mcpReadFileOut{}, err
	}
	if in.Offset < 0 {
		return mcpReadFileOut{}, errors.New("offset は 0 以上を指定してください")
	}
	if in.Limit < 0 {
		return mcpReadFileOut{}, errors.New("limit は 0 以上を指定してください")
	}
	limit := in.Limit
	if limit == 0 {
		limit = vmfiles.DefaultReadBytes
	}
	if limit > vmfiles.MaxReadBytes {
		limit = vmfiles.MaxReadBytes
	}
	sess, err := s.filesSessionForMCP(in.SessionID)
	if err != nil {
		return mcpReadFileOut{}, err
	}
	resp, err := s.callSessionFiles(ctx, sess, vmfiles.Request{
		Op: "read_file", Path: in.Path, Offset: int64(in.Offset), Limit: int64(limit),
	})
	if err != nil {
		return mcpReadFileOut{}, err
	}
	return mcpReadFileOut{Content: resp.Content, EOF: resp.EOF, Size: resp.Size}, nil
}

func (s *Server) listDirOut(ctx context.Context, in mcpListDirIn) (mcpListDirOut, error) {
	if err := vmfiles.ValidatePath(in.Path); err != nil {
		return mcpListDirOut{}, err
	}
	sess, err := s.filesSessionForMCP(in.SessionID)
	if err != nil {
		return mcpListDirOut{}, err
	}
	resp, err := s.callSessionFiles(ctx, sess, vmfiles.Request{Op: "list_dir", Path: in.Path})
	if err != nil {
		return mcpListDirOut{}, err
	}
	entries := make([]mcpDirEntry, 0, len(resp.Entries))
	for _, e := range resp.Entries {
		entries = append(entries, mcpDirEntry{Name: e.Name, Type: e.Type, Size: e.Size})
	}
	return mcpListDirOut{Entries: entries, Truncated: resp.Truncated}, nil
}

func (s *Server) pullFileOut(ctx context.Context, in mcpPullFileIn) (mcpPullFileOut, error) {
	if err := vmfiles.ValidatePath(in.Path); err != nil {
		return mcpPullFileOut{}, err
	}
	sess, err := s.filesSessionForMCP(in.SessionID)
	if err != nil {
		return mcpPullFileOut{}, err
	}
	resp, err := s.callSessionFiles(ctx, sess, vmfiles.Request{Op: "pull_file", Path: in.Path})
	if err != nil {
		return mcpPullFileOut{}, err
	}
	return mcpPullFileOut{
		Path: in.Path, Size: resp.Size, Encoding: resp.Encoding,
		ContentBase64: resp.Data, DataBase64: resp.Data, Data: resp.Data, Content: resp.Data,
	}, nil
}
