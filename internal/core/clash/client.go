// Package clash is a minimal client for the sing-box clash api,
// used for node switching, latency tests and traffic stats.
package clash

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const (
	DefaultTestURL      = "https://www.gstatic.com/generate_204"
	MaxConcurrentProbes = 10
	probeTimeout        = 3 * time.Second
)

type Client struct {
	baseURL string
	secret  string
	hc      *http.Client
}

func New(baseURL, secret string) *Client {
	return &Client{
		baseURL: baseURL,
		secret:  secret,
		hc:      &http.Client{Timeout: 10 * time.Second},
	}
}

func (c *Client) doContext(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return nil, err
	}
	if c.secret != "" {
		req.Header.Set("Authorization", "Bearer "+c.secret)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		var msg struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &msg)
		if msg.Message != "" {
			return nil, fmt.Errorf("clash api %s: http %d: %s", path, resp.StatusCode, msg.Message)
		}
		return nil, fmt.Errorf("clash api %s: http %d", path, resp.StatusCode)
	}
	return data, nil
}

type Proxy struct {
	Now  string `json:"now"`
	Type string `json:"type"`
}

// ProxiesContext returns the proxy map from /proxies.
func (c *Client) ProxiesContext(ctx context.Context) (map[string]Proxy, error) {
	data, err := c.doContext(ctx, http.MethodGet, "/proxies", nil)
	if err != nil {
		return nil, err
	}
	var res struct {
		Proxies map[string]Proxy `json:"proxies"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, err
	}
	if res.Proxies == nil {
		return nil, fmt.Errorf("missing proxies")
	}
	return res.Proxies, nil
}

// Select switches the selector group to the given node.
func (c *Client) Select(group, node string) error {
	return c.SelectContext(context.Background(), group, node)
}

func (c *Client) SelectContext(ctx context.Context, group, node string) error {
	body, err := json.Marshal(map[string]string{"name": node})
	if err != nil {
		return err
	}
	_, err = c.doContext(ctx, http.MethodPut, "/proxies/"+url.PathEscape(group), body)
	return err
}

type delayResult struct {
	Delay *int `json:"delay"`
}

// ProbeDelay requests one URL test after the caller has acquired a probe slot.
func (c *Client) ProbeDelay(parent context.Context, node string) (int, error) {
	ctx, cancel := context.WithTimeout(parent, probeTimeout)
	defer cancel()
	return c.DelayContext(ctx, node, probeTimeout, DefaultTestURL)
}

// DelayContext is Delay with a caller-controlled overall deadline.
func (c *Client) DelayContext(ctx context.Context, node string, timeout time.Duration, testURL string) (int, error) {
	if testURL == "" {
		testURL = DefaultTestURL
	}
	query := "?timeout=" + strconvMs(timeout) + "&url=" + url.QueryEscape(testURL)
	data, err := c.doContext(ctx, http.MethodGet, "/proxies/"+url.PathEscape(node)+"/delay"+query, nil)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", node, err)
	}
	var res delayResult
	if err := json.Unmarshal(data, &res); err != nil {
		return 0, err
	}
	if res.Delay == nil || *res.Delay < 0 {
		return 0, fmt.Errorf("invalid delay response")
	}
	return *res.Delay, nil
}

// Connection identifies a live connection and the inbound that received it.
type Connection struct {
	Metadata struct {
		Type            string `json:"type"`
		SourcePort      string `json:"sourcePort"`
		DestinationIP   string `json:"destinationIP"`
		DestinationPort string `json:"destinationPort"`
	} `json:"metadata"`
}

func (c *Client) Connections(ctx context.Context) ([]Connection, error) {
	data, err := c.doContext(ctx, http.MethodGet, "/connections", nil)
	if err != nil {
		return nil, err
	}
	var result struct {
		Connections []Connection `json:"connections"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, err
	}
	return result.Connections, nil
}

// Traffic holds cumulative counters from /connections, including closed connections.
type Traffic struct {
	DownloadTotal int64 `json:"downloadTotal"`
	UploadTotal   int64 `json:"uploadTotal"`
}

func (c *Client) Traffic() (Traffic, error) {
	return c.TrafficContext(context.Background())
}

func (c *Client) TrafficContext(ctx context.Context) (Traffic, error) {
	data, err := c.doContext(ctx, http.MethodGet, "/connections", nil)
	if err != nil {
		return Traffic{}, err
	}
	var res Traffic
	if err := json.Unmarshal(data, &res); err != nil {
		return Traffic{}, err
	}
	return res, nil
}

func (c *Client) Version() (string, error) {
	return c.VersionContext(context.Background())
}

// VersionContext is Version with a caller-controlled deadline.
func (c *Client) VersionContext(ctx context.Context) (string, error) {
	data, err := c.doContext(ctx, http.MethodGet, "/version", nil)
	if err != nil {
		return "", err
	}
	var res struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		return "", err
	}
	if res.Version == "" {
		return "", fmt.Errorf("empty API version")
	}
	return res.Version, nil
}

func strconvMs(d time.Duration) string {
	ms := d.Milliseconds()
	if ms < 1 {
		ms = 1
	}
	return fmt.Sprintf("%d", ms)
}
