package berth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"
)

// Content types of a message body.
const (
	ContentJSON  = "json"  // any JSON value (the default)
	ContentText  = "text"  // a string
	ContentBytes = "bytes" // raw bytes, base64 on the wire
)

// encodeBody returns body and content_type for the wire. A []byte body is bytes unless
// contentType is text; json.RawMessage is not a plain []byte and is sent as JSON.
func encodeBody(body any, contentType string) (any, string, error) {
	switch contentType {
	case "", ContentJSON:
		if b, ok := body.([]byte); ok {
			return base64.StdEncoding.EncodeToString(b), ContentBytes, nil
		}
		return body, contentType, nil
	case ContentText:
		switch v := body.(type) {
		case string:
			return v, ContentText, nil
		case []byte:
			return string(v), ContentText, nil
		}
		return nil, "", &Error{Code: "bad_request", Message: `content type "text" needs a string body`}
	case ContentBytes:
		switch v := body.(type) {
		case []byte:
			return base64.StdEncoding.EncodeToString(v), ContentBytes, nil
		case string:
			return base64.StdEncoding.EncodeToString([]byte(v)), ContentBytes, nil
		}
		return nil, "", &Error{Code: "bad_request", Message: `content type "bytes" needs a []byte body`}
	}
	return nil, "", &Error{Code: "bad_request", Message: "unsupported content type " + contentType}
}

// decodeBody turns a wire body into the bytes an app reads: the JSON text (json), the string
// (text) or the decoded bytes (bytes).
func decodeBody(raw json.RawMessage, contentType string) ([]byte, error) {
	switch contentType {
	case ContentText, ContentBytes:
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, &Error{Code: "invalid_response", Message: contentType + " body is not a string", Err: err}
		}
		if contentType == ContentText {
			return []byte(s), nil
		}
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return nil, &Error{Code: "invalid_response", Message: "invalid base64 body", Err: err}
		}
		return b, nil
	}
	return []byte(raw), nil
}

func decodeJSON(body []byte, contentType string, v any) error {
	if contentType != "" && contentType != ContentJSON {
		return errors.New("berth: body is " + contentType + ", not JSON")
	}
	return json.Unmarshal(body, v)
}

// QueueClient is one queue of the caller's environment, like a Workers Queue binding.
type QueueClient struct {
	client func() (*Client, error)
	name   string
}

// Queue returns the queue name of this environment on the default client (env
// BERTH_CONFIG_URL / BERTH_CONFIG_TOKEN, read on first use).
func Queue(name string) *QueueClient { return &QueueClient{client: Default, name: name} }

// Queue returns the queue name on c.
func (c *Client) Queue(name string) *QueueClient {
	return &QueueClient{client: func() (*Client, error) { return c, nil }, name: name}
}

// Name is the queue's name.
func (q *QueueClient) Name() string { return q.name }

func (q *QueueClient) path(suffix string) string {
	return "/queues/" + url.PathEscape(q.name) + "/messages" + suffix
}

// SendOptions tunes Send. A nil *SendOptions takes the defaults.
type SendOptions struct {
	ContentType  string // ContentJSON (default; a []byte body is sent as ContentBytes), ContentText or ContentBytes
	DelaySeconds int    // 0–604800
	DedupID      string // the same id on the same queue within 24 h in the same region stores nothing and returns the first id
	// Region stores the message in this region's cell instead of the region this instance runs in
	// (a project whose KV store is regional: one Valkey per region). Only the project's regions
	// are accepted (an *Error with Code "invalid_region" otherwise). Its consumers are the ones
	// running in that region. Empty: this instance's own region.
	Region string
	// Spill stores the message in the next region when this instance's own region cannot take it
	// (its Valkey does not answer). Off by default: a spilled message leaves its region, and may
	// be delivered twice, so consumers must be idempotent. Ignored when Region is set.
	Spill bool
}

// SendResult is the answer to Send.
type SendResult struct {
	ID           string `json:"id"`
	Deduplicated bool   `json:"deduplicated"` // the dedup id was seen within 24 h: nothing was stored
	// Region is the region the message was stored in (regional projects only), SpilledFrom the
	// region it should have gone to when Spill stored it elsewhere.
	Region      string `json:"region,omitempty"`
	SpilledFrom string `json:"spilled_from,omitempty"`
}

type wireMessage struct {
	Body         any    `json:"body"`
	ContentType  string `json:"content_type,omitempty"`
	DelaySeconds int    `json:"delay_seconds,omitempty"`
	DedupID      string `json:"dedup_id,omitempty"`
}

func newWireMessage(body any, o SendOptions) (wireMessage, error) {
	b, ct, err := encodeBody(body, o.ContentType)
	if err != nil {
		return wireMessage{}, err
	}
	return wireMessage{Body: b, ContentType: ct, DelaySeconds: o.DelaySeconds, DedupID: o.DedupID}, nil
}

