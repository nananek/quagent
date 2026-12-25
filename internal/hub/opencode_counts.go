package hub

import (
	"context"
	"sync"
	"time"
)

// openCodeSessionCounts は一覧に出す OpenCode セッションの内訳。
type openCodeSessionCounts struct {
	Busy    int
	Waiting int
	Idle    int
}

func (c openCodeSessionCounts) Total() int { return c.Busy + c.Waiting + c.Idle }

// openCodeListSummary は run セッション 1 件分の OpenCode 一覧表示。
type openCodeListSummary struct {
	Supported bool
	Counts    openCodeSessionCounts
	Failed    bool
}

func (s openCodeListSummary) HasCounts() bool {
	return s.Supported && !s.Failed && s.Counts.Total() > 0
}
func (s openCodeListSummary) None() bool {
	return s.Supported && !s.Failed && s.Counts.Total() == 0
}

// openCodeCountsCacheTTL は一覧表示用の内訳をキャッシュする時間。
// 一覧を開くたびに全 VM の opencode へ問い合わせないようにする。
var openCodeCountsCacheTTL = 10 * time.Second

// openCodeCountsFetchTimeout は一覧表示のために opencode を問い合わせる上限。
var openCodeCountsFetchTimeout = 2 * time.Second

const openCodeCountsFetchWorkers = 4

type openCodeCountsCacheEntry struct {
	sess    *Session
	summary openCodeListSummary
	at      time.Time
}

// openCodeListSummaries は登録中のセッションの OpenCode 内訳を返す。
// キャッシュが新しいセッションは問い合わせず、古いものだけを並列に取得する。
func (s *Server) openCodeListSummaries(sessions []*Session) map[string]openCodeListSummary {
	out := make(map[string]openCodeListSummary, len(sessions))
	now := time.Now()
	var pending []*Session

	s.openCodeCountsMu.Lock()
	for _, sess := range sessions {
		if sess.OpenCode == "" {
			continue
		}
		if entry, ok := s.openCodeCounts[sess.ID]; ok && entry.sess == sess && now.Sub(entry.at) < openCodeCountsCacheTTL {
			out[sess.ID] = entry.summary
			continue
		}
		pending = append(pending, sess)
	}
	s.openCodeCountsMu.Unlock()
	if len(pending) == 0 {
		return out
	}

	ctx, cancel := context.WithTimeout(context.Background(), openCodeCountsFetchTimeout)
	defer cancel()
	results := make([]openCodeListSummary, len(pending))
	jobs := make(chan int)
	workers := openCodeCountsFetchWorkers
	if workers > len(pending) {
		workers = len(pending)
	}
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				counts, ok := s.fetchOpenCodeSessionCounts(ctx, pending[i])
				if ok {
					results[i] = openCodeListSummary{Supported: true, Counts: counts}
				} else {
					results[i] = openCodeListSummary{Supported: true, Failed: true}
				}
			}
		}()
	}
	for i := range pending {
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	now = time.Now()
	current := make(map[string]bool, len(sessions))
	for _, sess := range sessions {
		current[sess.ID] = true
	}
	s.openCodeCountsMu.Lock()
	if s.openCodeCounts == nil {
		s.openCodeCounts = map[string]openCodeCountsCacheEntry{}
	}
	for id := range s.openCodeCounts {
		if !current[id] {
			delete(s.openCodeCounts, id)
		}
	}
	for i, sess := range pending {
		s.openCodeCounts[sess.ID] = openCodeCountsCacheEntry{
			sess: sess, summary: results[i], at: now,
		}
		out[sess.ID] = results[i]
	}
	s.openCodeCountsMu.Unlock()
	return out
}

func (s *Server) fetchOpenCodeSessionCounts(ctx context.Context, sess *Session) (openCodeSessionCounts, bool) {
	sessions, err := s.fetchOpenCodeSessions(ctx, sess)
	if err != nil {
		return openCodeSessionCounts{}, false
	}
	waiting := s.openCodeWaitingSessions(sess.ID)
	var out openCodeSessionCounts
	for _, item := range sessions {
		if waiting[item.ID] {
			out.Waiting++
			continue
		}
		if item.Busy {
			out.Busy++
			continue
		}
		out.Idle++
	}
	return out, true
}
