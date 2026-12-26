package hub

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// NewInstanceID は run プロセスの識別子を作る。同じ run が hub への dial と
// hub からの再発見で二重に接続しても、hub が同じセッションとして識別できる。
func NewInstanceID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// RunServer は run の作業ディレクトリにソケットを置き、hub からの接続を待ち受ける。
// hub は再起動後に run の state を走査してこのソケットへ接続し、登録を取り直す。
// 従来の run -> hub の dial 登録も併用でき、その接続も Reissue に使う。
type RunServer struct {
	sock   string
	req    Request
	ln     net.Listener
	logger func(string)

	mu      sync.Mutex
	current *Registration
	closed  bool
}

// ListenRun は sock (0600) で hub からの接続を待ち受ける。接続があると、run は
// 自分の登録情報と登録プロトコルの版を送り、hub の確認 (registered) を受ける。
func ListenRun(sock string, req Request, logger func(string)) (*RunServer, error) {
	if logger == nil {
		logger = func(string) {}
	}
	if dir := filepath.Dir(sock); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	_ = os.Remove(sock)
	l, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		l.Close()
		_ = os.Remove(sock)
		return nil, err
	}
	rs := &RunServer{sock: sock, req: req, ln: l, logger: logger}
	go rs.accept()
	return rs, nil
}

func (rs *RunServer) accept() {
	for {
		c, err := rs.ln.Accept()
		if err != nil {
			return
		}
		go rs.handleConn(c)
	}
}

func (rs *RunServer) handleConn(c net.Conn) {
	enc := json.NewEncoder(c)
	dec := json.NewDecoder(c)
	msg := registerMsg{
		Type: "register", ID: rs.req.ID, Name: rs.req.Name, Repo: rs.req.Repo,
		Agent: rs.req.Agent, Remote: rs.req.Remote, Session: rs.req.Session, Console: rs.req.Console,
		OpenCode: rs.req.OpenCode, Files: rs.req.Files, ThemeFile: rs.req.ThemeFile, Version: rs.req.Version,
		Instance: rs.req.Instance,
	}
	if err := enc.Encode(msg); err != nil {
		c.Close()
		return
	}
	_ = c.SetReadDeadline(time.Now().Add(registerTimeout))
	var rep registerReply
	if err := dec.Decode(&rep); err != nil {
		c.Close()
		rs.logger(fmt.Sprintf("hub からの接続の応答を読めない: %v", err))
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	if rep.Type != "registered" {
		c.Close()
		if rep.Error != "" {
			rs.logger("hub が接続を拒否した: " + rep.Error)
		}
		return
	}
	reg := &Registration{
		conn: c, enc: enc, dec: dec, url: rep.URL,
		HubVersion: rep.Version, HubVersionStatus: versionStatus(rep.Version),
	}
	if reg.HubVersionStatus != VersionMatch {
		rs.logger(fmt.Sprintf("hub の登録プロトコルの版を確認: %s (hub=%d run=%d)",
			reg.HubVersionStatus, reg.HubVersion, ProtocolVersion))
	}
	rs.setCurrent(reg)
	rs.logger(fmt.Sprintf("hub に登録された。スマホから開く: %s", rep.URL))
}

// Attach は run が hub へ dial して得た登録を、この待ち受けの再発行経路にも
// 紐づける。以降 hub が再起動して待ち受け側へ接続し直しても同じように使える。
func (rs *RunServer) Attach(reg *Registration) {
	if reg == nil {
		return
	}
	rs.setCurrent(reg)
}

func (rs *RunServer) setCurrent(reg *Registration) {
	rs.mu.Lock()
	if rs.closed {
		rs.mu.Unlock()
		_ = reg.Close()
		return
	}
	old := rs.current
	rs.current = reg
	rs.mu.Unlock()
	if old != nil && old != reg {
		_ = old.Close()
	}
}

// Reissue は hub に新しいアクセス URL を発行させる。最新の登録接続 (hub からの
// 再発見を含む) を使い、失敗したらその接続を捨てる。
func (rs *RunServer) Reissue() (string, error) {
	rs.mu.Lock()
	reg := rs.current
	rs.mu.Unlock()
	if reg == nil {
		return "", errors.New("hub に接続していない")
	}
	url, err := reg.Reissue()
	if err != nil {
		rs.mu.Lock()
		if rs.current == reg {
			rs.current = nil
		}
		rs.mu.Unlock()
		_ = reg.Close()
		return "", err
	}
	return url, nil
}

// Close は待ち受けと接続を閉じ、ソケットを片付ける。
func (rs *RunServer) Close() {
	rs.mu.Lock()
	if rs.closed {
		rs.mu.Unlock()
		return
	}
	rs.closed = true
	ln := rs.ln
	reg := rs.current
	rs.current = nil
	rs.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
	_ = os.Remove(rs.sock)
	if reg != nil {
		_ = reg.Close()
	}
}
