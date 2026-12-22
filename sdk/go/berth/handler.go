package berth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"
)

// Handlers are the functions Handler calls, one per Berth-Source. A nil function answers 404
// for its source. A returned error (or a panic) answers 500, so the platform retries. A Queue
// function that fails after acknowledging messages has only the others retried; its error is logged.
type Handlers struct {
	Queue     func(ctx context.Context, batch *MessageBatch) error
	Alarm     func(ctx context.Context, alarm *AlarmInfo) error
	Scheduled func(ctx context.Context, controller *ScheduledController) error
	// Secret is BERTH_SIGNING_SECRET; empty means the environment variable, read at each request.
	Secret string
}

// MessageBatch is a pushed batch, like a Workers MessageBatch. Messages neither acked nor
// retried are acknowledged when the Queue function returns nil. Safe for concurrent use.
type MessageBatch struct {
	Queue    string
	Messages []*Message

	mu       sync.Mutex
	decided  map[string]bool
	acks     []string
	retries  []retryEntry
	ackAll   bool
	retryAll *retryAllEntry
	failed   bool
}

type retryEntry struct {
	ID           string `json:"id"`
	DelaySeconds int    `json:"delaySeconds,omitempty"`
}

type retryAllEntry struct {
	DelaySeconds int `json:"delaySeconds,omitempty"`
}

// Message is one message of a pushed batch, like a Workers Queue Message. Body holds the JSON
// text (json), the string (text) or the decoded bytes (bytes).
type Message struct {
	ID          string
	Timestamp   time.Time // send time
	Body        []byte
	ContentType string
	Attempts    int // starts at 1

	batch *MessageBatch
}

// Decode unmarshals a JSON body into v.
func (m *Message) Decode(v any) error { return decodeJSON(m.Body, m.ContentType, v) }

// Ack acknowledges the message even if the batch is retried. The first Ack or Retry wins.
func (m *Message) Ack() {
	b := m.batch
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.decided[m.ID] {
		return
	}
	b.decided[m.ID] = true
	b.acks = append(b.acks, m.ID)
}

// RetryOptions tunes Retry and RetryAll. DelaySeconds 0 means the queue's backoff.
type RetryOptions struct {
	DelaySeconds int
}

// Retry gives the message back. The first Ack or Retry wins.
func (m *Message) Retry(opts RetryOptions) {
	b := m.batch
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.decided[m.ID] {
		return
	}
	b.decided[m.ID] = true
	b.retries = append(b.retries, retryEntry{ID: m.ID, DelaySeconds: max(0, opts.DelaySeconds)})
}

// AckAll acknowledges every message. A later RetryAll replaces it.
func (b *MessageBatch) AckAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ackAll, b.retryAll = true, nil
}

// RetryAll retries every message not acked individually. A later AckAll replaces it.
func (b *MessageBatch) RetryAll(opts RetryOptions) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ackAll, b.retryAll = false, &retryAllEntry{DelaySeconds: max(0, opts.DelaySeconds)}
}

// keepAcks settles a batch whose handler failed: what was acknowledged stays so, as in Workers,
// and the rest is retried. It returns false when nothing was; the batch then fails as a whole.
func (b *MessageBatch) keepAcks() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.ackAll && len(b.acks) == 0 {
		return false
	}
	b.failed = true
	if !b.ackAll && b.retryAll == nil {
		b.retryAll = &retryAllEntry{}
	}
	return true
}

func (b *MessageBatch) settlement() any {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := struct {
		Acks     []string       `json:"acks"`
		Retries  []retryEntry   `json:"retries"`
		AckAll   bool           `json:"ackAll,omitempty"`
		RetryAll *retryAllEntry `json:"retryAll,omitempty"`
		Failed   bool           `json:"failed,omitempty"`
	}{Acks: b.acks, Retries: b.retries, AckAll: b.ackAll, RetryAll: b.retryAll, Failed: b.failed}
	if out.Acks == nil {
		out.Acks = []string{}
	}
	if out.Retries == nil {
		out.Retries = []retryEntry{}
	}
	return out
}

// AlarmInfo is a due alarm.
type AlarmInfo struct {
	Key           string
	ScheduledTime time.Time
	Data          json.RawMessage // null when the alarm has no data
	RetryCount    int
	IsRetry       bool
}

// DecodeData unmarshals the alarm's data into v.
func (a *AlarmInfo) DecodeData(v any) error { return json.Unmarshal(a.Data, v) }

// ScheduledController is a Cron HTTP target call, like a Workers ScheduledController.
type ScheduledController struct {
	Cron          string
	Name          string
	ScheduledTime time.Time
}

