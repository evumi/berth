// Package berth is the client for Berth project Queues and Alarms, used the way Cloudflare
// Queues and Durable Object alarms are, and the handler for what the platform pushes to an app
// (queue batches, alarms, Cron HTTP targets), with signature verification.
//
// The client talks to the app API on the config listener ($BERTH_CONFIG_URL with
// Authorization: Bearer $BERTH_CONFIG_TOKEN). The environment is the one the request comes
// from, so a preview sends to and consumes its own queues and alarms. Standard library only.
package berth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Options configures a Client. Empty fields take their defaults.
type Options struct {
	URL        string        // base URL without /v1; default env BERTH_CONFIG_URL
	Token      string        // default env BERTH_CONFIG_TOKEN
	Timeout    time.Duration // per request; default 10s
	HTTPClient *http.Client  // default: a client without a global timeout
}

// Client calls the queue and alarm routes. It is safe for concurrent use.
type Client struct {
	base    string
	token   string
	timeout time.Duration
	hc      *http.Client
}

// New returns a client. It fails with ErrMissingEnv when the URL or the token is neither given
// nor in the environment.
func New(opts Options) (*Client, error) {
	if opts.URL == "" {
		opts.URL = os.Getenv("BERTH_CONFIG_URL")
	}
	if opts.Token == "" {
		opts.Token = os.Getenv("BERTH_CONFIG_TOKEN")
	}
	if opts.URL == "" || opts.Token == "" {
		return nil, &Error{Code: "missing_env", Message: "BERTH_CONFIG_URL and BERTH_CONFIG_TOKEN are not set"}
	}
	c := &Client{
		base:    strings.TrimSuffix(strings.TrimRight(opts.URL, "/"), "/v1") + "/v1",
		token:   opts.Token,
		timeout: opts.Timeout,
		hc:      opts.HTTPClient,
	}
	if c.timeout <= 0 {
		c.timeout = 10 * time.Second
	}
	if c.hc == nil {
		c.hc = &http.Client{}
	}
	return c, nil
}

// FromEnv is New with every option from the environment.
func FromEnv() (*Client, error) { return New(Options{}) }

var (
	defaultMu     sync.Mutex
	defaultClient *Client
)

// Default returns the client behind the package-level Queue and Alarm, built from the
// environment on first use. A missing environment is reported by each call and looked up again
// next time.
func Default() (*Client, error) {
	defaultMu.Lock()
	defer defaultMu.Unlock()
	if defaultClient != nil {
		return defaultClient, nil
	}
	c, err := FromEnv()
	if err != nil {
		return nil, err
	}
	defaultClient = c
	return c, nil
}

// do sends one request with a JSON body (when in is not nil) and decodes a 2xx answer into out.
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return &Error{Code: "bad_request", Message: "cannot encode request: " + err.Error(), Err: err}
		}
		body = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return &Error{Code: "bad_request", Message: "invalid BERTH_CONFIG_URL", Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.hc.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return &Error{Code: "timeout", Message: "request timed out", Err: err}
		}
		// *url.Error carries the URL only; the token is in a header and never printed.
		return &Error{Code: "network", Message: err.Error(), Err: err}
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return &Error{Code: "network", Message: "reading response: " + err.Error(), Err: err}
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return responseError(res.StatusCode, data, res.Header)
	}
	if out == nil || res.StatusCode == http.StatusNoContent || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &Error{Code: "invalid_response", Status: res.StatusCode, Message: "response is not the expected JSON", Err: err}
	}
	return nil
}
