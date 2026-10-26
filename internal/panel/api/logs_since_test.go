package api

import (
	"net/url"
	"testing"
	"time"
)

// A reconnecting log viewer passes the time of the last line it showed; it reaches LogOptions
// with full precision, and a malformed value is a 422, not an ignored filter.
func TestLogsSince(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	base := "/orgs/" + w.orgA + "/services/" + w.svc + "/logs?follow=0&since="

	since := "2026-10-26T03:04:05.123456789Z"
	res, ev := c.sse(base + url.QueryEscape(since))
	next(t, ev, true)
	res.Body.Close()
	want, _ := time.Parse(time.RFC3339Nano, since)
	h.logs.mu.Lock()
	got := h.logs.last.Since
	h.logs.mu.Unlock()
	if !got.Equal(want) {
		t.Fatalf("Since = %v, want %v", got, want)
	}

	for _, bad := range []string{"yesterday", "1729911845", "2026-10-26"} {
		if r := c.do("GET", base+url.QueryEscape(bad), nil); r.status != 422 {
			t.Errorf("since=%q: status %d, want 422", bad, r.status)
		}
	}
}
