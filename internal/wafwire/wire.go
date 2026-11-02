// Package wafwire is the bounded, versioned local plugin protocol. It never imports the WAF engine.
package wafwire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/evumi/berth/internal/core"
)

const Protocol = 2
const MaxProfiles = 32
const MaxMessage = 4 << 20

type Hello struct {
	Protocol int    `json:"protocol"`
	Version  string `json:"version"`
}
type Configure struct {
	Profiles []core.WAFProfile `json:"profiles"`
}
type Request struct {
	Transaction string      `json:"transaction,omitempty"`
	ProfileID   string      `json:"profile_id"`
	RequestID   string      `json:"request_id"`
	Method      string      `json:"method"`
	URI         string      `json:"uri"`
	Protocol    string      `json:"protocol"`
	Host        string      `json:"host"`
	ClientIP    string      `json:"client_ip"`
	Headers     http.Header `json:"headers"`
	Body        []byte      `json:"body"`
	Truncated   bool        `json:"truncated"`
}
type Response struct {
	Transaction string      `json:"transaction"`
	ProfileID   string      `json:"profile_id"`
	Status      int         `json:"status"`
	Protocol    string      `json:"protocol"`
	Headers     http.Header `json:"headers"`
}
type Release struct {
	Transaction string `json:"transaction"`
	ProfileID   string `json:"profile_id"`
}
type Verdict struct {
	Action  string          `json:"action"`
	Matches []core.WAFMatch `json:"matches"`
}
type Client struct{ HTTP *http.Client }

func NewClient(socket string) *Client {
	return &Client{HTTP: &http.Client{Transport: &http.Transport{Proxy: nil, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}, MaxIdleConns: 32, MaxIdleConnsPerHost: 32, IdleConnTimeout: time.Minute}, Timeout: 30 * time.Second}}
}
func (c *Client) Close() { c.HTTP.CloseIdleConnections() }
func (c *Client) Call(ctx context.Context, path string, in, out any) error {
	var b []byte
	var err error
	method := http.MethodGet
	if in != nil {
		b, err = json.Marshal(in)
		if err != nil {
			return errors.New("encode plugin request")
		}
		method = http.MethodPost
	}
	if len(b) > MaxMessage {
		return errors.New("plugin request too large")
	}
	r, err := http.NewRequestWithContext(ctx, method, "http://plugin"+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(r)
	if err != nil {
		return errors.New("WAF plugin unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New("WAF plugin rejected request")
	}
	b, err = io.ReadAll(io.LimitReader(resp.Body, MaxMessage+1))
	if err != nil || len(b) > MaxMessage {
		return errors.New("invalid plugin response")
	}
	if out != nil && json.Unmarshal(b, out) != nil {
		return errors.New("invalid plugin response")
	}
	return nil
}
