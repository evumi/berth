package docker

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"github.com/moby/moby/api/pkg/stdcopy"

	"github.com/evumi/berth/internal/agent/redact"
)

// A line longer than partialSize reaches the reader as several entries, each with its own
// timestamp (json-file, Timestamps: true). The value straddles the first split.
func TestLogPipeSplitLine(t *testing.T) {
	const secret = "s3cr3t-value-across-the-split"
	const ts = "2026-11-12T02:47:37.808563613Z "
	line := strings.Repeat("a", partialSize-10) + secret + strings.Repeat("b", partialSize+100)
	var entries []string // what the daemon logs: partialSize-byte pieces, the last with '\n'
	for rest := line; ; rest = rest[partialSize:] {
		if len(rest) < partialSize {
			entries = append(entries, ts+rest+"\n")
			break
		}
		entries = append(entries, ts+rest[:partialSize])
	}
	entries = append(entries, ts+"next\n")
	want := strings.Repeat("a", partialSize-10) + "***" + strings.Repeat("b", partialSize+100) + "\nnext\n"

	run := func(t *testing.T, framed bool, write func(p *logPipe)) {
		var out bytes.Buffer
		emit := func(l LogLine) { out.Write(l.Data) }
		p := newLogPipe(redact.New([]string{secret}), "inst", false, emit)
		if framed {
			p = newFramedLogPipe(redact.New([]string{secret}), "inst", false, emit)
		}
		write(p)
		p.flush()
		if got := out.String(); got != want {
			i := 0
			for i < len(got) && i < len(want) && got[i] == want[i] {
				i++
			}
			t.Fatalf("output differs at byte %d: got %q", i, got[max(0, i-20):min(len(got), i+60)])
		}
	}
	t.Run("stdcopy", func(t *testing.T) {
		var mux bytes.Buffer
		for _, e := range entries { // one frame per entry, as the daemon writes them
			mux.Write([]byte{byte(stdcopy.Stdout), 0, 0, 0})
			_ = binary.Write(&mux, binary.BigEndian, uint32(len(e)))
			mux.WriteString(e)
		}
		run(t, true, func(p *logPipe) {
			if _, err := stdcopy.StdCopy(p, p, &mux); err != nil {
				t.Fatal(err)
			}
		})
	})
	raw := strings.Join(entries, "")
	for _, chunk := range []int{1, 7, 4096, 32 << 10, len(raw)} {
		t.Run(fmt.Sprintf("tty chunk %d", chunk), func(t *testing.T) {
			run(t, false, func(p *logPipe) {
				for s := raw; len(s) > 0; {
					n := min(chunk, len(s))
					_, _ = p.Write([]byte(s[:n]))
					s = s[n:]
				}
			})
		})
	}
}

// A line of exactly partialSize bytes: the daemon logs it full, then its newline alone.
func TestLogPipeExactPartial(t *testing.T) {
	const ts = "2026-11-12T02:47:37.808563613Z "
	body := strings.Repeat("x", partialSize)
	raw := ts + body + ts + "\n" + ts + "after\n"
	var out bytes.Buffer
	p := newLogPipe(nil, "", false, func(l LogLine) { out.Write(l.Data) })
	_, _ = p.Write([]byte(raw))
	p.flush()
	if got, want := out.String(), body+"\nafter\n"; got != want {
		t.Fatalf("got %d bytes, tail %q", len(got), got[max(0, len(got)-40):])
	}
}

// Non-env strict secrets (redact list, container files) must never be downgraded to whole-token
// matching by SplitLogValues even if a short non-secret env variable holds the same value.
func TestContainerRedactorKeepsStrictSecretsStrict(t *testing.T) {
	env := []string{"APP_TAG=abcd12", "OTHER_TAG=wxyz89"}
	red := containerRedactor([]string{"abcd12"}, []string{"abcd12", "wxyz89"}, env)
	// "abcd12" came from strict (non-env), so it must redact even inside a longer word.
	if got := red.String("prefixabcd12suffix"); got != "prefix***suffix" {
		t.Fatalf("strict secret downgraded: got %q", got)
	}
	// "wxyz89" came only from a short non-secret env var, so it stays whole-token only.
	if got := red.String("prefixwxyz89suffix and wxyz89"); got != "prefixwxyz89suffix and ***" {
		t.Fatalf("token-only env secret mishandled: got %q", got)
	}
}
