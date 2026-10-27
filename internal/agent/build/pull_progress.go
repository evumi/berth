package build

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/client"
)

const buildkitPullTimeout = 10 * time.Minute
const buildkitPullStall = 2 * time.Minute

var errBuildkitPullStalled = errors.New("buildkitd image pull received no progress for 2m; check node registry access or Docker registry mirrors")

func (m *daemons) pullWithProgress(ctx context.Context, ref string, out *lineWriter) error {
	ctx, timeoutCancel := context.WithTimeout(ctx, buildkitPullTimeout)
	defer timeoutCancel()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	p := newPullProgress(out)
	// Some Docker/containerd versions omit download byte events while a pull is
	// making progress. Until bytes have actually been observed, absence of API
	// progress is not evidence of a stalled transfer; retain the total deadline.
	stop := watchPullStall(ctx, cancel, &p.lastActivity, buildkitPullStall)
	defer stop()
	out.Line(fmt.Sprintf("buildkitd image: waiting for Docker layer byte progress (overall limit %s)", buildkitPullTimeout))
	rc, err := m.docker.ImagePull(ctx, ref, client.ImagePullOptions{})
	if err == nil {
		defer rc.Close()
		for msg, readErr := range rc.JSONMessages(ctx) {
			if readErr != nil {
				err = readErr
				break
			}
			if msg.Error != nil {
				err = msg.Error
				break
			}
			p.update(msg)
		}
		p.report()
	}
	if cause := context.Cause(ctx); cause != nil {
		return fmt.Errorf("buildkitd image pull (total limit %s): %w", buildkitPullTimeout, cause)
	}
	if err != nil {
		return fmt.Errorf("build: pull %s: %w", ref, err)
	}
	return nil
}

func watchPullStall(ctx context.Context, cancel context.CancelCauseFunc, last *atomic.Int64, stall time.Duration) func() {
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(max(time.Millisecond, min(time.Second, stall/4)))
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case now := <-tick.C:
				if observed := last.Load(); observed != 0 && now.Sub(time.Unix(0, observed)) >= stall {
					cancel(errBuildkitPullStalled)
					return
				}
			}
		}
	}()
	return func() { close(stop); <-done }
}

type pullProgress struct {
	out        *lineWriter
	layers     map[string]jsonstream.Message
	status     string
	last       time.Time
	lastLine   string
	now        func() time.Time
	lastBytes  int64
	completed  map[string]bool
	downloaded map[string]int64
	totals     map[string]int64
	// Only the watchdog reads lastActivity concurrently. Other state is owned by
	// the JSON message consumer. Zero leaves the byte-stall watchdog unarmed.
	lastActivity    atomic.Int64
	hasByteProgress bool
}

