package deploy

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// ServiceLogs implements core.LogSource: one StreamLogs per instance, merged into lines.
func (o *Orchestrator) ServiceLogs(ctx context.Context, orgID, serviceID, envID string, opts core.LogOptions) (<-chan core.LogLine, error) {
	os := o.store.Org(orgID)
	insts, err := os.ServiceInstances(ctx, serviceID, envID)
	if err != nil {
		return nil, err
	}
	var targets []core.Instance
	for _, i := range insts {
		if i.ContainerID == "" {
			continue
		}
		if opts.InstanceID != "" {
			if i.ID == opts.InstanceID {
				targets = append(targets, i)
			}
			continue
		}
		if i.State == core.InstanceHealthy {
			targets = append(targets, i)
		}
	}
	if opts.InstanceID != "" && len(targets) == 0 {
		return nil, fmt.Errorf("instance %s: %w", opts.InstanceID, core.ErrNotFound)
	}
	// The agent redacts with the values the container was started with; pass the current ones
	// too in case the agent restarted and lost them.
	_, redact, err := o.secrets.Resolve(ctx, os, envID, serviceID)
	if err != nil {
		return nil, fmt.Errorf("load variables for redaction: %w", err)
	}
	var since int64
	if !opts.Since.IsZero() {
		since = opts.Since.Unix()
	}
	out := make(chan core.LogLine, 256)
	var wg sync.WaitGroup
	for _, inst := range targets {
		wg.Add(1)
		go func(inst core.Instance) {
			defer wg.Done()
			o.streamInstance(ctx, inst, &agentpb.StreamLogs{
				InstanceId: inst.ID, ContainerId: inst.ContainerID, Follow: opts.Follow,
				Tail: int32(opts.Tail), SinceUnix: since, Redact: redact,
			}, out)
		}(inst)
	}
	go func() {
		wg.Wait()
		close(out)
	}()
	return out, nil
}

func (o *Orchestrator) streamInstance(ctx context.Context, inst core.Instance, req *agentpb.StreamLogs, out chan<- core.LogLine) {
	reqID := newID("req_")
	chunks, unsub := o.agents.Subscribe(reqID)
	defer unsub()
	sendDone := make(chan error, 1)
	go func() {
		_, err := o.call(ctx, inst.NodeID, &agentpb.PanelMessage{RequestId: reqID, Cmd: &agentpb.PanelMessage_Logs{Logs: req}})
		sendDone <- err
	}()
	defer func() {
		if ctx.Err() != nil {
			sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = o.agents.Send(sctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_StopStream{StopStream: &agentpb.StopStream{StreamId: reqID}}})
		}
	}()

	var bufs [2]bytes.Buffer // stdout, stderr
	emit := func(stderr bool, at time.Time, final bool) bool {
		b := &bufs[0]
		if stderr {
			b = &bufs[1]
		}
		for {
			data := b.Bytes()
			i := bytes.IndexByte(data, '\n')
			if i < 0 {
				if final && b.Len() > 0 {
					line := b.String()
					b.Reset()
					return send(ctx, out, core.LogLine{InstanceID: inst.ID, At: at, Stderr: stderr, Line: line})
				}
				return true
			}
			line := string(bytes.TrimSuffix(data[:i], []byte("\r")))
			b.Next(i + 1)
			if !send(ctx, out, core.LogLine{InstanceID: inst.ID, At: at, Stderr: stderr, Line: line}) {
				return false
			}
		}
	}
	flush := func() {
		now := o.cfg.Now()
		emit(false, now, true)
		emit(true, now, true)
	}
	var sendErr error
	sent := false
	var grace <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case err := <-sendDone:
			sent, sendErr = true, err
			if sendErr != nil {
				o.log.Warn("stream logs", "instance", inst.ID, "err", sendErr)
				flush()
				return
			}
			// A one-shot read is over when its command returns; take the chunks still on the
			// way. A follow stream may be acknowledged first and keeps going until EOF.
			if !req.Follow {
				grace = time.After(2 * time.Second)
			}
		case <-grace:
			flush()
			return
		case c := <-chunks:
			at := time.Unix(0, c.GetAtUnixNano())
			if c.GetAtUnixNano() == 0 {
				at = o.cfg.Now()
			}
			if len(c.GetData()) > 0 {
				if c.GetStderr() {
					bufs[1].Write(c.GetData())
				} else {
					bufs[0].Write(c.GetData())
				}
				if !emit(c.GetStderr(), at, false) {
					return
				}
			}
			if c.GetEof() {
				flush()
				if !sent {
					// Do not leave the command waiting on its result after the stream ended.
					select {
					case <-sendDone:
					case <-time.After(time.Second):
					}
				}
				return
			}
		}
	}
}

func send(ctx context.Context, out chan<- core.LogLine, l core.LogLine) bool {
	select {
	case out <- l:
		return true
	case <-ctx.Done():
		return false
	}
}
