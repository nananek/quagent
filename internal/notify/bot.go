package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nananek/quagent/internal/console"
)

const (
	// defaultDiscordAPIBaseURL は本物の Discord API v10 の基点。
	defaultDiscordAPIBaseURL = "https://discord.com/api/v10"
	discordUserAgent         = "DiscordBot (https://github.com/nananek/quagent, 1.0)"
	botHTTPTimeout           = 10 * time.Second
	botMaxAttempts           = 3
	botMaxResponseBytes      = 1 << 20
	botMaxRateWait           = 5 * time.Second
)

// BotConfig は Discord Bot クライアントの設定。Token はホスト側だけで使い、
// VM やログには出さない。
type BotConfig struct {
	Token      string
	ChannelID  string
	BaseURL    string // 空なら本物の Discord API v10
	HTTPClient *http.Client
	UserAgent  string
}

// Bot は Discord API (Bot REST) を呼ぶ最小クライアント。
type Bot struct {
	token     string
	channelID string
	baseURL   string
	hc        *http.Client
	userAgent string
}

// NewBot は Bot クライアントを作る。接続先を指定しない場合は本物の Discord に繋ぐ。
func NewBot(cfg BotConfig) (*Bot, error) {
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return nil, errors.New("Discord の Bot トークンが空")
	}
	channelID := strings.TrimSpace(cfg.ChannelID)
	if channelID == "" {
		return nil, errors.New("Discord の channel_id が空")
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultDiscordAPIBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("Discord API の基点 URL が不正: %q", cfg.BaseURL)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("Discord API の基点 URL に userinfo / query / fragment は使えない")
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: botHTTPTimeout}
	}
	ua := strings.TrimSpace(cfg.UserAgent)
	if ua == "" {
		ua = discordUserAgent
	}
	return &Bot{
		token:     token,
		channelID: channelID,
		baseURL:   base,
		hc:        hc,
		userAgent: ua,
	}, nil
}

// ChannelID は承認依頼を投稿するチャンネル ID を返す。
func (b *Bot) ChannelID() string { return b.channelID }

// BaseURL は接続先の API 基点を返す (テスト・ログ用。トークンは含まない)。
func (b *Bot) BaseURL() string { return b.baseURL }

// doJSON は Bot REST を呼ぶ。path は / で始まる API パス。auth=false は
// interaction callback のように Bot 認証を付けない呼び出しに使う。
// 429 と 5xx は上限付きで再試行し、エラーにはトークンや interaction token を
// 含む URL を出さない。
func (b *Bot) doJSON(ctx context.Context, method, path string, payload any, auth bool) ([]byte, error) {
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return nil, err
		}
	}
	for attempt := 0; ; attempt++ {
		var r io.Reader
		if body != nil {
			r = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, b.baseURL+path, r)
		if err != nil {
			// URL に interaction token が含まれることがあるため詳細は返さない。
			return nil, errors.New("Discord API のリクエストを作れない")
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("User-Agent", b.userAgent)
		if auth {
			req.Header.Set("Authorization", "Bot "+b.token)
		}
		resp, err := b.hc.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if attempt+1 < botMaxAttempts {
				if !sleepCtx(ctx, time.Duration(attempt+1)*300*time.Millisecond) {
					return nil, ctx.Err()
				}
				continue
			}
			// url.Error は URL を含み、interaction callback では URL に
			// interaction token が入るため、そのまま返さない。http.Client が
			// 多段に包むことがあるので URL を含む層をすべて剥がす。
			for {
				var ue *url.Error
				if !errors.As(err, &ue) {
					break
				}
				err = ue.Err
			}
			return nil, fmt.Errorf("Discord API に接続できない: %w", err)
		}
		rb, readErr := io.ReadAll(io.LimitReader(resp.Body, botMaxResponseBytes))
		resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("Discord API の応答を読めない: %w", readErr)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return rb, nil
		}
		if resp.StatusCode == http.StatusTooManyRequests && attempt+1 < botMaxAttempts {
			wait := retryAfter(resp, rb)
			if wait <= 0 {
				wait = time.Second
			}
			if wait > botMaxRateWait {
				wait = botMaxRateWait
			}
			if !sleepCtx(ctx, wait) {
				return nil, ctx.Err()
			}
			continue
		}
		if resp.StatusCode >= 500 && attempt+1 < botMaxAttempts {
			if !sleepCtx(ctx, time.Duration(attempt+1)*500*time.Millisecond) {
				return nil, ctx.Err()
			}
			continue
		}
		return nil, fmt.Errorf("Discord API が %s を返した: %s", resp.Status, discordErrorSummary(rb))
	}
}

