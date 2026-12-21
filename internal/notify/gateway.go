package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nananek/quagent/internal/ws"
)

const (
	defaultHeartbeatMS = 41250
	gatewayMinBackoff  = time.Second
	gatewayMaxBackoff  = 30 * time.Second
	gatewayReadLimit   = 1 << 20
)

// Interaction は Discord Gateway が送ってくる INTERACTION_CREATE の内容。
type Interaction struct {
	ID            string          `json:"id"`
	Type          int             `json:"type"`
	ApplicationID string          `json:"application_id"`
	Token         string          `json:"token"`
	GuildID       string          `json:"guild_id"`
	ChannelID     string          `json:"channel_id"`
	Message       *InteractionMsg `json:"message"`
	Data          InteractionData `json:"data"`
}

// InteractionMsg は interaction の対象メッセージ。
type InteractionMsg struct {
	ID        string `json:"id"`
	ChannelID string `json:"channel_id"`
}

// InteractionData はボタン押下・モーダル送信のデータ。
type InteractionData struct {
	CustomID      string           `json:"custom_id"`
	ComponentType int              `json:"component_type"`
	Values        []string         `json:"values"`
	Components    []InteractionRow `json:"components"`
}

// InteractionRow はモーダル内のアクション行。
type InteractionRow struct {
	Components []InteractionComponent `json:"components"`
}

// InteractionComponent はモーダルの入力欄。
type InteractionComponent struct {
	CustomID string   `json:"custom_id"`
	Value    string   `json:"value"`
	Values   []string `json:"values"`
}

// Interaction の種類 (Discord API v10)。
const (
	InteractionTypeMessageComponent = 3
	InteractionTypeModalSubmit      = 5
)

type gatewayEnvelope struct {
	Op int             `json:"op"`
	S  *int64          `json:"s"`
	T  string          `json:"t"`
	D  json.RawMessage `json:"d"`
}

type gatewaySession struct {
	id        string
	resumeURL string
	seq       atomic.Int64
}

// RunGateway は Discord Gateway に接続し、INTERACTION_CREATE を onInteraction へ
// 渡す。接続が切れたら Resume (できなければ Identify) で再接続し続ける。
// ctx が終われば接続を閉じて戻る。
func (b *Bot) RunGateway(ctx context.Context, onInteraction func(context.Context, Interaction), logf func(string)) {
	if logf == nil {
		logf = func(string) {}
	}
	var sess gatewaySession
	backoff := gatewayMinBackoff
	for {
		if ctx.Err() != nil {
			return
		}
		gatewayURL := sess.resumeURL
		if gatewayURL == "" {
			u, err := b.GatewayURL(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				logf("Discord Gateway の接続先を取得できない: " + err.Error())
				if !sleepCtx(ctx, backoff) {
					return
				}
				backoff = nextBackoff(backoff)
				continue
			}
			gatewayURL = u
		}
		ready, err := b.gatewayOnce(ctx, gatewayURL, &sess, onInteraction)
		if ready {
			backoff = gatewayMinBackoff
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			logf("Discord Gateway の接続が切れた: " + err.Error())
		}
		if !sleepCtx(ctx, backoff) {
			return
		}
		backoff = nextBackoff(backoff)
	}
}

func nextBackoff(d time.Duration) time.Duration {
	d *= 2
	if d > gatewayMaxBackoff {
		return gatewayMaxBackoff
	}
	return d
}

