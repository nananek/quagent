package hub

import "github.com/nananek/quagent/internal/console"

// sessionTracker はセッション 1 つ分の常設の承認コンソール中継。ブラウザの
// 接続 (handleConsole) とは別に hub が保持し、セッションが登録されている間は
// 常に console.sock へ繋いで承認待ちを approvalRegistry に集める。
type sessionTracker struct {
	sess   *Session
	bridge *consoleBridge
}

// startTracker はセッションの常設中継を用意する。同じセッションの接続が
// 増えたとき (同じ run の別経路) は既存の中継を再利用する。別のセッションに
// 入れ替わったときは古い中継を閉じて申請も捨てる。
func (s *Server) startTracker(sess *Session) *consoleBridge {
	s.trackersMu.Lock()
	defer s.trackersMu.Unlock()
	if cur, ok := s.trackers[sess.ID]; ok {
		if cur.sess == sess {
			return cur.bridge
		}
		cur.bridge.Close()
		s.approvals.dropSession(cur.sess.ID)
	}
	bridge := newConsoleBridge(sess.Console, func(m console.Msg) {
		s.observeConsole(sess, m)
	})
	s.trackers[sess.ID] = &sessionTracker{sess: sess, bridge: bridge}
	return bridge
}

// stopTracker はセッションの常設中継を閉じ、そのセッションの承認待ちを一覧から
// 外す。同じ ID で別のセッションが登録済みなら、そちらには触らない。
func (s *Server) stopTracker(sess *Session) {
	s.trackersMu.Lock()
	cur, ok := s.trackers[sess.ID]
	if ok && cur.sess == sess {
		delete(s.trackers, sess.ID)
	}
	s.trackersMu.Unlock()
	if !ok || cur.sess != sess {
		return
	}
	cur.bridge.Close()
	s.approvals.dropSession(sess.ID)
}

// closeTrackers は hub の終了時に全セッションの中継を閉じる。
func (s *Server) closeTrackers() {
	s.trackersMu.Lock()
	bridges := make([]*consoleBridge, 0, len(s.trackers))
	for id, cur := range s.trackers {
		bridges = append(bridges, cur.bridge)
		delete(s.trackers, id)
	}
	s.trackersMu.Unlock()
	for _, b := range bridges {
		b.Close()
	}
}

// trackerFor は判断を送るための常設中継を返す。無ければ nil。
func (s *Server) trackerFor(sessionID string) *consoleBridge {
	s.trackersMu.Lock()
	defer s.trackersMu.Unlock()
	if cur := s.trackers[sessionID]; cur != nil {
		return cur.bridge
	}
	return nil
}

// observeConsole は常設中継が受けたメッセージを承認待ちの一覧へ反映する。
// 申請と決着以外 (ログなど) は扱わない。停止済みの中継から遅れて届いた
// メッセージは、そのセッションがまだ現役のときだけ反映する。
func (s *Server) observeConsole(sess *Session, m console.Msg) {
	if !s.trackerIsCurrent(sess) {
		return
	}
	if runRequestKinds[m.Type] {
		s.approvals.upsertRun(sess, m)
		return
	}
	if _, ok := runSettlementKinds[m.Type]; ok {
		s.approvals.settleRun(sess.ID, m)
	}
}

// trackerIsCurrent は sess の常設中継がまだ現役かを返す。
func (s *Server) trackerIsCurrent(sess *Session) bool {
	s.trackersMu.Lock()
	defer s.trackersMu.Unlock()
	cur := s.trackers[sess.ID]
	return cur != nil && cur.sess == sess
}
