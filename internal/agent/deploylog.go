package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/health"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
)

// Deployment log limits: the start-up output of one health check is capped so a chatty app
// cannot flood the stored log (1 MB per deployment), but the last lines before a failure are
// always kept, since they usually say why it crashed.
const (
	startupMaxLines = 500
	startupMaxBytes = 256 << 10
	startupTail     = 50
	startupLineMax  = 4 << 10 // longer lines are cut
	pullEvery       = time.Second
	// After a pass, output already written by the container is still in flight for a moment.
	startupHealthyGrace = 100 * time.Millisecond
	// After a failure the container usually exited; its log stream ends on its own.
	startupFailedGrace = 2 * time.Second
)

// deployLine sends one deployment log line (kind DEPLOY) for request id.
func (d *dispatcher) deployLine(ctx context.Context, id string, stderr bool, line []byte) {
	d.send(ctx, &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Log{Log: &agentpb.LogChunk{
		StreamId: id, Kind: agentpb.LogKind_LOG_KIND_DEPLOY, AtUnixNano: time.Now().UnixNano(),
		Stderr: stderr, Data: line,
	}}})
}

func (d *dispatcher) deployEOF(ctx context.Context, id string) {
	d.send(ctx, &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Log{Log: &agentpb.LogChunk{
		StreamId: id, Kind: agentpb.LogKind_LOG_KIND_DEPLOY, AtUnixNano: time.Now().UnixNano(), Eof: true,
	}}})
}

// pullWithProgress pulls like PullImage and reports aggregated progress lines.
func (d *dispatcher) pullWithProgress(ctx context.Context, id string, req *agentpb.PullImage, red *redact.Redactor) error {
	agg := newPullAggregator(time.Now, func(s string) {
		d.deployLine(ctx, id, false, red.Redact([]byte(s+"\n")))
	})
	pctx := docker.WithPullOrg(ctx, req.GetOrgId(), req.GetProjectId())
	err := d.rt.PullImage(docker.WithPullProgress(pctx, agg.observe), req.GetImage(), req.GetAuth())
	agg.finish(err == nil)
	d.deployEOF(ctx, id)
	return err
}

// pullAggregator turns Docker's per-layer pull messages into a few summary lines: at most one
// progress line per pullEvery, then a summary, plus Docker's own Digest and Status lines.
type pullAggregator struct {
	now    func() time.Time
	emit   func(string)
	start  time.Time
	last   time.Time
	dirty  bool
	layers map[string]*pullLayer
	order  []string
}

type pullLayer struct {
	present bool // "Already exists"
	done    bool // "Pull complete"
	dl      int64
	total   int64
}

func newPullAggregator(now func() time.Time, emit func(string)) *pullAggregator {
	t := now()
	return &pullAggregator{now: now, emit: emit, start: t, last: t, layers: map[string]*pullLayer{}}
}

func (a *pullAggregator) layer(id string) *pullLayer {
	l := a.layers[id]
	if l == nil {
		l = &pullLayer{}
		a.layers[id] = l
		a.order = append(a.order, id)
	}
	return l
}

func (a *pullAggregator) observe(ev docker.PullEvent) {
	st := oneLine(ev.Status)
	switch {
	case ev.ID == "":
		if strings.HasPrefix(st, "Digest:") || strings.HasPrefix(st, "Status:") {
			a.flush(false)
			a.emit("  " + st)
		}
		return
	case strings.HasPrefix(st, "Pulling from"):
		return // the image itself, not a layer
	}
	l := a.layer(ev.ID)
	switch {
	case st == "Already exists":
		l.present, l.done = true, true
	case st == "Downloading":
		l.dl = ev.Current
		if ev.Total > l.total {
			l.total = ev.Total
		}
	case st == "Download complete" || st == "Verifying Checksum" || st == "Extracting":
		if l.total > 0 {
			l.dl = l.total
		}
	case st == "Pull complete":
		l.done = true
		if l.total > 0 {
			l.dl = l.total
		}
	}
	a.dirty = true
	if t := a.now(); t.Sub(a.last) >= pullEvery {
		a.flush(true)
	}
}