// NoRetry is accepted for Workers compatibility and does nothing.
func (*ScheduledController) NoRetry() {}

// Handler serves everything the platform pushes to an app: queue batches, alarms and Cron HTTP
// targets, told apart by Berth-Source. It verifies Berth-Signature (401 when it fails), calls
// the matching function and answers: 200 with the batch settlement for a queue batch, 204 for
// an alarm or cron call, 500 when the function fails, 404 when there is none.
func Handler(h Handlers) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secret := h.Secret
		if secret == "" {
			secret = os.Getenv("BERTH_SIGNING_SECRET")
		}
		if secret == "" {
			http.Error(w, "BERTH_SIGNING_SECRET is not set", http.StatusUnauthorized)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxDeliveryBody))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "cannot read body", http.StatusBadRequest)
			return
		}
		if err := VerifySignatureAt(secret, r.Header.Get(SignatureHeader), raw, time.Now()); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		ctx := r.Context()
		switch src := r.Header.Get("Berth-Source"); src {
		case "queue":
			if h.Queue == nil {
				http.Error(w, "no queue handler", http.StatusNotFound)
				return
			}
			batch, err := parseBatch(raw)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if err := call(func() error { return h.Queue(ctx, batch) }); err != nil {
				if !batch.keepAcks() {
					http.Error(w, "handler failed: "+err.Error(), http.StatusInternalServerError)
					return
				}
				// The answer is a 200, so nothing else reports the error.
				slog.ErrorContext(ctx, "berth: queue handler failed after acknowledging messages", "queue", batch.Queue, "err", err)
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(batch.settlement())
		case "alarm":
			if h.Alarm == nil {
				http.Error(w, "no alarm handler", http.StatusNotFound)
				return
			}
			var p struct {
				Key           string          `json:"key"`
				ScheduledTime int64           `json:"scheduledTime"`
				Data          json.RawMessage `json:"data"`
				RetryCount    int             `json:"retryCount"`
				IsRetry       bool            `json:"isRetry"`
			}
			if err := json.Unmarshal(raw, &p); err != nil {
				http.Error(w, "body is not an alarm", http.StatusBadRequest)
				return
			}
			if p.Data == nil {
				p.Data = json.RawMessage("null")
			}
			info := &AlarmInfo{Key: p.Key, ScheduledTime: time.UnixMilli(p.ScheduledTime), Data: p.Data, RetryCount: p.RetryCount, IsRetry: p.IsRetry}
			finish(w, call(func() error { return h.Alarm(ctx, info) }))
		case "cron":
			if h.Scheduled == nil {
				http.Error(w, "no scheduled handler", http.StatusNotFound)
				return
			}
			var p struct {
				Cron          string `json:"cron"`
				ScheduledTime int64  `json:"scheduledTime"`
				Name          string `json:"name"`
			}
			if err := json.Unmarshal(raw, &p); err != nil {
				http.Error(w, "body is not a cron call", http.StatusBadRequest)
				return
			}
			c := &ScheduledController{Cron: p.Cron, Name: p.Name, ScheduledTime: time.UnixMilli(p.ScheduledTime)}
			finish(w, call(func() error { return h.Scheduled(ctx, c) }))
		default:
			http.Error(w, fmt.Sprintf("unknown Berth-Source %q", src), http.StatusNotFound)
		}
	})
}

func finish(w http.ResponseWriter, err error) {
	if err != nil {
		http.Error(w, "handler failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// call runs f, turning a panic into an error so the platform gets a 500 and retries.
func call(f func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return f()
}

func parseBatch(raw []byte) (*MessageBatch, error) {
	var p struct {
		Queue    string `json:"queue"`
		Messages []struct {
			ID          string          `json:"id"`
			Timestamp   int64           `json:"timestamp"`
			Body        json.RawMessage `json:"body"`
			Attempts    int             `json:"attempts"`
			ContentType string          `json:"contentType"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, errors.New("body is not a queue batch")
	}
	b := &MessageBatch{Queue: p.Queue, Messages: make([]*Message, len(p.Messages)), decided: map[string]bool{}}
	for i, m := range p.Messages {
		ct := m.ContentType
		if ct == "" {
			ct = ContentJSON
		}
		body, err := decodeBody(m.Body, ct)
		if err != nil {
			return nil, err
		}
		b.Messages[i] = &Message{ID: m.ID, Timestamp: time.UnixMilli(m.Timestamp), Body: body, ContentType: ct, Attempts: m.Attempts, batch: b}
	}
	return b, nil
}
