package hub

import (
	"strings"

	"github.com/nananek/quagent/internal/console"
)

// sessionTracker はセッション 1 つ分の常設の承認コンソール中継。ブラウザの
// 接続 (handleConsole) とは別に hub が保持し、セッションが登録されている間は
// 常に console.sock へ繋いで承認待ちを approvalRegistry に集める。
type sessionTracker struct {
	sess   *Session
	bridge *consoleBridge
	// openCodeForms は run の relay が送ってきた未回答フォームの最新値。
	// formsNotify は変化のたびに閉じて作り直し、待ち手を起こす。
	openCodeForms []console.OpenCodeForm
	formsNotify   chan struct{}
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
		if cur.formsNotify != nil {
			close(cur.formsNotify)
		}
	}
	bridge := newConsoleBridge(sess.Console, func(m console.Msg) {
		s.observeConsole(sess, m)
	})
	s.trackers[sess.ID] = &sessionTracker{
		sess: sess, bridge: bridge, formsNotify: make(chan struct{}),
	}
	return bridge
}

// stopTracker はセッションの常設中継を閉じ、そのセッションの承認待ちを一覧から
// 外す。同じ ID で別のセッションが登録済みなら、そちらには触らない。
func (s *Server) stopTracker(sess *Session) {
	s.trackersMu.Lock()
	cur, ok := s.trackers[sess.ID]
	if !ok || cur.sess != sess {
		s.trackersMu.Unlock()
		return
	}
	delete(s.trackers, sess.ID)
	if cur.formsNotify != nil {
		close(cur.formsNotify)
		cur.formsNotify = nil
	}
	s.trackersMu.Unlock()
	cur.bridge.Close()
	s.approvals.dropSession(sess.ID)
}

// closeTrackers は hub の終了時に全セッションの中継を閉じる。
func (s *Server) closeTrackers() {
	s.trackersMu.Lock()
	bridges := make([]*consoleBridge, 0, len(s.trackers))
	for id, cur := range s.trackers {
		bridges = append(bridges, cur.bridge)
		if cur.formsNotify != nil {
			close(cur.formsNotify)
			cur.formsNotify = nil
		}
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
	if m.Type == openCodeFormsMsgType {
		s.setOpenCodeForms(sess, m.OpenCodeForms)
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

const openCodeFormsMsgType = "opencodeforms"

// setOpenCodeForms は未回答フォームのスナップショットを差し替え、待ち手を起こす。
// 内容が同じなら通知しない。
func (s *Server) setOpenCodeForms(sess *Session, forms []console.OpenCodeForm) {
	s.trackersMu.Lock()
	defer s.trackersMu.Unlock()
	cur := s.trackers[sess.ID]
	if cur == nil || cur.sess != sess {
		return
	}
	if sameOpenCodeForms(cur.openCodeForms, forms) {
		return
	}
	cur.openCodeForms = append([]console.OpenCodeForm(nil), forms...)
	if cur.formsNotify != nil {
		close(cur.formsNotify)
	}
	cur.formsNotify = make(chan struct{})
}

func sameOpenCodeForms(a, b []console.OpenCodeForm) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// openCodeFormsSnapshot は指定した opencode セッションの未回答フォームと、
// 次に変化したとき閉じるチャネルを返す。
func (s *Server) openCodeFormsSnapshot(sessionID, openCodeSession string) ([]openCodePendingForm, <-chan struct{}) {
	s.trackersMu.Lock()
	defer s.trackersMu.Unlock()
	cur := s.trackers[sessionID]
	if cur == nil {
		return nil, nil
	}
	out := []openCodePendingForm{}
	for _, f := range cur.openCodeForms {
		formSession := strings.TrimSpace(f.SessionID)
		if openCodeSession != "" && formSession != openCodeSession {
			continue
		}
		out = append(out, openCodePendingForm{
			Kind:      "form",
			ID:        truncateRunes(f.ID, 128),
			Title:     truncateRunes(f.Title, 200),
			Summary:   truncateRunes(f.Summary, 300),
			SessionID: formSession,
		})
	}
	return out, cur.formsNotify
}

// openCodeWaitingSessions は未回答フォームがある opencode セッション ID の集合を返す。
func (s *Server) openCodeWaitingSessions(sessionID string) map[string]bool {
	pending, _ := s.openCodeFormsSnapshot(sessionID, "")
	out := make(map[string]bool, len(pending))
	for _, p := range pending {
		if p.SessionID != "" {
			out[p.SessionID] = true
		}
	}
	return out
}

// trackerIsCurrent は sess の常設中継がまだ現役かを返す。
func (s *Server) trackerIsCurrent(sess *Session) bool {
	s.trackersMu.Lock()
	defer s.trackersMu.Unlock()
	cur := s.trackers[sess.ID]
	return cur != nil && cur.sess == sess
}