// Send sends one message.
func (q *QueueClient) Send(ctx context.Context, body any, opts *SendOptions) (SendResult, error) {
	c, err := q.client()
	if err != nil {
		return SendResult{}, err
	}
	var o SendOptions
	if opts != nil {
		o = *opts
	}
	m, err := newWireMessage(body, o)
	if err != nil {
		return SendResult{}, err
	}
	req := struct {
		wireMessage
		Region string `json:"region,omitempty"`
		Spill  bool   `json:"spill,omitempty"`
	}{m, o.Region, o.Spill}
	var out SendResult
	err = c.do(ctx, http.MethodPost, q.path(""), req, &out)
	return out, err
}

// BatchMessage is one message of SendBatch.
type BatchMessage struct {
	Body         any
	ContentType  string
	DelaySeconds int
	DedupID      string
}

// SendBatchOptions tunes SendBatch.
type SendBatchOptions struct {
	DelaySeconds int    // for messages without their own
	Region       string // see SendOptions.Region: the whole batch goes to this region
	Spill        bool   // see SendOptions.Spill
}

// SendBatchResult is the answer to SendBatch, in the order of the messages.
type SendBatchResult struct {
	IDs   []string
	Items []SendResult
}

// SendBatch sends up to 100 messages in one request; validation is all or nothing.
func (q *QueueClient) SendBatch(ctx context.Context, msgs []BatchMessage, opts *SendBatchOptions) (SendBatchResult, error) {
	c, err := q.client()
	if err != nil {
		return SendBatchResult{}, err
	}
	req := struct {
		Messages     []wireMessage `json:"messages"`
		DelaySeconds int           `json:"delay_seconds,omitempty"`
		Region       string        `json:"region,omitempty"`
		Spill        bool          `json:"spill,omitempty"`
	}{Messages: make([]wireMessage, len(msgs))}
	if opts != nil {
		req.DelaySeconds, req.Region, req.Spill = opts.DelaySeconds, opts.Region, opts.Spill
	}
	for i, m := range msgs {
		w, err := newWireMessage(m.Body, SendOptions{ContentType: m.ContentType, DelaySeconds: m.DelaySeconds, DedupID: m.DedupID})
		if err != nil {
			return SendBatchResult{}, err
		}
		req.Messages[i] = w
	}
	var out struct {
		Items []SendResult `json:"items"`
	}
	if err := c.do(ctx, http.MethodPost, q.path("/batch"), req, &out); err != nil {
		return SendBatchResult{}, err
	}
	res := SendBatchResult{Items: out.Items, IDs: make([]string, len(out.Items))}
	for i, it := range out.Items {
		res.IDs[i] = it.ID
	}
	return res, nil
}

// PullOptions tunes Pull. Zero values take the server defaults (10 messages, 30 s).
type PullOptions struct {
	// Region takes messages from this region's cell instead of the instance's own (regional
	// projects only). Ack the leases as usual: a lease remembers its region.
	Region              string
	BatchSize           int // 1–100
	VisibilityTimeoutMs int // 1000–43200000: a message not acknowledged by then is handed out again
}

// PulledMessage is a message taken by Pull. Body holds the JSON text (json), the string (text)
// or the decoded bytes (bytes).
type PulledMessage struct {
	ID          string
	LeaseID     string // pass it to Ack
	Body        []byte
	ContentType string
	Attempts    int       // starts at 1
	Timestamp   time.Time // send time
}

// Decode unmarshals a JSON body into v.
func (m PulledMessage) Decode(v any) error { return decodeJSON(m.Body, m.ContentType, v) }

// Pull takes up to BatchSize messages of a pull queue (maybe none). Settle them with Ack.
func (q *QueueClient) Pull(ctx context.Context, opts PullOptions) ([]PulledMessage, error) {
	c, err := q.client()
	if err != nil {
		return nil, err
	}
	req := struct {
		BatchSize           int    `json:"batch_size,omitempty"`
		VisibilityTimeoutMs int    `json:"visibility_timeout_ms,omitempty"`
		Region              string `json:"region,omitempty"`
	}{opts.BatchSize, opts.VisibilityTimeoutMs, opts.Region}
	var out struct {
		Messages []struct {
			ID          string          `json:"id"`
			LeaseID     string          `json:"lease_id"`
			Body        json.RawMessage `json:"body"`
			ContentType string          `json:"content_type"`
			Attempts    int             `json:"attempts"`
			TimestampMs int64           `json:"timestamp_ms"`
		} `json:"messages"`
	}
	if err := c.do(ctx, http.MethodPost, q.path("/pull"), req, &out); err != nil {
		return nil, err
	}
	msgs := make([]PulledMessage, len(out.Messages))
	for i, w := range out.Messages {
		ct := w.ContentType
		if ct == "" {
			ct = ContentJSON
		}
		body, err := decodeBody(w.Body, ct)
		if err != nil {
			return nil, err
		}
		msgs[i] = PulledMessage{ID: w.ID, LeaseID: w.LeaseID, Body: body, ContentType: ct, Attempts: w.Attempts, Timestamp: time.UnixMilli(w.TimestampMs)}
	}
	return msgs, nil
}

