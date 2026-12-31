package docker

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/stops"
	"github.com/evumi/berth/internal/agentpb"
)

// Events forwards lifecycle events of managed containers until ctx ends or the event stream
// fails (the caller reconnects). It first reports the containers that exited unseen, with
// ContainerEvent.missed: the engine restarts Berth's containers neither after its own restart nor
// after its crash. Exits a shutdown of the engine causes are not forwarded (stops.Forward); the
// next call reports them.
func (r *Runtime) Events(ctx context.Context, emit func(*agentpb.ContainerEvent)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // ends the stream when the report fails
	res, opened := stops.Subscribe(ctx, r.cli, r.engine.EngineKind(), client.Filters{}.Add("label", LabelInstance))
	select {
	case err := <-res.Err: // not subscribed: the next call reports what was missed
		return fmt.Errorf("docker events: %w", err)
	default:
	}
	if err := r.reportMissed(ctx, opened, emit); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("docker events: %w", err)
	}
	err := stops.Forward(ctx, res, r.engineProbe, func(m events.Message) { r.forwardEvent(ctx, m, emit) })
	if err != nil {
		return fmt.Errorf("docker events: %w", err)
	}
	return nil
}

func (r *Runtime) forwardEvent(ctx context.Context, m events.Message, emit func(*agentpb.ContainerEvent)) {
	ev := toEvent(m)
	if ev == nil {
		return
	}
	switch ev.Action {
	case string(events.ActionStart):
		r.stops.Started(ev.ContainerId)
		ev.BackendAddr, ev.ExtraBackendAddrs = r.currentBackend(ctx, ev.ContainerId)
		r.invalidateCgroupMeta(ev.ContainerId)
	case string(events.ActionDie):
		r.stops.Exited(ev.ContainerId, stops.EventTime(m))
		r.invalidateCgroupMeta(ev.ContainerId)
	case string(events.ActionStop):
		r.stops.Stopped(ev.ContainerId, stops.EventTime(m))
		r.invalidateCgroupMeta(ev.ContainerId)
	case string(events.ActionOOM):
		r.invalidateCgroupMeta(ev.ContainerId)
	}
	emit(ev)
	if stop := r.userStop(ctx, ev); stop != nil {
		r.stops.Stopped(ev.ContainerId, stops.EventTime(m))
		emit(stop)
	}
}

// reportMissed emits a die for every exited container whose exit was not forwarded, and on Podman
// a stop for one that a user stopped meanwhile. Exits from opened on come with the stream. A container an operator stopped is left out: its
// stop was forwarded, and Hello carries it.
func (r *Runtime) reportMissed(ctx context.Context, opened time.Time, emit func(*agentpb.ContainerEvent)) error {
	ctx, cancel := context.WithTimeout(ctx, missedTimeout)
	defer cancel()
	res, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: managedFilter()})
	if err != nil {
		return fmt.Errorf("list containers: %w", err)
	}
	known := make(map[string]bool, len(res.Items))
	for _, c := range res.Items {
		known[c.ID] = true
	}
	r.stops.Keep(func(id string) bool { return known[id] })
	for _, c := range res.Items {
		if c.State != container.StateExited {
			continue
		}
		ins, found, err := r.inspectManaged(ctx, c.ID)
		if err != nil {
			return err
		}
		if !found || ins.State == nil || ins.State.Status != container.StateExited {
			continue
		}
		finished := stops.ParseTime(ins.State.FinishedAt)
		if stops.OnStream(opened, finished) {
			continue // whether it is an operator's stop is not known yet
		}
		if r.stops.Held(c.ID, stops.ParseTime(ins.State.StartedAt)) || r.stops.Reported(c.ID, finished) {
			continue
		}
		ev := &agentpb.ContainerEvent{
			InstanceId: ins.Config.Labels[LabelInstance], ContainerId: c.ID, Action: string(events.ActionDie),
			ExitCode: int32(ins.State.ExitCode), AtUnix: finished.Unix(), Missed: true,
		}
		if !r.stops.IsOwn(c.ID) {
			if stop := r.userStop(ctx, ev); stop != nil {
				r.stops.Hold(c.ID, finished)
				ev = stop
			}
		}
		emit(ev)
	}
	return nil
}

// missedTimeout bounds reportMissed: the event stream is not read meanwhile.
const missedTimeout = 30 * time.Second

// stoppedOutside reports whether an operator stopped a listed container and it did not run since.
func (r *Runtime) stoppedOutside(ctx context.Context, c container.Summary) bool {
	if c.State != container.StateExited || !r.stops.Marked(c.ID) {
		return false
	}
	ins, found, err := r.inspectManaged(ctx, c.ID)
	return err == nil && found && ins.State != nil && r.stops.Held(c.ID, stops.ParseTime(ins.State.StartedAt))
}

// currentBackend is the backend address of a container that just started, and those of its
// extra ports, "" when it has none or it cannot be read. Docker binds a port it picked anew on each start; the binding can
// lag the start event by a moment (as in RunContainer), so a container with ports is read
// again for up to a second.
func (r *Runtime) currentBackend(ctx context.Context, id string) (string, map[int32]string) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var addr string // the backend address seen while extra ports were still unbound
	deadline := time.Now().Add(time.Second)
	wait := 10 * time.Millisecond
	for {
		ins, found, err := r.inspectManaged(ctx, id)
		if err != nil || !found || ins.Config == nil || len(ins.Config.ExposedPorts) == 0 {
			return addr, nil
		}
		if a := anyBackendAddr(ins, r.backendIP); a != "" {
			addr = a
			x := inspectedExtraAddrs(ins, r.backendIP)
			if len(x) > 0 || len(extraPortSet(ins.Config.Labels)) == 0 {
				return a, x
			}
		}
		if time.Now().After(deadline) {
			return addr, nil
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return addr, nil
		case <-t.C:
		}
		wait = min(wait*2, 100*time.Millisecond)
	}
}

