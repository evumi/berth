package config

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// dripReader gives one byte every step, count times.
type dripReader struct {
	step  time.Duration
	count int
}

func (r *dripReader) Read(p []byte) (int, error) {
	if r.count == 0 {
		return 0, io.EOF
	}
	time.Sleep(r.step)
	r.count--
	p[0] = 'x'
	return 1, nil
}

func TestSandboxTransfersOnlyHaveToKeepMoving(t *testing.T) {
	const timeout, chunks = 100 * time.Millisecond, 10
	release := make(chan struct{})
	stall := func(r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stalls := r.URL.Query().Get("path") == "/stalls"
		if r.Method == http.MethodPut {
			if stalls {
				stall(r)
				return
			}
			n, _ := io.Copy(io.Discard, r.Body)
			w.Write([]byte(`{"size":` + strconv.FormatInt(n, 10) + `}`))
			return
		}
		for range chunks {
			time.Sleep(timeout / 4)
			w.Write([]byte("x"))
			w.(http.Flusher).Flush()
		}
		if stalls {
			stall(r)
		}
	}))
	defer srv.Close()
	defer close(release)
	c := NewSandboxClient(srv.URL, "org_1", "tok", WithSandboxTimeout(timeout))
	ctx := context.Background()
	timedOut := func(err error) bool {
		var e *Error
		return errors.As(err, &e) && e.Code == "timeout"
	}

	if n, err := c.DownloadFileStream(ctx, "sbx_1", "/file", io.Discard); err != nil || n != chunks {
		t.Errorf("a slow download: %d bytes, %v", n, err)
	}
	if n, err := c.DownloadFileStream(ctx, "sbx_1", "/stalls", io.Discard); !timedOut(err) || n != chunks {
		t.Errorf("a download that stalls: %d bytes, %v", n, err)
	}
	if res, err := c.UploadFileStream(ctx, "sbx_1", "/file", &dripReader{step: timeout / 4, count: chunks}, ""); err != nil || res.Size != chunks {
		t.Errorf("a slow upload: %+v, %v", res, err)
	}
	big := bytes.NewReader(make([]byte, 32<<20)) // more than the sockets take
	if _, err := c.UploadFileStream(ctx, "sbx_1", "/stalls", big, ""); !timedOut(err) {
		t.Errorf("an upload that stalls: %v", err)
	}
	// The caller's own deadline is for the whole transfer.
	short, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if _, err := c.DownloadFileStream(short, "sbx_1", "/file", io.Discard); !timedOut(err) {
		t.Errorf("a deadline: %v", err)
	}
}

func TestSandboxUploadKeepsItsLength(t *testing.T) {
	var length int64
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		length = r.ContentLength
		io.Copy(io.Discard, r.Body)
		return jsonResp(200, map[string]any{"size": r.ContentLength}), nil
	})}
	c := NewSandboxClient("https://panel.example.com", "org_1", "tok", WithSandboxHTTPClient(hc))
	if _, err := c.UploadFileStream(context.Background(), "sbx_1", "/file", bytes.NewReader(make([]byte, 1234)), ""); err != nil || length != 1234 {
		t.Fatalf("length %d, %v", length, err)
	}
}

func TestSandboxUploadGetBodyWrapped(t *testing.T) {
	const timeout = 60 * time.Millisecond
	var replaySize int64
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.GetBody == nil {
			t.Error("expected req.GetBody to be set for bytes.Reader")
			return jsonResp(500, map[string]any{"error": "missing GetBody"}), nil
		}
		// Simulate an HTTP retry/redirect invoking GetBody and reading slowly (longer than timeout overall).
		b, err := r.GetBody()
		if err != nil {
			return nil, err
		}
		defer b.Close()
		buf := make([]byte, 1)
		for {
			time.Sleep(timeout / 3)
			n, rerr := b.Read(buf)
			replaySize += int64(n)
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				return nil, rerr
			}
			if r.Context().Err() != nil {
				return nil, r.Context().Err()
			}
		}
		return jsonResp(200, map[string]any{"size": replaySize}), nil
	})}
	c := NewSandboxClient("https://panel.example.com", "org_1", "tok", WithSandboxHTTPClient(hc), WithSandboxTimeout(timeout))
	res, err := c.UploadFileStream(context.Background(), "sbx_1", "/file", bytes.NewReader([]byte("abcdef")), "")
	if err != nil || res.Size != 6 || replaySize != 6 {
		t.Fatalf("UploadFileStream via wrapped GetBody = (%+v, %v) replaySize=%d", res, err, replaySize)
	}
}

type blockingBody struct {
	ctx context.Context
}

func (b *blockingBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *blockingBody) Close() error { return nil }

func TestSandboxUploadResponseStallReturnsTimeout(t *testing.T) {
	const timeout = 50 * time.Millisecond
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_, _ = io.Copy(io.Discard, r.Body)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       &blockingBody{ctx: r.Context()},
		}, nil
	})}
	c := NewSandboxClient("https://panel.example.com", "org_1", "tok", WithSandboxHTTPClient(hc), WithSandboxTimeout(timeout))
	_, err := c.UploadFileStream(context.Background(), "sbx_1", "/file", bytes.NewReader([]byte("hello")), "")
	var e *Error
	if !errors.As(err, &e) || e.Code != "timeout" {
		t.Fatalf("upload response stall err = %v, want *Error{Code: \"timeout\"}", err)
	}
}

func TestSandboxTransferTimerNotRearmedAfterDone(t *testing.T) {
	c := NewSandboxClient("https://panel.example.com", "org_1", "tok", WithSandboxTimeout(25*time.Millisecond))
	ctx, moved, done := c.transferContext(context.Background())
	done()
	// Late moved() calls after done() must not re-arm the stopped timer or race.
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		for range 20 {
			moved()
		}
	}()
	for range 20 {
		moved()
	}
	<-doneCh
	time.Sleep(60 * time.Millisecond)
	if !errors.Is(context.Cause(ctx), context.Canceled) {
		t.Fatalf("cause = %v, want context.Canceled (timer must stay stopped)", context.Cause(ctx))
	}
}