// retryAfter は 429 応答の待ち時間を返す。JSON の retry_after (秒) を優先し、
// 無ければ X-RateLimit-Reset-After ヘッダを見る。
func retryAfter(resp *http.Response, body []byte) time.Duration {
	var v struct {
		RetryAfter *float64 `json:"retry_after"`
	}
	if json.Unmarshal(body, &v) == nil && v.RetryAfter != nil && *v.RetryAfter > 0 {
		return time.Duration(*v.RetryAfter * float64(time.Second))
	}
	if h := resp.Header.Get("X-RateLimit-Reset-After"); h != "" {
		if sec, err := strconv.ParseFloat(h, 64); err == nil && sec > 0 {
			return time.Duration(sec * float64(time.Second))
		}
	}
	return 0
}

func discordErrorSummary(body []byte) string {
	var v struct {
		Message string `json:"message"`
		Code    int    `json:"code"`
	}
	if json.Unmarshal(body, &v) == nil && v.Message != "" {
		return truncateRunes(console.Sanitize(fmt.Sprintf("%s (code %d)", v.Message, v.Code)), 300)
	}
	return truncateRunes(console.Sanitize(strings.TrimSpace(string(body))), 300)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// GatewayURL は GET /gateway/bot で接続先を取得し、v=10 と encoding=json を補う。
func (b *Bot) GatewayURL(ctx context.Context) (string, error) {
	data, err := b.doJSON(ctx, http.MethodGet, "/gateway/bot", nil, true)
	if err != nil {
		return "", err
	}
	var g struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(data, &g); err != nil {
		return "", fmt.Errorf("Discord Gateway の応答が壊れている: %w", err)
	}
	return normalizeGatewayURL(g.URL)
}

func normalizeGatewayURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("Discord Gateway の URL が空")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("Discord Gateway の URL が不正: %q", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "ws", "wss":
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	default:
		return "", fmt.Errorf("Discord Gateway のスキームが非対応: %q", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("Discord Gateway のホストが空")
	}
	q := u.Query()
	if q.Get("v") == "" {
		q.Set("v", "10")
	}
	if q.Get("encoding") == "" {
		q.Set("encoding", "json")
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// CreateMessage は承認依頼のメッセージを投稿し、その ID を返す。
func (b *Bot) CreateMessage(ctx context.Context, payload any) (string, error) {
	path := "/channels/" + url.PathEscape(b.channelID) + "/messages"
	data, err := b.doJSON(ctx, http.MethodPost, path, payload, true)
	if err != nil {
		return "", err
	}
	var m struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return "", fmt.Errorf("Discord のメッセージ応答が壊れている: %w", err)
	}
	if m.ID == "" {
		return "", errors.New("Discord のメッセージ応答に id が無い")
	}
	return m.ID, nil
}

// EditMessage は元のメッセージを編集して結果を反映する。
func (b *Bot) EditMessage(ctx context.Context, messageID string, payload any) error {
	path := "/channels/" + url.PathEscape(b.channelID) + "/messages/" + url.PathEscape(messageID)
	_, err := b.doJSON(ctx, http.MethodPatch, path, payload, true)
	return err
}

// DeleteMessage は分割して投稿した続きのメッセージを削除する。
func (b *Bot) DeleteMessage(ctx context.Context, messageID string) error {
	path := "/channels/" + url.PathEscape(b.channelID) + "/messages/" + url.PathEscape(messageID)
	_, err := b.doJSON(ctx, http.MethodDelete, path, nil, true)
	return err
}

// InteractionCallback は interaction への応答を送る。interaction token は
// URL に含まれるため、エラーに URL を出さない。
func (b *Bot) InteractionCallback(ctx context.Context, interactionID, token string, payload any) error {
	path := "/interactions/" + url.PathEscape(interactionID) + "/" + url.PathEscape(token) + "/callback"
	_, err := b.doJSON(ctx, http.MethodPost, path, payload, false)
	return err
}
