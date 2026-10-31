package updates

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/evumi/berth/internal/selfupdate"
)

const downloadAttempts = 4

var errDownloadStalled = errors.New("no download data received for 90 seconds")

// DownloadProgress contains safe facts only, never signed URLs or credentials.
type DownloadProgress struct {
	Asset          string    `json:"asset"`
	ReceivedBytes  int64     `json:"received_bytes"`
	TotalBytes     int64     `json:"total_bytes"`
	BytesPerSecond int64     `json:"bytes_per_second"`
	Attempt        int       `json:"attempt"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type downloadProgressKey struct{}

// Download streams an asset with a two-hour budget and an idle-data deadline.
// Interrupted transfers resume with Range and a fresh signed URL. Staging still
// verifies the signature and checksum before installing any downloaded bytes.
func (c *Client) Download(ctx context.Context, a Asset, w io.Writer, maxBytes int64) error {
	if a.Size > maxBytes || maxBytes < 0 {
		return fmt.Errorf("download %s: larger than %d bytes", a.Name, maxBytes)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()
	// Client.Timeout includes the entire body, even when a slow transfer is
	// making progress. Replace it with the per-attempt idle deadline below.
	client := *c
	httpClient := *c.HTTP
	httpClient.Timeout = 0
	client.HTTP = &httpClient
	idle := c.downloadIdleTimeout
	if idle <= 0 {
		idle = 90 * time.Second
	}
	var received, transferred int64
	started, lastNotice := time.Now(), time.Time{}
	notify := func(attempt int, force bool) {
		now := time.Now()
		if !force && now.Sub(lastNotice) < 250*time.Millisecond {
			return
		}
		lastNotice = now
		if fn, ok := ctx.Value(downloadProgressKey{}).(func(DownloadProgress)); ok {
			rate := int64(float64(transferred) / max(now.Sub(started).Seconds(), 0.001))
			fn(DownloadProgress{Asset: a.Name, ReceivedBytes: received, TotalBytes: a.Size, BytesPerSecond: rate, Attempt: attempt, UpdatedAt: now.UTC()})
		}
	}
	var last error
	for attempt := 1; attempt <= downloadAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return safeRequestError("download "+a.Name, err)
		}
		notify(attempt, true)
		attemptCtx, stop := context.WithCancelCause(ctx)
		timer := time.AfterFunc(idle, func() { stop(errDownloadStalled) })
		headers := http.Header{"Accept-Encoding": {"identity"}}
		if received > 0 {
			headers.Set("Range", fmt.Sprintf("bytes=%d-", received))
		}
		if !selfupdate.IsRelease(a.PublicTag) || !publicAssetName(a.PublicTag, a.Name) {
			timer.Stop()
			stop(nil)
			return errors.New("invalid public release asset")
		}
		resp, err := client.publicRequest(attemptCtx, a.PublicTag+"/"+a.Name, headers)
		retry := false
		if err == nil {
			if resp.StatusCode == http.StatusPartialContent {
				var first, lastByte, total int64
				var trailing string
				n, _ := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-%d/%d%s", &first, &lastByte, &total, &trailing)
				if n != 3 || first != received || lastByte < first || total <= lastByte || total > maxBytes || (a.Size > 0 && total != a.Size) {
					err = errors.New("server returned an invalid download range")
				}
			} else if received > 0 {
				// A host may ignore Range. Never append its full response to the
				// already-written bytes; reset only a restartable destination.
				err = resetDownload(w)
				if err == nil {
					received = 0
					notify(attempt, true)
				}
			}
			if err == nil {
				pw := &downloadWriter{writer: w, progress: func(n int) {
					received += int64(n)
					transferred += int64(n)
					timer.Reset(idle)
					notify(attempt, false)
				}}
				_, err = io.Copy(pw, io.LimitReader(resp.Body, maxBytes-received+1))
				if pw.err != nil {
					err = fmt.Errorf("write download: %w", pw.err)
				} else if received > maxBytes {
					err = fmt.Errorf("download exceeds %d bytes", maxBytes)
				} else if err != nil || (a.Size > 0 && received != a.Size) {
					if err == nil {
						err = io.ErrUnexpectedEOF
					}
					retry = true
				}
			}
			resp.Body.Close()
		} else {
			var ce *CheckError
			retry = errors.As(err, &ce) && ce.Code == CodeNetwork
			if errors.Is(err, errNotFound) {
				err = fmt.Errorf("asset %s: %w", a.Name, ErrPublishing)
			}
		}
		timer.Stop()
		cause := context.Cause(attemptCtx)
		stop(nil)
		notify(attempt, true)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return safeRequestError("download "+a.Name, ctx.Err())
		}
		if errors.Is(cause, errDownloadStalled) {
			err, retry = errDownloadStalled, true
		} else if retry {
			// Body errors can also include a private redirect URL.
			err = safeRequestError("download "+a.Name, err)
		}
		last = err
		if !retry || attempt == downloadAttempts {
			break
		}
		pause := time.NewTimer(time.Duration(attempt) * 250 * time.Millisecond)
		select {
		case <-ctx.Done():
			pause.Stop()
			return safeRequestError("download "+a.Name, ctx.Err())
		case <-pause.C:
		}
	}
	return fmt.Errorf("download %s stopped after %d of %d bytes: %w", a.Name, received, a.Size, last)
}

func resetDownload(w io.Writer) error {
	if f, ok := w.(interface {
		io.Seeker
		Truncate(int64) error
	}); ok {
		if err := f.Truncate(0); err != nil {
			return err
		}
		_, err := f.Seek(0, io.SeekStart)
		return err
	}
	if r, ok := w.(interface{ Reset() }); ok {
		r.Reset()
		return nil
	}
	return errors.New("download server ignored Range and the destination cannot be restarted")
}

type downloadWriter struct {
	writer   io.Writer
	progress func(int)
	err      error
}

func (w *downloadWriter) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	if n != len(p) && err == nil {
		err = io.ErrShortWrite
	}
	w.err = err
	if n > 0 {
		w.progress(n)
	}
	return n, err
}
