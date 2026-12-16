package control

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/nananek/quagent/internal/pr"
)

// Client はゲスト内の quagent CLI から host の /cli/ API を呼ぶ。
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// NewClient は host 窓口を向いたクライアントを作る。
func NewClient(baseURL, token string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Token:   token,
		HTTP:    &http.Client{Transport: &http.Transport{Proxy: nil}},
	}
}

func (c *Client) do(method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.BaseURL+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Transport: &http.Transport{Proxy: nil}}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("host の窓口に接続できない: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Error != "" {
			return fmt.Errorf("%s", e.Error)
		}
		return fmt.Errorf("host が HTTP %d を返した: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("応答を解析できない: %w", err)
	}
	return nil
}

func (c *Client) NetRequest(in NetRequest) (Decision, error) {
	var out Decision
	err := c.do(http.MethodPost, Prefix+"/net/request", in, &out)
	return out, err
}

func (c *Client) NetWait(id int) (Decision, error) {
	var out Decision
	err := c.do(http.MethodPost, Prefix+"/net/wait", WaitRequest{RequestID: id}, &out)
	return out, err
}

func (c *Client) NetRelease(domains []string) (NetReleaseResult, error) {
	var out NetReleaseResult
	err := c.do(http.MethodPost, Prefix+"/net/release", ReleaseNetRequest{Domains: domains}, &out)
	return out, err
}

func (c *Client) NetList() (NetListResult, error) {
	var out NetListResult
	err := c.do(http.MethodGet, Prefix+"/net/list", nil, &out)
	return out, err
}

func (c *Client) HeaderRequest(in HeaderRequest) (Decision, error) {
	var out Decision
	err := c.do(http.MethodPost, Prefix+"/header/request", in, &out)
	return out, err
}

func (c *Client) HeaderWait(id int) (Decision, error) {
	var out Decision
	err := c.do(http.MethodPost, Prefix+"/header/wait", WaitRequest{RequestID: id}, &out)
	return out, err
}

func (c *Client) HeaderRelease(host string) (map[string]string, error) {
	var out map[string]string
	err := c.do(http.MethodPost, Prefix+"/header/release", HeaderReleaseRequest{Host: host}, &out)
	return out, err
}

func (c *Client) HeaderList() (HeaderListResult, error) {
	var out HeaderListResult
	err := c.do(http.MethodGet, Prefix+"/header/list", nil, &out)
	return out, err
}

func (c *Client) ToolList() (ToolListResult, error) {
	var out ToolListResult
	err := c.do(http.MethodGet, Prefix+"/tool/list", nil, &out)
	return out, err
}

func (c *Client) ToolCall(in ToolCallRequest) (*ToolCallResult, error) {
	var out ToolCallResult
	if err := c.do(http.MethodPost, Prefix+"/tool/call", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) PRCreate(in PRRequest) (pr.Result, error) {
	var out pr.Result
	err := c.do(http.MethodPost, Prefix+"/pr/create", in, &out)
	return out, err
}
