// Package config reads a Berth project's Config document.
//
// The first read fetches the whole document once; later reads are served from memory. One
// background goroutine long-polls (?wait=55 with If-None-Match) to keep it fresh, backing off
// with jitter on errors. Config is readable by organization members: do not put secrets in it.
package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Document is the whole config: top-level keys to raw JSON values.
type Document map[string]json.RawMessage

func (d Document) clone() Document {
	out := make(Document, len(d))
	for k, v := range d {
		out[k] = bytes.Clone(v)
	}
	return out
}

type Options struct {
	URL   string // base URL without /v1; default env BERTH_CONFIG_URL
	Token string // bcfg_ token; default env BERTH_CONFIG_TOKEN

	// Used when URL/token are absent or the server is unreachable on the first load.
	// Fallback (any JSON-marshalable object) wins over FallbackFile.
	Fallback     any
	FallbackFile string

	Timeout    time.Duration // per request, a long poll gets Wait on top; default 5s
	Wait       time.Duration // long-poll wait, 1s..60s; default 55s
	NoPoll     bool          // disable the background long poll
	MinBackoff time.Duration // first retry delay and minimum gap between polls; default 1s
	MaxBackoff time.Duration // default 30s

	HTTPClient *http.Client // default: a client without a global timeout
	OnError    func(error)  // background errors (poll failures, fallback use, Watch panics); nothing is logged otherwise
}

type Client struct {
	opts     Options
	endpoint string
	token    string
	hc       *http.Client

	ctx    context.Context // cancelled by Close
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	doc      Document
	etag     string
	version  int64
	loading  *attempt
	polling  bool
	closed   bool
	watchers map[int]func(Document)
	nextID   int
}

type attempt struct {
	done chan struct{}
	err  error
}

// New builds a client. It does no I/O; the first read fetches the document.
func New(opts Options) (*Client, error) {
	if opts.URL == "" {
		opts.URL = os.Getenv("BERTH_CONFIG_URL")
	}
	if opts.Token == "" {
		opts.Token = os.Getenv("BERTH_CONFIG_TOKEN")
	}
	hasFallback := opts.Fallback != nil || opts.FallbackFile != ""
	if (opts.URL == "" || opts.Token == "") && !hasFallback {
		return nil, &Error{Code: "missing_env", Message: "BERTH_CONFIG_URL and BERTH_CONFIG_TOKEN are not set and no fallback was given"}
	}
	opts.Timeout = orDefault(opts.Timeout, 5*time.Second)
	opts.Wait = min(60*time.Second, max(time.Second, orDefault(opts.Wait, 55*time.Second)))
	opts.MinBackoff = orDefault(opts.MinBackoff, time.Second)
	opts.MaxBackoff = orDefault(opts.MaxBackoff, 30*time.Second)
	c := &Client{opts: opts, token: opts.Token, hc: opts.HTTPClient, watchers: map[int]func(Document){}}
	if c.hc == nil {
		c.hc = &http.Client{}
	}
	if opts.URL != "" && opts.Token != "" {
		base := strings.TrimSuffix(strings.TrimRight(opts.URL, "/"), "/v1")
		c.endpoint = base + "/v1/config"
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	return c, nil
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// Get decodes the value of one top-level key into v. A missing key is ErrNotFound.
func (c *Client) Get(ctx context.Context, key string, v any) error {
	doc, err := c.load(ctx)
	if err != nil {
		return err
	}
	raw, ok := doc[key]
	if !ok {
		return &Error{Code: "not_found", Message: strconv.Quote(key) + " is not set"}
	}
	return json.Unmarshal(raw, v)
}

// All returns a copy of the whole document.
func (c *Client) All(ctx context.Context) (Document, error) {
	doc, err := c.load(ctx)
	if err != nil {
		return nil, err
	}
	return doc.clone(), nil
}

// Digest is the current ETag without quotes ("" before the first load or on fallback).
func (c *Client) Digest() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Trim(strings.TrimPrefix(c.etag, "W/"), `"`)
}

// Version is the current Berth-Config-Version (0 before the first load, with no document, or on fallback).
func (c *Client) Version() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.version
}

// Watch calls fn with a copy of the new document after each change, from the poll goroutine,
// until ctx is done. It loads the document first and returns that error, if any; fn stays
// registered either way and starts firing once a later load succeeds.
func (c *Client) Watch(ctx context.Context, fn func(Document)) error {
	c.mu.Lock()
	id := c.nextID
	c.nextID++
	c.watchers[id] = fn
	c.mu.Unlock()
	context.AfterFunc(ctx, func() {
		c.mu.Lock()
		delete(c.watchers, id)
		c.mu.Unlock()
	})
	_, err := c.load(ctx)
	return err
}

// Close stops the poll goroutine and waits for it. Cached reads keep working.
func (c *Client) Close() error {
	c.mu.Lock()
	c.closed = true
	c.watchers = map[int]func(Document){}
	c.mu.Unlock()
	c.cancel()
	c.wg.Wait()
	return nil
}

