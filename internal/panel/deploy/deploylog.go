package deploy

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const (
	buildLogFlushBytes    = 32 << 10
	buildLogFlushInterval = 100 * time.Millisecond
)

// The deployment log is the build_logs row of a deployment: for git sources the build output,
// then for every source the run phase (image pull, container start, the container's start-up
// output until its health check, the route switch). Lines the panel writes itself are plain
// text; sections start with "==> ". Agent lines arrive as LogChunks of the command's request id
// (kind BUILD for Build, DEPLOY for PullImage{progress} and CheckHealth{stream_output}); an
// older agent sends no DEPLOY chunks and the log has only the panel's lines.

// logSection starts a section of the deployment log.
func (r *run) logSection(ctx context.Context, title string) {
	r.appendLog(ctx, []byte("==> "+title+"\n"))
}

// logf writes one panel line to the deployment log.
func (r *run) logf(ctx context.Context, format string, args ...any) {
	r.appendLog(ctx, []byte(fmt.Sprintf(format, args...)+"\n"))
}

// appendLog redacts data and coalesces rapid small chunks before persisting to build_logs
// and publishing to live streams, avoiding per-chunk write transactions while preserving
// the persisted-before-published SSE replay invariant.
func (r *run) appendLog(ctx context.Context, data []byte) {
	if len(data) == 0 {
		return
	}
	data = r.red.Bytes(data)

	r.logMu.Lock()
	r.logBuf = append(r.logBuf, data...)
	flushNow := len(r.logBuf) >= buildLogFlushBytes
	if flushNow {
		if r.logTimer != nil {
			r.logTimer.Stop()
			r.logTimer = nil
		}
	} else if r.logTimer == nil {
		r.logTimer = time.AfterFunc(buildLogFlushInterval, func() {
			r.flushLog(context.Background())
		})
	}
	r.logMu.Unlock()

	if flushNow {
		r.flushLog(ctx)
	}
}

// flushLog persists any buffered deployment log bytes in arrival order, then publishes them
// to live streams so subscribers never observe chunks before they are durable in build_logs.
func (r *run) flushLog(ctx context.Context) {
	r.logFlushMu.Lock()
	defer r.logFlushMu.Unlock()

	r.logMu.Lock()
	if r.logTimer != nil {
		r.logTimer.Stop()
		r.logTimer = nil
	}
	if len(r.logBuf) == 0 {
		r.logMu.Unlock()
		return
	}
	batch := r.logBuf
	r.logBuf = nil
	r.logMu.Unlock()

	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := r.os.AppendBuildLog(sctx, r.dep.ID, batch); err != nil {
		r.o.log.Warn("append deployment log", "deployment", r.dep.ID, "err", err)
	}
	r.o.hub.publish(r.dep.OrgID, r.dep.ID, core.DeployUpdate{BuildLog: batch})
}

// logStatus writes the deployment log line for a status change, before the status is published
// (a terminal status closes live streams).
func (r *run) logStatus(ctx context.Context, next core.DeployStatus, msg string) {
	static := r.svc != nil && r.svc.Kind == core.ServiceKindStatic
	if static {
		msg = r.now().UTC().Format(time.RFC3339) + " " + msg
	}
	switch next {
	case core.DeployBuilding:
		r.logSection(ctx, "Build")
		r.logf(ctx, "%s", msg)
	case core.DeployStarting:
		r.logSection(ctx, "Deploy")
		r.logf(ctx, "%s", msg)
	case core.DeployStaging:
		r.logSection(ctx, "Staging")
		r.logf(ctx, "%s", msg)
	case core.DeploySwitching:
		if static {
			r.logSection(ctx, "Switching")
		}
		r.logf(ctx, "%s", msg)
	case core.DeployHealthy:
		r.logf(ctx, "%s", msg)
	case core.DeployLive:
		r.logSection(ctx, "Live")
		r.logf(ctx, "%s", msg)
	case core.DeployFailed:
		r.logSection(ctx, "Failed")
		r.logf(ctx, "%s", msg)
	case core.DeployCancelled:
		r.logSection(ctx, "Cancelled")
		r.logf(ctx, "%s", msg)
	default:
		return
	}
	r.flushLog(ctx)
}

// callLogged sends cmd like o.call and copies the DEPLOY log chunks of its request id into the
// deployment log, each line prefixed with prefix. Agents send those chunks before the result
// on the same stream, so whatever arrived is buffered once the call returns and is drained
// without waiting; an older agent sends none.
func (r *run) callLogged(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage, prefix string) (*agentpb.CommandResult, error) {
	cmd.RequestId = newID("req_")
	logs, unsub := r.o.agents.Subscribe(cmd.RequestId)
	defer unsub()
	stop, done := make(chan struct{}), make(chan struct{})
	go r.forwardDeployLog(ctx, logs, prefix, stop, done)
	res, err := r.o.call(ctx, nodeID, cmd)
	close(stop)
	<-done
	return res, err
}

func (r *run) forwardDeployLog(ctx context.Context, logs <-chan *agentpb.LogChunk, prefix string, stop <-chan struct{}, done chan<- struct{}) {
	lp := &linePrefixer{prefix: []byte(prefix), atStart: true}
	defer func() {
		if !lp.atStart { // a cut-off last line still ends the line
			r.appendLog(ctx, []byte("\n"))
		}
		r.flushLog(ctx)
		close(done)
	}()
	write := func(c *agentpb.LogChunk) bool {
		if len(c.GetData()) > 0 {
			r.appendLog(ctx, lp.apply(c.GetData()))
		}
		return !c.GetEof()
	}
	for {
		select {
		case c, ok := <-logs:
			if !ok || !write(c) {
				return
			}
		case <-stop:
			for {
				select {
				case c, ok := <-logs:
					if !ok || !write(c) {
						return
					}
				default:
					return
				}
			}
		}
	}
}

// linePrefixer puts prefix in front of every line, across chunks.
type linePrefixer struct {
	prefix  []byte
	atStart bool
}

func (p *linePrefixer) apply(b []byte) []byte {
	if len(p.prefix) == 0 {
		p.atStart = b[len(b)-1] == '\n'
		return b
	}
	var out bytes.Buffer
	for len(b) > 0 {
		if p.atStart {
			out.Write(p.prefix)
		}
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			out.Write(b)
			p.atStart = false
			break
		}
		out.Write(b[:i+1])
		b = b[i+1:]
		p.atStart = true
	}
	return out.Bytes()
}

// shortInstance is how the web shows instance ids (shortId): the 8 characters after "ins_".
func shortInstance(id string) string {
	if i := strings.IndexByte(id, '_'); i >= 0 {
		id = id[i+1:]
	}
	if len(id) > 8 {
		id = id[:8]
	}
	return id
}

func shortContainer(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func since(start time.Time) string {
	return time.Since(start).Round(100 * time.Millisecond).String()
}

// probeName says how an instance is health checked, for the deployment log.
func probeName(probe, path string) string {
	switch {
	case probe != "":
		return probe + " probe"
	case path != "":
		return "HTTP " + path
	}
	return "TCP"
}
