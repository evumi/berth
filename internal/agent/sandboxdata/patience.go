package sandboxdata

import (
	"errors"
	"io"
	"net/http"
	"os"
	"sync/atomic"
	"time"
)

// A streamed transfer holds one of the node's slots for as long as its client takes, and the
// token that authorizes it can be valid for hours. The time spent waiting for the client is
// therefore limited by a token bucket of size transferPatience, refilled for every byte that
// moved at transferMinRate. Because credit is capped at transferPatience, a fast burst can never
// buy hours of stall tolerance, while any steady link at or above transferMinRate can stream
// indefinitely. The sandbox's own work (unpacking, redacting) does not count.
var (
	transferPatience = time.Minute
	transferMinRate  = float64(8 << 10) // bytes per second
)

type patience struct {
	// used is how much of transferPatience has been spent waiting without matching throughput.
	// Always >= 0, so deadline() is never more than transferPatience in the future.
	used time.Duration
}

func (p *patience) deadline() time.Time {
	return time.Now().Add(transferPatience - p.used)
}

func (p *patience) add(since time.Time, n int) {
	dt := time.Since(since)
	if dt < 0 {
		dt = 0
	}
	p.used += dt
	if n <= 0 || transferMinRate <= 0 {
		return
	}
	earnedSec := float64(n) / transferMinRate
	if earnedSec >= p.used.Seconds() {
		p.used = 0
		return
	}
	p.used -= time.Duration(earnedSec * float64(time.Second))
}

// patientReader reads an upload's body.
type patientReader struct {
	r  io.Reader
	rc *http.ResponseController
	p  patience
	// gaveUp: the client took too long. Kept here because an unpacker reports it as a bad archive.
	gaveUp atomic.Bool
}

func newPatientReader(w http.ResponseWriter, body io.Reader) *patientReader {
	return &patientReader{r: body, rc: http.NewResponseController(w)}
}

func (r *patientReader) Read(b []byte) (int, error) {
	_ = r.rc.SetReadDeadline(r.p.deadline()) // not supported (tests): no limit
	start := time.Now()
	n, err := r.r.Read(b)
	r.p.add(start, n)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		r.gaveUp.Store(true)
	}
	if err == io.EOF {
		// The server watches the connection from here on to notice that the client left. A deadline
		// left behind would look like that while the sandbox still finishes the write. After any
		// other error it stays: the server reads the rest of the body before it answers.
		_ = r.rc.SetReadDeadline(time.Time{})
	}
	return n, err
}

// patientWriter writes a download.
type patientWriter struct {
	http.ResponseWriter
	rc *http.ResponseController
	p  patience
}

func newPatientWriter(w http.ResponseWriter) *patientWriter {
	return &patientWriter{ResponseWriter: w, rc: http.NewResponseController(w)}
}

func (w *patientWriter) Write(b []byte) (int, error) {
	_ = w.rc.SetWriteDeadline(w.p.deadline())
	start := time.Now()
	n, err := w.ResponseWriter.Write(b)
	w.p.add(start, n)
	_ = w.rc.SetWriteDeadline(time.Time{})
	return n, err
}

func (w *patientWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