// userStop is the stop event Docker sends after `docker stop` and Podman's compat event stream
// leaves out: without it a `podman stop` reads as a crash and the panel starts the container
// again. Podman records the stop on the container; a reboot's stop is not a user's.
func (r *Runtime) userStop(ctx context.Context, ev *agentpb.ContainerEvent) *agentpb.ContainerEvent {
	if r.libpod == nil || ev.Action != string(events.ActionDie) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, err := r.libpod.Inspect(ctx, ev.ContainerId)
	if err != nil || !c.State.StoppedByUser {
		return nil
	}
	stop := proto.Clone(ev).(*agentpb.ContainerEvent)
	stop.Action = string(events.ActionStop)
	return stop
}

func toEvent(m events.Message) *agentpb.ContainerEvent {
	action := string(m.Action)
	switch {
	case strings.HasPrefix(action, string(events.ActionHealthStatus)):
		action = string(events.ActionHealthStatus)
	case action == string(events.ActionDie), action == string(events.ActionOOM),
		action == string(events.ActionStart), action == string(events.ActionStop):
	default:
		return nil
	}
	inst := m.Actor.Attributes[LabelInstance]
	if inst == "" {
		return nil
	}
	code, _ := strconv.Atoi(m.Actor.Attributes["exitCode"])
	at := m.Time
	if at == 0 {
		at = time.Now().Unix()
	}
	return &agentpb.ContainerEvent{
		InstanceId:  inst,
		ContainerId: m.Actor.ID,
		Action:      action,
		ExitCode:    int32(code),
		AtUnix:      at,
	}
}

type cpuSample struct {
	total uint64
	at    time.Time
}

// Stats takes one sample of every running managed container. CPU is computed from the delta to
// the previous call's sample (zero on the first), so no call waits the daemon's 1 s pre-sample.
func (r *Runtime) Stats(ctx context.Context) ([]*agentpb.ContainerStats, error) {
	list, err := r.cli.ContainerList(ctx, client.ContainerListOptions{Filters: managedFilter()})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	out := make([]*agentpb.ContainerStats, len(list.Items))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, c := range list.Items {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			out[i] = r.oneStat(ctx, c.ID, c.Labels[LabelInstance])
		})
	}
	wg.Wait()

	live := map[string]bool{}
	res := out[:0]
	for i, s := range out {
		live[list.Items[i].ID] = true
		if s != nil {
			res = append(res, s)
		}
	}
	r.statsMu.Lock()
	for id := range r.prev {
		if !live[id] {
			delete(r.prev, id)
		}
	}
	r.statsMu.Unlock()
	r.pruneLogRedactors(live)
	return res, nil
}

func (r *Runtime) oneStat(ctx context.Context, id, instance string) *agentpb.ContainerStats {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if sample, ok := r.readCgroupStatsFast(ctx, id); ok {
		cur := cpuSample{total: sample.cpuNS, at: sample.at}
		r.statsMu.Lock()
		prev, havePrev := r.prev[id]
		r.prev[id] = cur
		r.statsMu.Unlock()
		return &agentpb.ContainerStats{
			InstanceId: instance,
			CpuMilli:   cpuMilli(prev, cur, havePrev),
			MemoryMb:   int32(sample.memBytes >> 20),
			NetRxBytes: sample.netRx,
			NetTxBytes: sample.netTx,
		}
	}
	res, err := r.cli.ContainerStats(ctx, id, client.ContainerStatsOptions{})
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	s, err := decodeSlimStats(res.Body)
	if err != nil {
		return nil
	}
	out := &agentpb.ContainerStats{InstanceId: instance}

	at := s.Read
	if at.IsZero() {
		at = time.Now()
	}
	cur := cpuSample{total: s.CPUStats.CPUUsage.TotalUsage, at: at}
	r.statsMu.Lock()
	prev, ok := r.prev[id]
	r.prev[id] = cur
	r.statsMu.Unlock()
	out.CpuMilli = cpuMilli(prev, cur, ok)

	out.MemoryMb = int32(slimUsedMemory(s.MemoryStats.Usage, s.MemoryStats.Stats.InactiveFile, s.MemoryStats.Stats.TotalInactiveFile) >> 20)
	for _, n := range s.Networks {
		out.NetRxBytes += int64(n.RxBytes)
		out.NetTxBytes += int64(n.TxBytes)
	}
	return out
}

// usedMemory matches `docker stats`: page cache that can be reclaimed is not "used".
func usedMemory(s *container.StatsResponse) uint64 {
	mem := s.MemoryStats.Usage
	if v, ok := s.MemoryStats.Stats["inactive_file"]; ok && v < mem {
		mem -= v
	} else if v, ok := s.MemoryStats.Stats["total_inactive_file"]; ok && v < mem {
		mem -= v
	}
	return mem
}

func cpuMilli(prev, cur cpuSample, havePrev bool) int32 {
	if !havePrev || !cur.at.After(prev.at) || cur.total < prev.total {
		return 0
	}
	wall := cur.at.Sub(prev.at).Nanoseconds()
	return int32(float64(cur.total-prev.total) / float64(wall) * 1000)
}
