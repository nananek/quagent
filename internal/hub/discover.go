package hub

import (
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/nananek/quagent/internal/paths"
)

// defaultDiscoverInterval は run の state を走査する間隔。既存の console.sock の
// 再接続 (2 秒) に合わせ、過剰にポーリングしない範囲で早めに拾い直す。
const defaultDiscoverInterval = 2 * time.Second

// discoverTimeout は run の socket へ接続するときの上限。
const discoverTimeout = time.Second

// discoverRuns は起動直後と一定間隔で run の state を走査し、hub の再起動で
// 取り残された run の socket へ能動的に接続して登録を取り直す。古い run や
// 版の違う run も拒否しない (版の確認結果はセッション情報に残す)。
func (s *Server) discoverRuns() {
	s.scanRuns()
	ticker := time.NewTicker(s.discoverInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			s.scanRuns()
		}
	}
}

// scanRuns は paths.RunsDir() の各 run ディレクトリの run.sock を調べる。
// 既に登録中の run と、接続を維持中の socket は重ねて接続しない。
func (s *Server) scanRuns() {
	root := paths.RunsDir()
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		work := filepath.Join(root, e.Name())
		sock := paths.RunSocket(work)
		info, err := os.Lstat(sock)
		if err != nil || info.Mode()&os.ModeSocket == 0 {
			continue
		}
		if !validRunSocketPath(sock) {
			continue
		}
		// 従来の dial 登録で既に生きている run には重ねて接続しない。
		if _, ok := s.reg.get(e.Name()); ok {
			continue
		}
		if !s.markDiscovering(sock) {
			continue
		}
		go s.discoverConn(sock)
	}
}

func (s *Server) markDiscovering(sock string) bool {
	s.discoverMu.Lock()
	defer s.discoverMu.Unlock()
	if s.discovered[sock] {
		return false
	}
	s.discovered[sock] = true
	return true
}

func (s *Server) clearDiscovering(sock string) {
	s.discoverMu.Lock()
	delete(s.discovered, sock)
	s.discoverMu.Unlock()
}

func (s *Server) discoverConn(sock string) {
	defer s.clearDiscovering(sock)
	c, err := net.DialTimeout("unix", sock, discoverTimeout)
	if err != nil {
		return
	}
	select {
	case <-s.done:
		_ = c.Close()
		return
	default:
	}
	s.logf("run の socket を再発見: %s", sock)
	s.handleRegister(c)
}
