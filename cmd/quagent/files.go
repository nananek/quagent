package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/nananek/quagent/internal/guest"
	"github.com/nananek/quagent/internal/vmfiles"
)

const (
	filesGuestTimeout = 60 * time.Second
	filesConnTimeout  = 70 * time.Second
)

// filesRelay は run の作業ディレクトリに置いた unix socket で hub からの
// ファイル読み出し要求を受け、vsock 7000 (guest.Exec) で VM 内へ中継する。
type filesRelay struct {
	sock string
	ln   net.Listener
}

type filesRunner func(raw []byte) ([]byte, error)

// startFilesRelay は sock (0600) で待ち受けを始める。
func startFilesRelay(sock string, g vmGuest, logger func(string, ...any)) (*filesRelay, error) {
	if logger == nil {
		logger = func(string, ...any) {}
	}
	runner := func(raw []byte) ([]byte, error) {
		var out bytes.Buffer
		errOut := &cappedBuffer{max: 64 << 10}
		h := guest.Header{Argv: []string{vmfiles.GuestPath, vmfiles.GuestCommand}}
		err := guest.ExecTimeout(g.cid, h, filesGuestTimeout, bytes.NewReader(raw), &out, errOut)
		if err != nil {
			if msg := bytes.TrimSpace(errOut.Bytes()); len(msg) > 0 {
				return nil, fmt.Errorf("%w: %s", err, msg)
			}
			return nil, err
		}
		return out.Bytes(), nil
	}
	return serveFilesRelay(sock, runner, logger)
}

func serveFilesRelay(sock string, run filesRunner, logger func(string, ...any)) (*filesRelay, error) {
	if logger == nil {
		logger = func(string, ...any) {}
	}
	if dir := filepath.Dir(sock); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		ln.Close()
		_ = os.Remove(sock)
		return nil, err
	}
	r := &filesRelay{sock: sock, ln: ln}
	go r.accept(run, logger)
	return r, nil
}

func (r *filesRelay) accept(run filesRunner, logger func(string, ...any)) {
	const maxConns = 32
	sem := make(chan struct{}, maxConns)
	for {
		c, err := r.ln.Accept()
		if err != nil {
			return
		}
		select {
		case sem <- struct{}{}:
			go func() {
				defer func() { <-sem }()
				handleFilesConn(c, run, logger)
			}()
		default:
			_ = c.Close()
		}
	}
}

func (r *filesRelay) Sock() string { return r.sock }

func (r *filesRelay) Close() {
	if r == nil {
		return
	}
	_ = r.ln.Close()
	_ = os.Remove(r.sock)
}

func handleFilesConn(c net.Conn, run filesRunner, logger func(string, ...any)) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(filesConnTimeout))
	line, err := readFilesLine(c)
	if err != nil {
		writeFilesResponse(c, vmfiles.Response{Error: err.Error()})
		return
	}
	var req vmfiles.Request
	if err := json.Unmarshal(bytes.TrimSpace(line), &req); err != nil {
		writeFilesResponse(c, vmfiles.Response{Error: fmt.Sprintf("リクエストが不正: %v", err)})
		return
	}
	raw, err := json.Marshal(req)
	if err != nil {
		writeFilesResponse(c, vmfiles.Response{Error: err.Error()})
		return
	}
	out, err := run(append(raw, '\n'))
	if err != nil {
		logger("ファイル操作の中継に失敗: %v", err)
		writeFilesResponse(c, vmfiles.Response{Error: fmt.Sprintf("VM でファイル操作を実行できない: %v", err)})
		return
	}
	if len(bytes.TrimSpace(out)) == 0 {
		writeFilesResponse(c, vmfiles.Response{Error: "VM から空の応答が返った"})
		return
	}
	if out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	_, _ = c.Write(out)
}

func readFilesLine(c net.Conn) ([]byte, error) {
	lr := &io.LimitedReader{R: c, N: vmfiles.MaxRequestBytes + 1}
	br := bufio.NewReaderSize(lr, 4096)
	line, err := br.ReadBytes('\n')
	if err != nil && !(errors.Is(err, io.EOF) && len(line) > 0) {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("リクエストが空")
		}
		return nil, fmt.Errorf("リクエストを読めない: %w", err)
	}
	if len(line) > vmfiles.MaxRequestBytes {
		return nil, errors.New("リクエストが大きすぎる")
	}
	return line, nil
}

func writeFilesResponse(w io.Writer, resp vmfiles.Response) {
	_ = json.NewEncoder(w).Encode(resp)
}
