package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/gzip"
)

// The agent runs under a 128 MiB soft memory limit: replaying a dump must not hold it in memory.
func TestRestoreLibSQLDoesNotBufferTheDump(t *testing.T) {
	const size = 64 << 20
	line := "INSERT INTO t VALUES('é\"\\<>&');\n"
	var zipped bytes.Buffer
	gz := gzip.NewWriter(&zipped)
	for n := 0; n < size; n += len(line) {
		_, _ = gz.Write([]byte(line))
	}
	_ = gz.Close()
	sum := sha256.Sum256(zipped.Bytes())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{"results":[{"type":"ok"},{"type":"ok"}]}`))
	}))
	defer srv.Close()

	defer debug.SetGCPercent(debug.SetGCPercent(10))
	runtime.GC()
	var base, peak runtime.MemStats
	runtime.ReadMemStats(&base)
	var max atomic.Uint64
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			runtime.ReadMemStats(&peak)
			if peak.HeapAlloc > max.Load() {
				max.Store(peak.HeapAlloc)
			}
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	payload := &s3PayloadReader{raw: io.NopCloser(strings.NewReader("")), r: bytes.NewReader(zipped.Bytes()), hash: sha256.New(), expected: hex.EncodeToString(sum[:])}
	applied, err := restoreLibSQL(context.Background(), srv.URL, "token", payload)
	close(stop)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if applied < size {
		t.Fatalf("applied %d bytes, want at least %d", applied, size)
	}
	grew := int64(max.Load()) - int64(base.HeapAlloc)
	t.Logf("peak heap growth %d MiB for a %d MiB dump", grew>>20, size>>20)
	if grew > 32<<20 {
		t.Fatalf("heap grew by %d MiB", grew>>20)
	}
}

// Characters cut by a read boundary must reach sqld whole.
func TestRestoreLibSQLKeepsMultibyteText(t *testing.T) {
	sql := "x" + strings.Repeat("é€😀\"\\\n<&>", 20000)
	var zipped, body bytes.Buffer
	gz := gzip.NewWriter(&zipped)
	_, _ = gz.Write([]byte(sql))
	_ = gz.Close()
	payload := &s3PayloadReader{raw: io.NopCloser(strings.NewReader("")), r: bytes.NewReader(zipped.Bytes()), hash: sha256.New()}
	n, err := writeLibSQLPipeline(&body, payload)
	if err != nil || n != int64(len(sql)) {
		t.Fatalf("wrote %d of %d bytes: %v", n, len(sql), err)
	}
	var req struct {
		Requests []struct {
			SQL string `json:"sql"`
		} `json:"requests"`
	}
	if err := json.Unmarshal(body.Bytes(), &req); err != nil || len(req.Requests) != 2 || req.Requests[0].SQL != sql {
		t.Fatalf("the dump changed on the way: %v", err)
	}
}