// Retry is one message given back by Ack. DelaySeconds 0 means the queue's backoff.
type Retry struct {
	LeaseID      string `json:"lease_id"`
	DelaySeconds int    `json:"delay_seconds,omitempty"`
}

// AckRequest settles pulled messages by lease id (at most 100 of each).
type AckRequest struct {
	Acks    []string
	Retries []Retry
}

// AckResult is the answer to Ack.
type AckResult struct {
	Acked   int `json:"acked"`
	Retried int `json:"retried"`
	Dead    int `json:"dead"` // out of attempts, moved to the dead-letter list
}

// Ack acknowledges and retries pulled messages. Expired or unknown leases are ignored.
func (q *QueueClient) Ack(ctx context.Context, req AckRequest) (AckResult, error) {
	c, err := q.client()
	if err != nil {
		return AckResult{}, err
	}
	type lease struct {
		LeaseID string `json:"lease_id"`
	}
	wire := struct {
		Acks    []lease `json:"acks"`
		Retries []Retry `json:"retries"`
	}{Acks: make([]lease, len(req.Acks)), Retries: req.Retries}
	for i, id := range req.Acks {
		wire.Acks[i] = lease{id}
	}
	if wire.Retries == nil {
		wire.Retries = []Retry{}
	}
	var out AckResult
	err = c.do(ctx, http.MethodPost, q.path("/ack"), wire, &out)
	return out, err
}

// AlarmClient is a named alarm of the caller's environment, like a Durable Object's alarm: one
// per key.
type AlarmClient struct {
	client func() (*Client, error)
	key    string
}

// Alarm returns the alarm key of this environment on the default client.
func Alarm(key string) *AlarmClient { return &AlarmClient{client: Default, key: key} }

// Alarm returns the alarm key on c.
func (c *Client) Alarm(key string) *AlarmClient {
	return &AlarmClient{client: func() (*Client, error) { return c, nil }, key: key}
}

// Key is the alarm's key.
func (a *AlarmClient) Key() string { return a.key }

func (a *AlarmClient) path() string { return "/alarms/" + url.PathEscape(a.key) }

// Set schedules (or moves) the alarm to at, with optional data (any JSON value, nil for none).
// A past time fires at once.
func (a *AlarmClient) Set(ctx context.Context, at time.Time, data any) error {
	c, err := a.client()
	if err != nil {
		return err
	}
	req := map[string]any{"scheduled_time": at.UnixMilli()}
	if data != nil {
		req["data"] = data
	}
	return c.do(ctx, http.MethodPut, a.path(), req, nil)
}

// AlarmState is a pending alarm.
type AlarmState struct {
	Key           string
	ScheduledTime time.Time
	Data          json.RawMessage
}

// State returns the pending alarm with its data, or nil when none is pending.
func (a *AlarmClient) State(ctx context.Context) (*AlarmState, error) {
	c, err := a.client()
	if err != nil {
		return nil, err
	}
	var w struct {
		Key           string          `json:"key"`
		ScheduledTime json.RawMessage `json:"scheduled_time"`
		Data          json.RawMessage `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, a.path(), nil, &w); err != nil {
		var e *Error
		if errors.As(err, &e) && e.Status == http.StatusNotFound && e.Code == "not_found" {
			return nil, nil
		}
		return nil, err
	}
	t, err := parseScheduledTime(w.ScheduledTime)
	if err != nil {
		return nil, err
	}
	return &AlarmState{Key: w.Key, ScheduledTime: t, Data: w.Data}, nil
}

// Get returns the scheduled time and true, or false when no alarm is pending.
func (a *AlarmClient) Get(ctx context.Context) (time.Time, bool, error) {
	s, err := a.State(ctx)
	if err != nil || s == nil {
		return time.Time{}, false, err
	}
	return s.ScheduledTime, true, nil
}

// Delete cancels the alarm; fine when there is none.
func (a *AlarmClient) Delete(ctx context.Context) error {
	c, err := a.client()
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, a.path(), nil, nil)
}

// parseScheduledTime reads Unix milliseconds or an RFC 3339 string.
func parseScheduledTime(raw json.RawMessage) (time.Time, error) {
	var ms int64
	if json.Unmarshal(raw, &ms) == nil {
		return time.UnixMilli(ms), nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, &Error{Code: "invalid_response", Message: "scheduled_time is neither Unix ms nor RFC 3339"}
}
