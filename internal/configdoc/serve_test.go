package configdoc

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// fakeSource: one environment, one token.
type fakeSource struct {
	mu    sync.Mutex
	tok   string
	snap  Snapshot
	n     Notifier
	calls int
}

func (f *fakeSource) set(doc string, v int64) {
	b, _ := Canonical([]byte(doc), "d")
	f.mu.Lock()
	f.snap = Snapshot{Version: v, Digest: Digest(b), Doc: b}
	f.mu.Unlock()
	f.n.Notify("env")
}

func (f *fakeSource) Lookup(r *http.Request, tok string) (string, Snapshot, <-chan struct{}, error) {
	ch := f.n.Wait("env")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if tok != f.tok {
		return "", Snapshot{}, nil, ErrUnauthorized
	}
	return "env", f.snap, ch, nil
}

func newFake(t *testing.T) (*fakeSource, *httptest.Server, *Limiter) {
	tok, _ := NewToken()
	f := &fakeSource{tok: tok}
	f.set(`{"a":1,"b":{"c":[1,2]}}`, 1)
	lim := &Limiter{}
	srv := httptest.NewServer(&Handler{Source: f, Limiter: lim})
	t.Cleanup(srv.Close)
	return f, srv, lim
}

func get(t *testing.T, url, tok string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	return res, string(b)
}

func code(body string) string {
	var e struct {
		Error struct{ Code string } `json:"error"`
	}
	_ = json.Unmarshal([]byte(body), &e)
	return e.Error.Code
}

func TestHandler(t *testing.T) {
	f, srv, _ := newFake(t)
	etag := `"` + f.snap.Digest + `"`

	res, body := get(t, srv.URL+"/v1/config", f.tok, nil)
	if res.StatusCode != 200 || body != `{"a":1,"b":{"c":[1,2]}}` || res.Header.Get("ETag") != etag ||
		res.Header.Get("Berth-Config-Version") != "1" || res.Header.Get("Cache-Control") != "no-store" ||
		res.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("get: %d %s %v", res.StatusCode, body, res.Header)
	}
	res, body = get(t, srv.URL+"/v1/config/b", f.tok, nil)
	if res.StatusCode != 200 || body != `{"c":[1,2]}` || res.Header.Get("ETag") != etag {
		t.Fatalf("key: %d %s", res.StatusCode, body)
	}
	res, body = get(t, srv.URL+"/v1/config/missing", f.tok, nil)
	if res.StatusCode != 404 || code(body) != "not_found" {
		t.Fatalf("missing key: %d %s", res.StatusCode, body)
	}
	for _, h := range []string{etag, "W/" + etag, `"x", ` + etag, "*"} {
		res, body = get(t, srv.URL+"/v1/config", f.tok, map[string]string{"If-None-Match": h})
		if res.StatusCode != 304 || body != "" || res.Header.Get("ETag") != etag {
			t.Fatalf("304 for %s: %d %s", h, res.StatusCode, body)
		}
	}
	res, _ = get(t, srv.URL+"/v1/config", f.tok, map[string]string{"If-None-Match": `"stale"`})
	if res.StatusCode != 200 {
		t.Fatalf("stale etag: %d", res.StatusCode)
	}
	// wait without If-None-Match, or with a stale one: immediately 200
	start := time.Now()
	res, _ = get(t, srv.URL+"/v1/config?wait=30", f.tok, nil)
	res2, _ := get(t, srv.URL+"/v1/config?wait=30", f.tok, map[string]string{"If-None-Match": `"stale"`})
	if res.StatusCode != 200 || res2.StatusCode != 200 || time.Since(start) > time.Second {
		t.Fatalf("wait without a matching etag: %d %d after %v", res.StatusCode, res2.StatusCode, time.Since(start))
	}

	for _, tc := range []struct{ tok, path, code string }{
		{"", "/v1/config", "unauthorized"},
		{"nope", "/v1/config", "unauthorized"},
		{"bcfg_" + f.tok[5:10] + f.tok[10:], "/v1/config?wait=0", "bad_request"},
		{f.tok, "/v1/config?wait=61", "bad_request"},
		{f.tok, "/v1/config?wait=x", "bad_request"},
		{f.tok, "/v1/config/a/b", "not_found"},
		{f.tok, "/v1/configx", "not_found"},
	} {
		_, body := get(t, srv.URL+tc.path, tc.tok, nil)
		if code(body) != tc.code {
			t.Errorf("%s %q: %s", tc.path, tc.tok, body)
		}
	}
	other, _ := NewToken()
	if res, body := get(t, srv.URL+"/v1/config", other, nil); res.StatusCode != 401 || code(body) != "unauthorized" {
		t.Fatalf("other token: %d %s", res.StatusCode, body)
	}
	req, _ := http.NewRequest("POST", srv.URL+"/v1/config", nil)
	req.Header.Set("Authorization", "Bearer "+f.tok)
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != 405 {
		t.Fatalf("POST: %d", res.StatusCode)
	}
}