func (a *pullAggregator) counts() (n, done, present int, dl, total int64) {
	for _, id := range a.order {
		l := a.layers[id]
		n++
		if l.done {
			done++
		}
		if l.present {
			present++
			continue
		}
		dl += l.dl
		total += l.total
	}
	return
}

// flush writes a progress line if anything changed since the last one.
func (a *pullAggregator) flush(timed bool) {
	if !a.dirty || (!timed && a.now().Sub(a.start) < pullEvery) {
		return
	}
	a.dirty, a.last = false, a.now()
	n, done, _, dl, total := a.counts()
	if n == 0 {
		return
	}
	line := fmt.Sprintf("  %d/%d layers complete", done, n)
	if total > 0 {
		line += fmt.Sprintf(", %s of %s downloaded", fmtBytes(dl), fmtBytes(total))
	}
	a.emit(line)
}

func (a *pullAggregator) finish(pulled bool) {
	n, done, present, dl, _ := a.counts()
	switch {
	case !pulled:
		if n > 0 {
			a.emit(fmt.Sprintf("  Stopped: %d/%d layers complete, %s downloaded", done, n, fmtBytes(dl)))
		}
	case n == 0:
		// image already present: Docker sent only Digest/Status
	default:
		line := fmt.Sprintf("  %d layers", n)
		if present > 0 {
			line += fmt.Sprintf(" (%d already present)", present)
		}
		if dl > 0 { // Docker reports no sizes for some layers (small ones, containerd store)
			line += ", " + fmtBytes(dl) + " downloaded"
		}
		a.emit(line)
	}
}

func fmtBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func oneLine(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// checkHealthWithOutput runs the start-up health check and streams the container's output (from
// its start until the result) as deployment log lines. Lines come from Runtime.Logs, so they are
// redacted like StreamLogs, and again with CheckHealth.redact and the container's split secrets
// (keeping CheckHealth.redact and file secrets strict without re-applying strict substring
// redaction over whole-token-only env values).
func (d *dispatcher) checkHealthWithOutput(ctx context.Context, id string, req *agentpb.CheckHealth) *agentpb.HealthResult {
	// Rule 5: the values the panel names plus the container's own secrets (what StreamLogs
	// redacts with), in case the Runtime's log reader is not the one that already did.
	strict := append([]string(nil), req.GetRedact()...)
	var tokenOnly []string
	var drt *docker.Runtime
	switch rt := d.rt.(type) {
	case *docker.Runtime:
		drt = rt
	case *meshRuntime:
		drt = rt.rt()
	}
	if drt != nil {
		if s, t, err := drt.ContainerLogSecrets(ctx, req.GetContainerId()); err == nil {
			strict = append(strict, s...)
			tokenOnly = append(tokenOnly, t...)
		}
	} else if cs, ok := d.rt.(health.ContainerSecrets); ok {
		if v, err := cs.ContainerSecrets(ctx, req.GetContainerId()); err == nil {
			strict = append(strict, v...)
		}
	}
	red := redact.NewSplit(strict, tokenOnly)
	out := newStartupOutput(startupMaxLines, startupMaxBytes, startupTail, func(stderr bool, line []byte) {
		d.deployLine(ctx, id, stderr, line)
	})
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	restarted := make(chan struct{}, health.MaxCleanExitRestarts)
	checkDone := make(chan struct{})
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		// since=1 means "from the start", with every line of a fresh container.
		since := int64(1)
		var prevLastAt time.Time
		restarts := 0
		for {
			lastAt := prevLastAt
			err := d.rt.Logs(lctx, &agentpb.StreamLogs{ContainerId: req.GetContainerId(), Follow: true, SinceUnix: since, Redact: req.GetRedact()}, func(l docker.LogLine) {
				if !prevLastAt.IsZero() && !l.At.IsZero() && !l.At.After(prevLastAt) {
					return
				}
				if l.At.After(lastAt) {
					lastAt = l.At
				}
				out.line(l.Stderr, red.Redact(l.Data))
			})
			if err != nil && lctx.Err() == nil {
				d.log.Debug("start-up output", "container", req.GetContainerId(), "err", err)
			}
			if lctx.Err() != nil || restarts >= health.MaxCleanExitRestarts {
				return
			}
			select {
			case <-restarted:
				restarts++
				prevLastAt = lastAt
				if !lastAt.IsZero() {
					since = lastAt.Unix()
				}
				continue
			default:
			}
			select {
			case <-restarted:
				restarts++
				prevLastAt = lastAt
				if !lastAt.IsZero() {
					since = lastAt.Unix()
				}
			case <-checkDone:
				return
			case <-lctx.Done():
				return
			}
		}
	}()
	// A restart of an exited container is part of the start-up output, in order with its lines,
	// and wakes the log reader to reconnect if follow ended when the container exited.
	hctx := health.WithNotice(ctx, func(msg string) {
		d.deployLine(ctx, id, false, []byte("[berth] "+msg+"\n"))
		select {
		case restarted <- struct{}{}:
		default:
		}
	})
	h := d.health.Check(hctx, req)
	close(checkDone)
	grace := startupHealthyGrace
	if !h.GetHealthy() {
		grace = startupFailedGrace
	}
	t := time.NewTimer(grace)
	select {
	case <-logDone:
	case <-t.C:
	}
	t.Stop()
	cancel()
	<-logDone
	out.finish(h.GetHealthy())
	d.deployEOF(ctx, id)
	return h
}