func (b *Bot) gatewayOnce(ctx context.Context, gatewayURL string, sess *gatewaySession, onInteraction func(context.Context, Interaction)) (bool, error) {
	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	header := http.Header{"User-Agent": {b.userAgent}}
	conn, err := ws.Dial(connCtx, gatewayURL, header)
	if err != nil {
		return false, err
	}
	conn.SetReadLimit(gatewayReadLimit)

	var (
		heartbeatStop func()
		heartbeatWG   sync.WaitGroup
		awaitingAck   atomic.Bool
		ready         bool
	)
	heartbeatStop = func() {}
	defer func() {
		heartbeatStop()
		conn.CloseNow()
		heartbeatWG.Wait()
	}()

	writeFrame := func(v any) error {
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		return conn.Write(connCtx, ws.MessageText, data)
	}
	sendHeartbeat := func() error {
		var d any
		if seq := sess.seq.Load(); seq > 0 {
			d = seq
		}
		return writeFrame(map[string]any{"op": 1, "d": d})
	}
	startHeartbeat := func(intervalMS int) {
		if intervalMS <= 0 {
			intervalMS = defaultHeartbeatMS
		}
		heartbeatStop()
		hctx, hcancel := context.WithCancel(connCtx)
		heartbeatStop = hcancel
		heartbeatWG.Add(1)
		go func() {
			defer heartbeatWG.Done()
			ticker := time.NewTicker(time.Duration(intervalMS) * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-hctx.Done():
					return
				case <-ticker.C:
					if awaitingAck.Swap(true) {
						// 前の Heartbeat に ACK が無い。接続が死んでいるので切る。
						conn.CloseNow()
						return
					}
					if err := sendHeartbeat(); err != nil {
						conn.CloseNow()
						return
					}
				}
			}
		}()
	}
	sendIdentify := func() error {
		return writeFrame(map[string]any{
			"op": 2,
			"d": map[string]any{
				"token":   b.token,
				"intents": 0,
				"properties": map[string]any{
					"os":      "linux",
					"browser": "quagent",
					"device":  "quagent",
				},
			},
		})
	}
	sendResume := func() error {
		var seq any
		if n := sess.seq.Load(); n > 0 {
			seq = n
		}
		return writeFrame(map[string]any{
			"op": 6,
			"d": map[string]any{
				"token":      b.token,
				"session_id": sess.id,
				"seq":        seq,
			},
		})
	}

	for {
		_, data, err := conn.Read(connCtx)
		if err != nil {
			return ready, err
		}
		var frame gatewayEnvelope
		if err := json.Unmarshal(data, &frame); err != nil {
			continue
		}
		if frame.S != nil {
			sess.seq.Store(*frame.S)
		}
		switch frame.Op {
		case 10: // Hello
			var hello struct {
				HeartbeatInterval int `json:"heartbeat_interval"`
			}
			if err := json.Unmarshal(frame.D, &hello); err != nil {
				return ready, err
			}
			startHeartbeat(hello.HeartbeatInterval)
			if sess.id != "" {
				if err := sendResume(); err != nil {
					return ready, err
				}
			} else if err := sendIdentify(); err != nil {
				return ready, err
			}
		case 1: // サーバーからの Heartbeat 要求
			if err := sendHeartbeat(); err != nil {
				return ready, err
			}
		case 11: // Heartbeat ACK
			awaitingAck.Store(false)
		case 7: // Reconnect
			return ready, nil
		case 9: // Invalid Session
			var resumable bool
			_ = json.Unmarshal(frame.D, &resumable)
			if !resumable {
				sess.id = ""
				sess.resumeURL = ""
				sess.seq.Store(0)
			}
			// 再開できる場合も、Discord の案内どおり少し待ってから Resume する。
			_ = sleepCtx(connCtx, time.Second)
			return ready, nil
		case 0: // Dispatch
			switch frame.T {
			case "READY":
				var rd struct {
					SessionID        string `json:"session_id"`
					ResumeGatewayURL string `json:"resume_gateway_url"`
				}
				if err := json.Unmarshal(frame.D, &rd); err == nil {
					if rd.SessionID != "" {
						sess.id = rd.SessionID
					}
					if rd.ResumeGatewayURL != "" {
						if u, err := normalizeGatewayURL(rd.ResumeGatewayURL); err == nil {
							sess.resumeURL = u
						}
					}
					ready = true
				}
			case "RESUMED":
				ready = true
			case "INTERACTION_CREATE":
				var in Interaction
				if err := json.Unmarshal(frame.D, &in); err != nil {
					continue
				}
				if in.ID == "" || in.Token == "" {
					continue
				}
				go onInteraction(ctx, in)
			}
		}
	}
}