func TestLongPoll(t *testing.T) {
	f, srv, _ := newFake(t)
	etag := `"` + f.snap.Digest + `"`

	// timeout: 304 after the wait, not before
	start := time.Now()
	res, _ := get(t, srv.URL+"/v1/config?wait=1", f.tok, map[string]string{"If-None-Match": etag})
	if el := time.Since(start); res.StatusCode != 304 || el < time.Second || el > 3*time.Second {
		t.Fatalf("timeout: %d after %v", res.StatusCode, el)
	}

	// a change wakes the poll at once
	type out struct {
		res  *http.Response
		body string
		at   time.Time
	}
	done := make(chan out, 1)
	go func() {
		res, body := get(t, srv.URL+"/v1/config?wait=30", f.tok, map[string]string{"If-None-Match": etag})
		done <- out{res, body, time.Now()}
	}()
	time.Sleep(200 * time.Millisecond)
	changed := time.Now()
	f.set(`{"a":2}`, 2)
	select {
	case o := <-done:
		if o.res.StatusCode != 200 || o.body != `{"a":2}` || o.res.Header.Get("Berth-Config-Version") != "2" {
			t.Fatalf("woken: %d %s", o.res.StatusCode, o.body)
		}
		if lat := o.at.Sub(changed); lat > 500*time.Millisecond {
			t.Fatalf("wake-up took %v", lat)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("not woken")
	}

	// a notify without a new digest keeps waiting
	etag = `"` + f.snap.Digest + `"`
	go func() {
		res, body := get(t, srv.URL+"/v1/config?wait=1", f.tok, map[string]string{"If-None-Match": etag})
		done <- out{res, body, time.Now()}
	}()
	time.Sleep(100 * time.Millisecond)
	f.n.Notify("env")
	o := <-done
	if o.res.StatusCode != 304 {
		t.Fatalf("spurious wake-up answered %d", o.res.StatusCode)
	}

	// the token is checked again after a wake-up
	go func() {
		res, body := get(t, srv.URL+"/v1/config?wait=10", f.tok, map[string]string{"If-None-Match": etag})
		done <- out{res, body, time.Now()}
	}()
	time.Sleep(100 * time.Millisecond)
	old := f.tok
	f.mu.Lock()
	f.tok, _ = NewToken()
	f.mu.Unlock()
	f.set(`{"a":3}`, 3)
	o = <-done
	if o.res.StatusCode != 401 {
		t.Fatalf("revoked token during a poll: %d %s (token %s)", o.res.StatusCode, o.body, old[:8])
	}
}

func TestRateLimit(t *testing.T) {
	now := time.Unix(1000, 0)
	l := &Limiter{Rate: 10, Burst: 5, Now: func() time.Time { return now }}
	n := 0
	for i := 0; i < 20; i++ {
		if l.Allow("a") {
			n++
		}
	}
	if n != 5 || !l.Allow("b") {
		t.Fatalf("burst: %d", n)
	}
	now = now.Add(time.Second / 2)
	n = 0
	for i := 0; i < 20; i++ {
		if l.Allow("a") {
			n++
		}
	}
	if n != 5 {
		t.Fatalf("refill after 0.5 s at 10/s capped at the burst: %d", n)
	}

	f, srv, lim := newFake(t)
	fixed := time.Unix(2000, 0)
	lim.Now = func() time.Time { return fixed }
	codes := map[int]int{}
	for i := 0; i < 210; i++ {
		res, _ := get(t, srv.URL+"/v1/config", f.tok, nil)
		codes[res.StatusCode]++
		if res.StatusCode == 429 && res.Header.Get("Retry-After") != "1" {
			t.Fatal("429 without Retry-After")
		}
	}
	if codes[200] != 200 || codes[429] != 10 {
		t.Fatalf("default limit 200 burst: %v", codes)
	}
}
