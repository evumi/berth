package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type eventStream struct {
	w http.ResponseWriter
	f http.Flusher
}

func startSSE(w http.ResponseWriter) (*eventStream, error) {
	f, ok := w.(http.Flusher)
	if !ok {
		return nil, errors.New("streaming unsupported by response writer")
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	f.Flush()
	return &eventStream{w: w, f: f}, nil
}

// send writes one event. Data is JSON, which never contains a raw newline.
func (e *eventStream) send(event string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(e.w, "event: %s\ndata: %s\n\n", event, b); err != nil {
		return err
	}
	e.f.Flush()
	return nil
}

// pumpBatched coalesces immediately queued items (up to 64 events or 32 KiB) into a single
// write+flush so high-rate log bursts avoid per-line syscall thrashing without delaying single lines.
func pumpBatched[T any](ctx context.Context, es *eventStream, hb time.Duration, event string, ch <-chan T) {
	t := time.NewTicker(hb)
	defer t.Stop()
	var buf bytes.Buffer
	appendEvent := func(v T) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		buf.WriteString("event: ")
		buf.WriteString(event)
		buf.WriteString("\ndata: ")
		buf.Write(b)
		buf.WriteString("\n\n")
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if es.comment("ping") != nil {
				return
			}
		case v, ok := <-ch:
			if !ok {
				return
			}
			buf.Reset()
			if err := appendEvent(v); err != nil {
				return
			}
			closed := false
			for count := 1; count < 64 && buf.Len() < 32<<10; count++ {
				select {
				case next, ok := <-ch:
					if !ok {
						closed = true
						break
					}
					if err := appendEvent(next); err != nil {
						return
					}
				default:
					count = 64 // channel empty; flush immediately
				}
				if closed {
					break
				}
			}
			if _, err := es.w.Write(buf.Bytes()); err != nil {
				return
			}
			es.f.Flush()
			if closed {
				return
			}
		}
	}
}

func (e *eventStream) comment(text string) error {
	if _, err := fmt.Fprintf(e.w, ": %s\n\n", strings.ReplaceAll(text, "\n", " ")); err != nil {
		return err
	}
	e.f.Flush()
	return nil
}