func newPullProgress(out *lineWriter) *pullProgress {
	return &pullProgress{out: out, layers: map[string]jsonstream.Message{}, completed: map[string]bool{}, downloaded: map[string]int64{}, totals: map[string]int64{}, now: time.Now}
}
func (p *pullProgress) update(msg jsonstream.Message) bool {
	// Docker uses the image reference as the ID of this metadata-stage message,
	// not a layer digest. Its manifest/config fetches do not expose byte progress.
	if strings.HasPrefix(msg.Status, "Pulling from ") {
		advanced := p.status != msg.Status
		p.status = msg.Status
		if advanced || p.last.IsZero() {
			p.report()
		}
		return advanced
	}
	if msg.ID == "" {
		return false
	}
	// Bound memory even if a broken daemon emits endlessly changing layer IDs.
	if _, ok := p.layers[msg.ID]; !ok && len(p.layers) >= 128 {
		return false
	}
	previous, known := p.layers[msg.ID]
	advanced := !known || previous.Status != msg.Status || (msg.Progress != nil && (previous.Progress == nil || msg.Progress.Current > previous.Progress.Current))
	if msg.Status == "Downloading" && msg.Progress != nil && (msg.Progress.Units == "" || msg.Progress.Units == "bytes") {
		p.downloaded[msg.ID] = max(p.downloaded[msg.ID], msg.Progress.Current)
		p.totals[msg.ID] = max(p.totals[msg.ID], msg.Progress.Total)
		if msg.Progress.Current > 0 {
			p.hasByteProgress = true
		}
	}
	if msg.Status == "Download complete" {
		p.downloaded[msg.ID] = max(p.downloaded[msg.ID], p.totals[msg.ID])
	}
	if msg.Progress == nil && previous.Status == msg.Status {
		msg.Progress = previous.Progress
	}
	p.layers[msg.ID] = msg
	if advanced && p.hasByteProgress {
		// Includes elapsed-second Extracting updates after download, so normal
		// processing is not confused with a transfer that stopped progressing.
		p.lastActivity.Store(p.now().UnixNano())
	}
	terminal := msg.Status == "Pull complete" || msg.Status == "Already exists"
	if terminal {
		p.completed[msg.ID] = true
	}
	phaseChanged := previous.Status != "" && previous.Status != msg.Status
	if p.last.IsZero() || (!known && len(p.layers) == 1) || p.now().Sub(p.last) >= 5*time.Second || phaseChanged || (terminal && previous.Status != msg.Status) {
		p.report()
	}
	return advanced
}
func (p *pullProgress) report() {
	ids := make([]string, 0, len(p.layers))
	for id := range p.layers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var parts []string
	var current, total int64
	for _, id := range ids {
		msg := p.layers[id]
		current += p.downloaded[id]
		total += p.totals[id]
		if len(parts) >= 8 {
			continue
		}
		text := string(p.out.redact.Redact([]byte(printableProgress(id))))
		if len(text) > 12 {
			text = text[:12]
		}
		text += " " + boundedPrintableProgress(string(p.out.redact.Redact([]byte(printableProgress(msg.Status)))))
		if progress := msg.Progress; progress != nil && !progress.HideCounts {
			switch progress.Units {
			case "", "bytes":
				if progress.Total > 0 {
					text += fmt.Sprintf(" %.1f/%.1f MiB", float64(progress.Current)/(1<<20), float64(progress.Total)/(1<<20))
				} else if progress.Current > 0 {
					text += fmt.Sprintf(" %.1f MiB (total size unknown)", float64(progress.Current)/(1<<20))
				}
			case "s":
				// Docker's containerd store reports elapsed seconds while unpacking.
				text += fmt.Sprintf(" %ds elapsed", progress.Current)
			default:
				units := boundedPrintableProgress(string(p.out.redact.Redact([]byte(printableProgress(progress.Units)))))
				text += fmt.Sprintf(" %d %s", progress.Current, units)
			}
		}
		parts = append(parts, text)
	}
	if len(ids) > 8 {
		parts = append(parts, fmt.Sprintf("%d more layers", len(ids)-8))
	}
	rate := float64(0)
	if delta := p.now().Sub(p.last).Seconds(); !p.last.IsZero() && delta > 0 {
		rate = float64(max(0, current-p.lastBytes)) / 1024 / delta
	}
	summary := "waiting for image layer information"
	if len(ids) > 0 {
		switch {
		case total > 0:
			summary = fmt.Sprintf("%.1f/%.1f MiB, %.1f KiB/s", float64(current)/(1<<20), float64(total)/(1<<20), rate)
		case current > 0:
			summary = fmt.Sprintf("%.1f MiB downloaded (total size unknown), %.1f KiB/s", float64(current)/(1<<20), rate)
		default:
			summary = "download size not reported"
		}
		summary += fmt.Sprintf(", %d/%d layers complete", len(p.completed), len(ids))
	} else if p.status != "" {
		parts = append(parts, boundedPrintableProgress(string(p.out.redact.Redact([]byte(printableProgress(p.status))))))
	}
	line := "buildkitd image: " + summary
	if len(parts) > 0 {
		line += "; " + strings.Join(parts, "; ")
	}
	if (len(parts) > 0 || p.status != "") && line != p.lastLine {
		p.out.Line(line)
		p.lastLine = line
	}
	p.last = p.now()
	p.lastBytes = current
}
