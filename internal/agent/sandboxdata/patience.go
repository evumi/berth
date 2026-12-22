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
// therefore limited: a minute, and more for every byte that did move, at a rate any usable link
// reaches. The sandbox's own work (unpacking, redacting) does not count.
var (
	transferPatience = time.Minute
	transferMinRate  = float64(8 << 10) // bytes per second
)

type patience struct {
	waited time.Duration
	moved  int64
}

func (p *patience) deadline() time.Time {
	earned := time.Duration(float64(p.moved) / transferMinRate * float64(time.Second))
	return time.Now().Add(transferPatience + earned - p.waited)
}

func (p *patience) add(since time.Time, n int) {
	p.waited += time.Since(since)
	p.moved += int64(n)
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