// startupOutput caps a container's start-up output: the first maxLines lines (or maxBytes) go
// out live; later lines only fill a ring of the last tail lines, which finish sends after a
// failure.
type startupOutput struct {
	mu       sync.Mutex
	maxLines int
	maxBytes int
	emit     func(stderr bool, line []byte)
	lines    int
	bytes    int
	omitted  int
	ring     []startupLine
	ringCap  int
	ringNext int
}

type startupLine struct {
	stderr bool
	data   []byte
}

func newStartupOutput(maxLines, maxBytes, tail int, emit func(bool, []byte)) *startupOutput {
	return &startupOutput{maxLines: maxLines, maxBytes: maxBytes, ringCap: tail, emit: emit}
}

func (s *startupOutput) line(stderr bool, data []byte) {
	if len(data) > startupLineMax {
		// already redacted: cutting cannot reveal anything
		data = append(append([]byte(nil), data[:startupLineMax]...), []byte("…\n")...)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.omitted == 0 && s.lines < s.maxLines && s.bytes+len(data) <= s.maxBytes {
		s.lines++
		s.bytes += len(data)
		s.emit(stderr, data)
		return
	}
	s.omitted++
	l := startupLine{stderr: stderr, data: append([]byte(nil), data...)}
	if len(s.ring) < s.ringCap {
		s.ring = append(s.ring, l)
		return
	}
	if s.ringCap > 0 {
		s.ring[s.ringNext] = l
		s.ringNext = (s.ringNext + 1) % s.ringCap
	}
}

func (s *startupOutput) finish(healthy bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.omitted == 0 {
		return
	}
	if healthy {
		s.emit(false, fmt.Appendf(nil, "… %d more lines not shown here; the service's Logs tab has the full output.\n", s.omitted))
		return
	}
	if skipped := s.omitted - len(s.ring); skipped > 0 {
		s.emit(false, fmt.Appendf(nil, "… %d lines omitted; the last %d lines before the failure:\n", skipped, len(s.ring)))
	}
	for i := range s.ring {
		l := s.ring[(s.ringNext+i)%len(s.ring)]
		s.emit(l.stderr, l.data)
	}
}
