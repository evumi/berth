package updates

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDownloadResumesInterruptedBody(t *testing.T) {
	for _, mode := range []string{"range", "ignored", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					w.Header().Set("Content-Length", "10")
					w.Write([]byte("0123"))
					return // deliberately truncated response
				}
				if r.Header.Get("Range") != "bytes=4-" || r.Header.Get("Accept-Encoding") != "identity" {
					t.Errorf("resume headers: Range=%q Encoding=%q", r.Header.Get("Range"), r.Header.Get("Accept-Encoding"))
				}
				switch mode {
				case "ignored":
					w.Write([]byte("0123456789"))
				case "invalid":
					w.Header().Set("Content-Range", "bytes 2-9/10")
					w.WriteHeader(http.StatusPartialContent)
					w.Write([]byte("23456789"))
				default:
					w.Header().Set("Content-Range", "bytes 4-9/10")
					w.WriteHeader(http.StatusPartialContent)
					w.Write([]byte("456789"))
				}
			}))
			defer server.Close()
			c := &Client{HTTP: NewHTTPClient(time.Second), GitHubAPI: server.URL, Repo: "evumi/berth"}
			var progress []DownloadProgress
			ctx := context.WithValue(context.Background(), downloadProgressKey{}, func(p DownloadProgress) { progress = append(progress, p) })
			var out bytes.Buffer
			err := c.Download(ctx, goodToken, Asset{ID: 1, Name: "archive", Size: 10}, &out, 100)
			if mode == "invalid" {
				if err == nil || !strings.Contains(err.Error(), "invalid download range") || out.String() != "0123" {
					t.Fatalf("invalid range accepted: %v %q", err, out.String())
				}
				return
			}
			if err != nil || out.String() != "0123456789" || calls.Load() != 2 {
				t.Fatalf("resume: calls=%d bytes=%q error=%v", calls.Load(), out.String(), err)
			}
			last := progress[len(progress)-1]
			if progress[0].ReceivedBytes != 0 || last.ReceivedBytes != 10 || last.TotalBytes != 10 || last.Attempt != 2 || last.Asset != "archive" {
				t.Fatalf("progress: %+v", progress)
			}
		})
	}
}

func TestDownloadSlowProgressSurvivesClientTotalTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "5")
		for range 5 {
			w.Write([]byte("x"))
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(40 * time.Millisecond):
			}
		}
	}))
	defer server.Close()
	c := &Client{HTTP: NewHTTPClient(10 * time.Millisecond), GitHubAPI: server.URL, Repo: "evumi/berth", downloadIdleTimeout: time.Second}
	var out bytes.Buffer
	if err := c.Download(context.Background(), goodToken, Asset{ID: 1, Name: "slow", Size: 5}, &out, 10); err != nil || out.String() != "xxxxx" {
		t.Fatalf("slow transfer: %v %q", err, out.String())
	}
}

func TestDownloadIdleReconnectAndCancellation(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Length", "4")
			w.Write([]byte("ab"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		if r.Header.Get("Range") != "bytes=2-" {
			t.Errorf("range: %s", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", "bytes 2-3/4")
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte("cd"))
	}))
	defer server.Close()
	c := &Client{HTTP: NewHTTPClient(time.Second), GitHubAPI: server.URL, Repo: "evumi/berth", downloadIdleTimeout: 100 * time.Millisecond}
	var out bytes.Buffer
	if err := c.Download(context.Background(), goodToken, Asset{ID: 1, Name: "idle", Size: 4}, &out, 10); err != nil || out.String() != "abcd" {
		t.Fatalf("idle resume: %v %q", err, out.String())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Download(ctx, goodToken, Asset{ID: 1}, io.Discard, 10); err == nil || calls.Load() != 2 {
		t.Fatalf("cancelled download retried: %v calls=%d", err, calls.Load())
	}
}

type failingDownloadWriter struct{}

func (failingDownloadWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestDownloadDoesNotRetryLocalWriteFailure(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.Write([]byte("data")) }))
	defer server.Close()
	c := &Client{HTTP: NewHTTPClient(time.Second), GitHubAPI: server.URL, Repo: "evumi/berth"}
	err := c.Download(context.Background(), goodToken, Asset{ID: 1, Size: 4}, failingDownloadWriter{}, 10)
	if !errors.Is(err, io.ErrClosedPipe) || calls.Load() != 1 {
		t.Fatalf("write error: %v calls=%d", err, calls.Load())
	}
}

func TestDownloadResumeRedirectDoesNotLeakCredentials(t *testing.T) {
	var calls atomic.Int32
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("credential leaked to asset host")
		}
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Length", "6")
			w.Write([]byte("abc"))
			return
		}
		if r.Header.Get("Range") != "bytes=3-" {
			t.Error("range lost on redirect")
		}
		w.Header().Set("Content-Range", "bytes 3-5/6")
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte("def"))
	}))
	defer storage.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+goodToken {
			t.Error("API credential missing")
		}
		http.Redirect(w, r, storage.URL+"/asset", http.StatusFound)
	}))
	defer api.Close()
	c := &Client{HTTP: NewHTTPClient(time.Second), GitHubAPI: api.URL, Repo: "evumi/berth"}
	var out bytes.Buffer
	if err := c.Download(context.Background(), goodToken, Asset{ID: 1, Size: 6}, &out, 10); err != nil || out.String() != "abcdef" {
		t.Fatalf("redirect resume: %v %q", err, out.String())
	}
}

func TestDownloadIgnoredRangeTruncatesFile(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Length", "6")
			w.Write([]byte("abc"))
			return
		}
		w.Write([]byte("abcdef"))
	}))
	defer server.Close()
	f, err := os.CreateTemp(t.TempDir(), "download")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c := &Client{HTTP: NewHTTPClient(time.Second), GitHubAPI: server.URL, Repo: "evumi/berth"}
	if err := c.Download(context.Background(), goodToken, Asset{ID: 1, Size: 6}, f, 10); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(f.Name())
	if err != nil || string(got) != "abcdef" {
		t.Fatalf("file restart: %v %q", err, got)
	}
}
