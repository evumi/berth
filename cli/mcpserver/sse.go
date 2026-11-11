package mcpserver

import (
	"bufio"
	"io"
	"strings"
)

// NewSSEReader reads server-sent events from body; Close closes body.
func NewSSEReader(body io.ReadCloser) EventReader {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	return &sseReader{sc: sc, body: body}
}

type sseReader struct {
	sc   *bufio.Scanner
	body io.ReadCloser
}

func (r *sseReader) Next() (string, []byte, error) {
	event, data := "", []byte(nil)
	for r.sc.Scan() {
		line := r.sc.Text()
		switch {
		case line == "":
			if event != "" || data != nil {
				return event, data, nil
			}
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")...)
		}
	}
	if event != "" || data != nil {
		return event, data, nil
	}
	if err := r.sc.Err(); err != nil {
		return "", nil, io.ErrUnexpectedEOF
	}
	return "", nil, io.EOF
}

func (r *sseReader) Close() error { return r.body.Close() }