// load returns the cached document, fetching it once; concurrent callers share one fetch
// and a failed fetch is retried by the next call.
func (c *Client) load(ctx context.Context) (Document, error) {
	c.mu.Lock()
	if c.doc != nil {
		doc := c.doc
		c.mu.Unlock()
		return doc, nil
	}
	if c.closed {
		c.mu.Unlock()
		return nil, &Error{Code: "closed", Message: "client closed"}
	}
	a := c.loading
	if a == nil {
		a = &attempt{done: make(chan struct{})}
		c.loading = a
		go c.init(a)
	}
	c.mu.Unlock()
	select {
	case <-a.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if a.err != nil {
		return nil, a.err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.doc, nil
}

func (c *Client) init(a *attempt) {
	var doc Document
	var err error
	if c.endpoint == "" {
		doc, err = c.readFallback()
	} else {
		doc, _, err = c.do(false)
		if err != nil && transient(err) && (c.opts.Fallback != nil || c.opts.FallbackFile != "") {
			c.report(err)
			doc, err = c.readFallback()
		}
	}
	c.mu.Lock()
	if err == nil && c.doc == nil {
		c.doc = doc // do() already set c.doc on success; this covers fallback
	}
	if err != nil {
		c.loading = nil
	}
	startPoll := err == nil && c.endpoint != "" && !c.opts.NoPoll && !c.polling && !c.closed
	if startPoll {
		c.polling = true
		c.wg.Add(1)
	}
	c.mu.Unlock()
	a.err = err
	close(a.done)
	if startPoll {
		go c.poll()
	}
}

func (c *Client) readFallback() (Document, error) {
	var b []byte
	var err error
	if c.opts.Fallback != nil {
		b, err = json.Marshal(c.opts.Fallback)
	} else {
		b, err = os.ReadFile(c.opts.FallbackFile)
	}
	var doc Document
	if err == nil {
		err = json.Unmarshal(b, &doc)
	}
	if err == nil && doc == nil {
		err = errors.New("not a JSON object")
	}
	if err != nil {
		return nil, &Error{Code: "fallback", Message: "cannot read fallback: " + err.Error(), Err: err}
	}
	return doc, nil
}

// do runs one request. On 200 it stores the document; 304 returns (nil, false, nil).
// changed reports whether the stored document differs from before.
func (c *Client) do(longPoll bool) (doc Document, changed bool, err error) {
	url, timeout := c.endpoint, c.opts.Timeout
	c.mu.Lock()
	etag := c.etag
	c.mu.Unlock()
	if longPoll {
		url += "?wait=" + strconv.Itoa(int(c.opts.Wait/time.Second))
		timeout += c.opts.Wait
	}
	ctx, cancel := context.WithTimeout(c.ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false, &Error{Code: "bad_request", Message: "invalid BERTH_CONFIG_URL", Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if longPoll && etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	res, err := c.hc.Do(req)
	if err != nil {
		switch {
		case c.ctx.Err() != nil:
			return nil, false, &Error{Code: "closed", Message: "client closed"}
		case errors.Is(err, context.DeadlineExceeded):
			return nil, false, &Error{Code: "timeout", Message: "request timed out after " + timeout.String()}
		}
		// *url.Error carries the URL only; the token is in a header and never printed.
		return nil, false, &Error{Code: "network", Message: err.Error(), Err: err}
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return nil, false, &Error{Code: "network", Message: "reading response: " + err.Error(), Err: err}
	}
	switch res.StatusCode {
	case http.StatusNotModified:
		return nil, false, nil
	case http.StatusOK:
	default:
		return nil, false, responseError(res.StatusCode, body, res.Header)
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc == nil {
		return nil, false, &Error{Code: "invalid_response", Status: 200, Message: "config document is not a JSON object"}
	}
	newTag := res.Header.Get("ETag")
	ver, _ := strconv.ParseInt(res.Header.Get("Berth-Config-Version"), 10, 64)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.doc != nil && newTag != "" && newTag == c.etag {
		return c.doc, false, nil
	}
	c.doc, c.etag, c.version = doc, newTag, ver
	return doc, true, nil
}

func (c *Client) poll() {
	defer c.wg.Done()
	failures := 0
	for c.ctx.Err() == nil {
		started := time.Now()
		var delay time.Duration
		doc, changed, err := c.do(true)
		switch {
		case err != nil:
			if c.ctx.Err() != nil {
				return
			}
			c.report(err)
			failures++
			delay = min(c.opts.MaxBackoff, c.opts.MinBackoff<<min(failures-1, 30))
			delay = time.Duration(float64(delay) * (0.5 + rand.Float64()/2))
			var e *Error
			if errors.As(err, &e) && e.Code == "rate_limited" && e.RetryAfter > 0 {
				delay = min(e.RetryAfter, 5*time.Minute)
			}
		default:
			failures = 0
			if changed {
				c.notify(doc)
			}
			delay = c.opts.MinBackoff - time.Since(started) // never poll faster than MinBackoff
		}
		if delay > 0 {
			t := time.NewTimer(delay)
			select {
			case <-t.C:
			case <-c.ctx.Done():
				t.Stop()
				return
			}
		}
	}
}

func (c *Client) notify(doc Document) {
	c.mu.Lock()
	fns := make([]func(Document), 0, len(c.watchers))
	for _, fn := range c.watchers {
		fns = append(fns, fn)
	}
	c.mu.Unlock()
	for _, fn := range fns {
		func() {
			defer func() {
				if r := recover(); r != nil {
					c.report(&Error{Code: "watcher", Message: "Watch callback panicked"})
				}
			}()
			fn(doc.clone())
		}()
	}
}

func (c *Client) report(err error) {
	if c.opts.OnError != nil {
		c.opts.OnError(err)
	}
}
