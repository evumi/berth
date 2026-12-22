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
