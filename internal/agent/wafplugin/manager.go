// Package wafplugin supervises the optional, signed WAF executable. No engine code is linked here.
package wafplugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/selfupdate"
	"github.com/evumi/berth/internal/wafwire"
	"google.golang.org/protobuf/encoding/protojson"
)

const maxBinary = 64 << 20

type Config struct {
	DataDir, Version string
	HTTP             *http.Client
}
type Manager struct {
	cfg                                                       Config
	ctx                                                       context.Context
	cancel                                                    context.CancelFunc
	mu                                                        sync.Mutex
	configureMu                                               sync.Mutex
	desired                                                   *agentpb.SetWAFPlugin
	profiles                                                  []core.WAFProfile
	profilesGen                                               uint64 // changes with profiles; see start
	cmd                                                       *exec.Cmd
	wait                                                      chan error
	listener                                                  net.Listener
	client                                                    atomic.Pointer[wafwire.Client]
	status                                                    core.WAFPluginStatus
	events                                                    []core.WAFEvent
	eventBase                                                 int64 // sequence number of events[0]; see eventKey
	eventRoutes                                               map[eventKey]routeCount
	eventSeq                                                  map[eventKey]int64 // newest queued event of a key, by sequence number
	wake                                                      chan struct{}
	done                                                      chan struct{}
	inspections, timeouts, failures, dropped, blocked, logged atomic.Uint64
	canceled                                                  atomic.Uint64                       // inspections whose client left
	configuring                                               atomic.Int32                        // /configure calls under way
	configured                                                atomic.Int64                        // unix nanos of the end of the last one
	engine                                                    atomic.Pointer[core.WAFEngineStats] // nil when none runs or it does not tell
	merged                                                    atomic.Uint64                       // events folded into a queued one (eventKey)
	blocks                                                    blockWindow                         // blocks per hour for Status.Blocked24h
	runningCPU                                                atomic.Int32                        // CPU limit of the currently running process, 0 when not running
	runningMemoryMB                                           atomic.Int32                        // memory budget of the currently running process, 0 when not running
	active                                                    *agentpb.SetWAFPlugin               // command the currently running process was started with, nil when not running
	// saved is the stateMark of the last saved state (run loop only); drained counts the events
	// handed to the panel, so a save follows an emptied queue too.
	saved         uint64
	saveMu        sync.Mutex
	drained       atomic.Uint64
	forceRestart  bool // set by a caller (e.g. a rejected /configure) that wants a restart regardless of whether desired changed
	releaseMu     sync.RWMutex
	releaseClosed bool
	releaseCh     chan wafReleaseJob
	releaseWG     sync.WaitGroup
}

type wafReleaseJob struct {
	rel     wafwire.Release
	timeout time.Duration
	onDone  func()
}

const (
	wafReleaseQueueSize = 256
	wafReleaseWorkers   = 4
)

// wafPluginMaterialEqual reports whether two commands would start the identical plugin process:
// same enablement, binary version/checksum and resource limits. Incidental fields (currently
// just the download URL) are not material: a URL-only change does not need a running, healthy
// plugin restarted.
func wafPluginMaterialEqual(a, b *agentpb.SetWAFPlugin) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.GetEnabled() == b.GetEnabled() && a.GetVersion() == b.GetVersion() &&
		a.GetSha256() == b.GetSha256() && a.GetCpuLimit() == b.GetCpuLimit() &&
		a.GetMemoryLimitMb() == b.GetMemoryLimitMb()
}

// restartNeeded reports whether run() should stop the current process (if any) and let it be
// re-evaluated, clearing any pending force flag. It is deliberately conservative: a kick (Set
// re-sending an identical command after e.g. an agent reconnect, or Configure asking for a
// restart) must not tear down a healthy plugin that already matches what is desired.
func (m *Manager) restartNeeded() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	force := m.forceRestart
	m.forceRestart = false
	return force || !wafPluginMaterialEqual(m.desired, m.active)
}

// restartNow forces run() to stop and restart the plugin on its next wake, even if the desired
// command has not materially changed. Used when the process is reachable but misbehaving in a
// way a restart might fix (e.g. the plugin itself is unreachable over the local protocol) —
// never for a /configure rejection, which means the process is fine and the data was bad.
func (m *Manager) restartNow() {
	m.mu.Lock()
	m.forceRestart = true
	m.mu.Unlock()
	m.kick()
}

func New(ctx context.Context, c Config) *Manager {
	if c.HTTP == nil {
		c.HTTP = &http.Client{Timeout: 10 * time.Minute}
	}
	ctx, cancel := context.WithCancel(ctx)
	m := &Manager{cfg: c, ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), done: make(chan struct{}), status: core.WAFPluginStatus{State: "disabled"}, releaseCh: make(chan wafReleaseJob, wafReleaseQueueSize)}
	if b, err := os.ReadFile(filepath.Join(c.DataDir, "waf-plugin.json")); err == nil {
		var d agentpb.SetWAFPlugin
		if protojson.Unmarshal(b, &d) == nil && d.Enabled && d.Version == c.Version {
			m.desired = &d
		}
	}
	m.loadState()
	for range wafReleaseWorkers {
		m.releaseWG.Add(1)
		go m.releaseWorker()
	}
	go m.run()
	go m.watchEngine()
	m.kick()
	return m
}
func (m *Manager) releaseWorker() {
	defer m.releaseWG.Done()
	for job := range m.releaseCh {
		if c := m.client.Load(); c != nil {
			timeout := job.timeout
			if timeout <= 0 {
				timeout = 500 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			_ = c.Call(ctx, "/release", job.rel, &struct{}{})
			cancel()
		}
		if job.onDone != nil {
			job.onDone()
		}
	}
}
func (m *Manager) Close() {
	m.cancel()
	<-m.done
	m.releaseMu.Lock()
	if !m.releaseClosed && m.releaseCh != nil {
		m.releaseClosed = true
		close(m.releaseCh)
	}
	m.releaseMu.Unlock()
	m.releaseWG.Wait()
}

// stateFile keeps, across agent restarts, what only this process knew: the events the panel
// has not collected yet and the counters behind the Edge overview (blocks in the last 24
// hours among them). An agent restarts at every upgrade; without the file each one dropped the
// pending events and showed the node as if it had blocked nothing.
const stateFile = "waf-state.json"

type savedState struct {
	Events      []core.WAFEvent `json:"events"`
	Inspections uint64          `json:"inspections"`
	Timeouts    uint64          `json:"timeouts"`
	Failures    uint64          `json:"failures"`
	Dropped     uint64          `json:"dropped"`
	Blocked     uint64          `json:"blocked"`
	Logged      uint64          `json:"logged"`
	BlockHours  [25]int64       `json:"block_hours"`
	BlockCounts [25]uint64      `json:"block_counts"`
}

func (m *Manager) loadState() {
	b, err := os.ReadFile(filepath.Join(m.cfg.DataDir, stateFile))
	if err != nil {
		return
	}
	var s savedState
	if json.Unmarshal(b, &s) != nil {
		return // a damaged file starts from zero; it never keeps the WAF from starting
	}
	if len(s.Events) > maxQueuedEvents {
		s.Events = s.Events[:maxQueuedEvents]
	}
	m.events = s.Events
	m.inspections.Store(s.Inspections)
	m.timeouts.Store(s.Timeouts)
	m.failures.Store(s.Failures)
	m.dropped.Store(s.Dropped)
	m.blocked.Store(s.Blocked)
	m.logged.Store(s.Logged)
	m.blocks.mu.Lock()
	m.blocks.hours, m.blocks.counts = s.BlockHours, s.BlockCounts
	m.blocks.mu.Unlock()
	m.saved = m.stateMark()
}

// stateMark changes whenever something worth saving did.
func (m *Manager) stateMark() uint64 {
	m.mu.Lock()
	queued := uint64(len(m.events))
	m.mu.Unlock()
	return m.inspections.Load() + m.timeouts.Load() + m.failures.Load() + m.dropped.Load() + m.merged.Load() + m.blocked.Load()<<20 + m.logged.Load()<<10 + queued<<40 + m.drained.Load()<<50
}

// saveState writes the state when it changed since the last save (every few seconds while
// running, and when the manager stops). The events carry what the panel is about to store
// anyway (client address, rule ids); the file is 0600 in the agent's data directory.
func (m *Manager) saveState() {
	if m.cfg.DataDir == "" {
		return
	}
	mark := m.stateMark()
	if mark == m.saved {
		return
	}
	m.mu.Lock()
	s := savedState{Events: append([]core.WAFEvent{}, m.events...)}
	m.mu.Unlock()
	s.Inspections, s.Timeouts, s.Failures = m.inspections.Load(), m.timeouts.Load(), m.failures.Load()
	s.Dropped, s.Blocked, s.Logged = m.dropped.Load(), m.blocked.Load(), m.logged.Load()
	m.blocks.mu.Lock()
	s.BlockHours, s.BlockCounts = m.blocks.hours, m.blocks.counts
	m.blocks.mu.Unlock()
	b, err := json.Marshal(s)
	if err != nil {
		return
	}
	tmp, err := selfupdate.WriteFileSync(m.cfg.DataDir, ".waf-saved-*", bytes.NewReader(b), 0600, 8<<20, "")
	if err != nil {
		return
	}
	if err := os.Rename(tmp, filepath.Join(m.cfg.DataDir, stateFile)); err != nil {
		_ = os.Remove(tmp)
		return
	}
	m.saved = mark
}
func (m *Manager) kick() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}
func (m *Manager) Set(ctx context.Context, d *agentpb.SetWAFPlugin) error {
	if d == nil {
		return errors.New("missing WAF plugin command")
	}
	if d.Enabled {
		if runtime.GOOS != "linux" || os.Geteuid() != 0 {
			return errors.New("WAF isolation requires a Linux root agent")
		}
		if !selfupdate.IsRelease(d.Version) || d.Version != m.cfg.Version {
			return errors.New("WAF plugin version must match agent")
		}
		if !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(d.Sha256) || d.CpuLimit < 1 || d.CpuLimit > 64 || d.MemoryLimitMb < 64 || d.MemoryLimitMb > 4096 {
			return errors.New("invalid WAF plugin limits or checksum")
		}
		u, err := url.Parse(d.Url)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "https" && u.Scheme != "http" {
			return errors.New("invalid WAF plugin URL")
		}
	}
	b, err := protojson.Marshal(d)
	if err != nil {
		return err
	}
	path := filepath.Join(m.cfg.DataDir, "waf-plugin.json")
	tmp, err := selfupdate.WriteFileSync(m.cfg.DataDir, ".waf-state-*", bytes.NewReader(b), 0600, 1<<20, "")
	if err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	var copy agentpb.SetWAFPlugin
	_ = protojson.Unmarshal(b, &copy)
	m.mu.Lock()
	m.desired = &copy
	m.mu.Unlock()
	m.kick()
	return nil
}

// Profiles are bounded and replaced atomically before the corresponding edge table is published.
func (m *Manager) Configure(ctx context.Context, ps []core.WAFProfile) error {
	m.configureMu.Lock()
	defer m.configureMu.Unlock()
	if len(ps) > wafwire.MaxProfiles {
		return errors.New("too many WAF profiles")
	}
	// Custom rules are the edge's business; the engine's profiles carry none, so editing a rule
	// never makes the engine see a different profile.
	ps = slices.Clone(ps)
	for i := range ps {
		ps[i].Rules = nil
		if err := ps[i].Validate(); err != nil {
			return err
		}
	}
	m.mu.Lock()
	m.profiles = append([]core.WAFProfile(nil), ps...)
	m.profilesGen++
	c := m.client.Load()
	m.mu.Unlock()
	if c == nil {
		return nil
	} // The edge must keep fail-closed profiles even when no engine is running.
	var result wafwire.ConfigureResult
	cctx, cancel := context.WithCancel(ctx)
	go cancelUnresponsive(cctx, cancel, c, configureProbeEvery, configureProbeTimeout)
	m.configuring.Add(1)
	err := c.Call(cctx, "/configure", wafwire.Configure{Profiles: ps}, &result)
	m.configured.Store(time.Now().UnixNano())
	m.configuring.Add(-1)
	cancel()
	if err != nil {
		if _, ok := errors.AsType[*wafwire.StatusError](err); !ok {
			// The plugin did not answer at all: it may be dead or stuck, worth a restart
			// attempt. A StatusError means it answered and rejected the request — the process
			// is fine, the data was bad, and restarting would not fix that (see run()'s wake
			// handling): never kick for that case.
			m.restartNow()
		}
		m.mu.Lock()
		m.status.RejectedProfiles = nil
		m.mu.Unlock()
		return err
	}
	m.mu.Lock()
	m.status.RejectedProfiles = result.Failed
	m.mu.Unlock()
	if len(result.Failed) > 0 {
		return fmt.Errorf("%d of %d WAF profiles rejected: %s", len(result.Failed), len(ps), result.Failed[0].Reason)
	}
	return nil
}

// Variables so the tests need not wait.
var (
	configureProbeEvery   = time.Second
	configureProbeTimeout = 5 * time.Second
)

// cancelUnresponsive cancels a running /configure when the plugin stops answering at all. The
// edge publishes no routes until Configure returns. Compiling rules may take long, but the
// plugin answers /hello meanwhile; a stuck one does not, and must not hold the node's routes
// for the whole compile budget. It returns once ctx ends.
func cancelUnresponsive(ctx context.Context, cancel context.CancelFunc, c *wafwire.Client, every, timeout time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		pctx, done := context.WithTimeout(ctx, timeout)
		err := c.Call(pctx, "/hello", nil, nil)
		done()
		if _, answered := errors.AsType[*wafwire.StatusError](err); err != nil && !answered {
			cancel()
			return
		}
	}
}

// errRulesOnly is Inspect's answer on a node that was given no plugin. The edge treats it like
// any unavailable engine (the profile's failure policy decides), but it is not a failure of
// anything: the engine was never installed, and custom rules are judged by the edge itself.
var errRulesOnly error = rulesOnlyError{}

type rulesOnlyError struct{}

func (rulesOnlyError) Error() string      { return "WAF engine not installed (custom rules only)" }
func (rulesOnlyError) WAFOutcome() string { return core.WAFOutcomeNoEngine }

// Reloading reports whether the engine compiled rules at some time since began.
func (m *Manager) Reloading(began time.Time) bool {
	return m.configuring.Load() > 0 || m.configured.Load() >= began.UnixNano()
}

// countFailure files a call that brought no verdict under what it was: a client that left and a
// budget that ended are not the engine's failures.
func (m *Manager) countFailure(ctx context.Context, err error) {
	switch o := wafwire.Outcome(ctx, err); {
	case o == core.WAFOutcomeCanceled:
		m.canceled.Add(1)
	case core.WAFOutcomeTimeout(o):
		m.timeouts.Add(1)
	default:
		m.failures.Add(1)
	}
}

// statsEvery is how often the engine is asked about itself.
const statsEvery = 10 * time.Second

// watchEngine keeps the engine's account of itself. An engine of an older release has none (404).
func (m *Manager) watchEngine() {
	t := time.NewTicker(statsEvery)
	defer t.Stop()
	var last core.WAFEngineStats
	var of *wafwire.Client
	var at time.Time
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-t.C:
		}
		c := m.client.Load()
		if c == nil {
			m.engine.Store(nil)
			continue
		}
		ctx, cancel := context.WithTimeout(m.ctx, 2*time.Second)
		var s core.WAFEngineStats
		err := c.Call(ctx, "/stats", nil, &s)
		cancel()
		if err != nil {
			m.engine.Store(nil)
			continue
		}
		now := time.Now()
		if of == c && s.CPUSeconds >= last.CPUSeconds {
			s.CPUPercent = (s.CPUSeconds - last.CPUSeconds) / now.Sub(at).Seconds() * 100
		}
		last, of, at = s, c, now
		m.engine.Store(&s)
	}
}

// rulesOnly reports that the node has no engine and is not expected to: the panel never gave it
// a plugin (none bundled, no signed release) or turned it off. m.mu is held.
func (m *Manager) rulesOnly() bool { return m.desired == nil || !m.desired.Enabled }

func (m *Manager) Inspect(ctx context.Context, r wafwire.Request) (wafwire.Verdict, error) {
	c := m.client.Load()
	var v wafwire.Verdict
	if c == nil {
		m.mu.Lock()
		c = m.client.Load()
		rulesOnly := c == nil && m.rulesOnly()
		m.mu.Unlock()
		if rulesOnly {
			// Neither an inspection nor a failure: counting every request here made a healthy
			// rules-only node look as if its engine failed all of them.
			return v, errRulesOnly
		}
		if c == nil {
			m.inspections.Add(1)
			m.failures.Add(1)
			return v, errors.New("WAF plugin unavailable")
		}
	}
	m.inspections.Add(1)
	err := c.Call(ctx, "/inspect", r, &v)
	if err != nil {
		m.countFailure(ctx, err)
		return v, err
	}
	if v.Action != "allow" && v.Action != "log" && v.Action != "block" || len(v.Matches) > 32 {
		m.failures.Add(1)
		return wafwire.Verdict{}, errors.New("invalid WAF verdict")
	}
	if v.Action == "block" {
		m.blocked.Add(1)
		m.blocks.add(time.Now())
	}
	if v.Action == "log" {
		m.logged.Add(1)
	}
	return v, nil
}

// CountRuleHit adds a hit the edge judged itself (a custom rule) to the node's totals.
func (m *Manager) CountRuleHit(action string) {
	switch action {
	case "block":
		m.blocked.Add(1)
		m.blocks.add(time.Now())
	case "log":
		m.logged.Add(1)
	}
}

// CountKnownVerdict counts a request whose verdict the edge remembered.
func (m *Manager) CountKnownVerdict(action string) {
	m.inspections.Add(1)
	m.CountRuleHit(action)
}

// eventMergeWindow is how long a queued event keeps absorbing the same hit: a scanner sending
// hundreds of requests a second becomes one event per window with a count, instead of filling
// the node queue (maxQueuedEvents) and the organisation's retained events.
const eventMergeWindow = 10 * time.Second

// eventKey is what makes two events the same hit: the same rules, from the same client, to the
// same host, with the same outcome. Hits on the protocol alone are kept apart by route as well:
// they come from few routes of an application and say which (core.WAFKindProtocol), while a
// scanner's many paths stay one event.
type eventKey struct {
	org, env, service, host, client, action, rules string
	method, route, contentType                     string
}

func keyOf(e *core.WAFEvent) eventKey {
	var rules []byte
	for i, x := range e.Matches {
		if i > 0 {
			rules = append(rules, ',')
		}
		rules = strconv.AppendInt(rules, int64(x.RuleID), 10)
	}
	k := eventKey{org: e.OrgID, env: e.EnvironmentID, service: e.ServiceID, host: e.Host, client: e.ClientIP, action: e.Action, rules: string(rules)}
	if core.WAFEventKind(e.Matches) == core.WAFKindProtocol {
		k.method, k.route, k.contentType = e.Method, e.Route, e.ContentType
	}
	return k
}

// Event queues an event for the panel, folding it into the queued one of the same key when
// that one is at most eventMergeWindow older. Only events still waiting on the node are
// merged: the panel never sees an event change after it has been handed over. A merged event
// needs no queue room, so a burst is neither dropped nor counted as dropped.
func (m *Manager) Event(e core.WAFEvent) {
	k := keyOf(&e)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, queued := m.eventSeq[k]; !queued && k.route != "" && k.route != "*" && !m.roomForRoute(k, e.At) {
		// The client picks its paths and methods: beyond a few they are one event again.
		e.Method, e.Route, e.ContentType = "*", "*", "*"
		k = keyOf(&e)
	}
	if seq, ok := m.eventSeq[k]; ok {
		if i := seq - m.eventBase; i >= 0 && i < int64(len(m.events)) {
			q := &m.events[i]
			if d := e.At.Sub(q.At); d < eventMergeWindow && d > -eventMergeWindow {
				q.Count = max(q.Count, 1) + max(e.Count, 1)
				if q.Route != e.Route {
					q.Route = "*"
				}
				if q.ContentType != e.ContentType {
					q.ContentType = "*"
				}
				m.merged.Add(1)
				return
			}
		}
	}
	if len(m.events) >= maxQueuedEvents || len(m.events) >= maxQueuedEvents*3/4 && m.holdsMost(e.OrgID) {
		m.dropped.Add(1)
		return
	}
	if m.eventSeq == nil {
		m.eventSeq = map[eventKey]int64{}
	}
	m.eventSeq[k] = m.eventBase + int64(len(m.events))
	m.events = append(m.events, e)
}

// maxEventRoutes is how many routes of one client's protocol hits are told apart in a window.
const maxEventRoutes = 8

type routeCount struct {
	since time.Time
	n     int
}

// roomForRoute counts a new route of a client. The caller holds mu.
func (m *Manager) roomForRoute(k eventKey, at time.Time) bool {
	k.method, k.route, k.contentType = "", "", ""
	c, known := m.eventRoutes[k]
	if d := at.Sub(c.since); !known || d >= eventMergeWindow || d <= -eventMergeWindow {
		if len(m.eventRoutes) >= maxQueuedEvents {
			maps.DeleteFunc(m.eventRoutes, func(_ eventKey, c routeCount) bool { return at.Sub(c.since).Abs() >= eventMergeWindow })
			if len(m.eventRoutes) >= maxQueuedEvents {
				return false
			}
		}
		if m.eventRoutes == nil {
			m.eventRoutes = map[eventKey]routeCount{}
		}
		c = routeCount{since: at}
	}
	c.n++
	m.eventRoutes[k] = c
	return c.n <= maxEventRoutes
}

// holdsMost: the organization's events fill half of the queue, whose last quarter is for the
// others. The caller holds mu.
func (m *Manager) holdsMost(org string) bool {
	n := 0
	for i := range m.events {
		if m.events[i].OrgID == org {
			n++
		}
	}
	return n >= maxQueuedEvents/2
}

// maxQueuedEvents bounds the events waiting for the panel.
const maxQueuedEvents = 1000

// Requeue puts back events Events handed out but the agent could not send (the panel went
// away between the two): they are the oldest, so they go first. What no longer fits is
// counted as dropped.
func (m *Manager) Requeue(events []core.WAFEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	room := maxQueuedEvents - len(m.events)
	if len(events) > room {
		m.dropped.Add(uint64(len(events) - max(room, 0)))
		events = events[:max(room, 0)]
	}
	// The queued events move up by len(events); their sequence numbers stay valid by moving
	// the base down. The put-back events are not merge targets: they are the oldest.
	m.eventBase -= int64(len(events))
	m.events = append(append([]core.WAFEvent{}, events...), m.events...)
}

// eventDrainBatch bounds how many events Events drains per call (heartbeat). 700 keeps a
// worst-case marshaled batch (every bounded field at its maximum) under the panel's 1 MiB
// Receive cap with margin, while draining most of the 1000-event queue cap in one heartbeat
// instead of a tenth of it: under sustained attack, draining only 100 per heartbeat left most
// block events counted as Dropped even though they fit comfortably in the queue.
const eventDrainBatch = 700

func (m *Manager) Events() []core.WAFEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := min(len(m.events), eventDrainBatch)
	out := append([]core.WAFEvent(nil), m.events[:n]...)
	for i := range out {
		k := keyOf(&out[i])
		if m.eventSeq[k] == m.eventBase+int64(i) {
			delete(m.eventSeq, k)
		}
	}
	m.events = m.events[n:]
	m.eventBase += int64(n)
	m.drained.Add(uint64(n))
	return out
}
func (m *Manager) Status() core.WAFPluginStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.status
	// Profiles are only pushed while the platform WAF is on: a node holding some but no engine
	// enforces custom rules and nothing else.
	if s.State == "disabled" && len(m.profiles) > 0 {
		s.State = core.WAFStateRulesOnly
	}
	s.Inspections = m.inspections.Load()
	s.Timeouts = m.timeouts.Load()
	canceled := m.canceled.Load()
	s.Canceled, s.Engine = &canceled, m.engine.Load()
	s.Failures = m.failures.Load()
	s.Dropped = m.dropped.Load()
	s.Blocked = m.blocked.Load()
	s.Logged = m.logged.Load()
	last := m.blocks.last24h(time.Now())
	profiles := len(m.profiles)
	s.Blocked24h, s.Profiles = &last, &profiles
	return s
}

// blockWindow counts blocks per clock hour in a ring of 25 buckets, so last24h covers the
// 24 whole hours before the current one plus the current one. It is its own lock: blocks are
// counted on the request path, Status under the manager lock.
type blockWindow struct {
	mu     sync.Mutex
	hours  [25]int64 // unix hour the bucket holds, 0 = empty
	counts [25]uint64
}

func (w *blockWindow) add(now time.Time) {
	h := now.Unix() / 3600
	w.mu.Lock()
	defer w.mu.Unlock()
	i := int(h % int64(len(w.hours)))
	if w.hours[i] != h {
		w.hours[i], w.counts[i] = h, 0
	}
	w.counts[i]++
}

func (w *blockWindow) last24h(now time.Time) uint64 {
	h := now.Unix() / 3600
	w.mu.Lock()
	defer w.mu.Unlock()
	var n uint64
	for i := range w.hours {
		if w.hours[i] != 0 && w.hours[i] > h-25 && w.hours[i] <= h {
			n += w.counts[i]
		}
	}
	return n
}
func (m *Manager) statusError(s string) {
	m.mu.Lock()
	m.status.State = "failed"
	m.status.Error = s
	m.mu.Unlock()
}
func (m *Manager) run() {
	defer close(m.done)
	// Last, after the plugin stopped: what this process knew goes to the next one.
	defer func() {
		m.saveMu.Lock()
		m.saveState()
		m.saveMu.Unlock()
	}()
	defer m.stop()
	save := time.NewTicker(5 * time.Second)
	defer save.Stop()
	go func() {
		for {
			select {
			case <-m.ctx.Done():
				return
			case <-save.C:
				m.saveMu.Lock()
				m.saveState()
				m.saveMu.Unlock()
			}
		}
	}()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	// While the plugin is disabled the loop sleeps until Set kicks it (nil channel): there is
	// no process to watch, and the runtime directory is removed once, not every second.
	var ticks <-chan time.Time
	cleaned := false
	crashes := 0
	retry := time.Time{}
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-m.wake:
			// A kick does not by itself mean the running plugin (if any) needs to go: Set
			// re-sends the persisted command on every agent Hello, and a rejected /configure
			// call used to force a restart even though the process was perfectly healthy. Only
			// tear it down when what's desired actually differs from what's running, or a
			// caller explicitly asked for a restart regardless.
			if m.restartNeeded() {
				crashes = 0
				retry = time.Time{}
				m.stop()
			}
		case <-ticks:
		}
		m.mu.Lock()
		d := m.desired
		cmd := m.cmd
		m.mu.Unlock()
		if d == nil || !d.Enabled {
			if cmd != nil {
				m.stop()
			}
			m.mu.Lock()
			m.status = core.WAFPluginStatus{State: "disabled"}
			m.mu.Unlock()
			if !cleaned {
				_ = os.RemoveAll(filepath.Join(m.cfg.DataDir, "waf-runtime"))
				cleaned = true
			}
			ticks = nil
			continue
		}
		ticks, cleaned = tick.C, false
		if cmd != nil {
			select {
			case <-m.wait:
				m.stop()
				crashes++
				retry = time.Now().Add(time.Second * time.Duration(1<<min(crashes, 6)))
				m.statusError("WAF process exited")
			default:
				rss := processRSS(cmd.Process.Pid)
				m.mu.Lock()
				m.status.RSSBytes = rss
				m.mu.Unlock()
				if rss > uint64(d.MemoryLimitMb)<<20 {
					m.stop()
					crashes++
					retry = time.Now().Add(time.Minute)
					m.statusError("WAF exceeded resident-memory budget")
				}
			}
			continue
		}
		if crashes >= 5 || time.Now().Before(retry) {
			continue
		}
		if err := m.start(d); err != nil {
			crashes++
			retry = time.Now().Add(time.Second * time.Duration(1<<min(crashes, 6)))
			m.statusError(err.Error())
		}
	}
}
func (m *Manager) start(d *agentpb.SetWAFPlugin) error {
	if d.Version != m.cfg.Version {
		return errors.New("WAF version mismatch")
	}
	root := filepath.Join(m.cfg.DataDir, "waf-runtime")
	if err := os.MkdirAll(root, 0700); err != nil {
		return errors.New("create WAF runtime directory")
	}
	binary := filepath.Join(root, "berth-waf")
	ok := false
	if f, err := os.Open(binary); err == nil {
		h := sha256.New()
		_, err = io.Copy(h, io.LimitReader(f, maxBinary+1))
		f.Close()
		ok = err == nil && hex.EncodeToString(h.Sum(nil)) == d.Sha256
	}
	if !ok {
		m.mu.Lock()
		m.status = core.WAFPluginStatus{State: "installing", Version: d.Version}
		m.mu.Unlock()
		ctx, cancel := context.WithTimeout(m.ctx, 10*time.Minute)
		defer cancel()
		r, err := http.NewRequestWithContext(ctx, "GET", d.Url, nil)
		if err != nil {
			return errors.New("invalid WAF download")
		}
		c := *m.cfg.HTTP
		c.Jar = nil
		c.CheckRedirect = func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }
		resp, err := c.Do(r)
		if err != nil {
			return errors.New("WAF download failed")
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return errors.New("WAF download unavailable")
		}
		tmp, err := selfupdate.WriteFileSync(root, ".waf-*", resp.Body, 0555, maxBinary, d.Sha256)
		if err != nil {
			return errors.New("WAF download checksum or size failed")
		}
		if err = os.Rename(tmp, binary); err != nil {
			_ = os.Remove(tmp)
			return errors.New("install WAF executable")
		}
	}
	socket := filepath.Join(m.cfg.DataDir, "waf.sock")
	_ = os.Remove(socket)
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return errors.New("create WAF listener")
	}
	_ = os.Chmod(socket, 0600)
	f, err := ln.(*net.UnixListener).File()
	if err != nil {
		ln.Close()
		return err
	}
	cmd, cgroupCleanup, err := isolatedCommand(root, f, d)
	if err != nil {
		f.Close()
		ln.Close()
		return err
	}
	err = cmd.Start()
	f.Close()
	cgroupCleanup()
	if err != nil {
		ln.Close()
		return errors.New("WAF isolation unavailable on this node")
	}
	wait := make(chan error, 1)
	go func() { wait <- cmd.Wait(); close(wait) }()
	c := wafwire.NewClient(socket)
	defer func() {
		if m.client.Load() != c {
			c.Close()
		}
	}()
	m.mu.Lock()
	m.cmd = cmd
	m.wait = wait
	m.listener = ln
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(m.ctx, 20*time.Second)
	defer cancel()
	var hello wafwire.Hello
	for {
		if err = c.Call(ctx, "/hello", nil, &hello); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			m.stop()
			return errors.New("WAF handshake timed out")
		case <-time.After(50 * time.Millisecond):
		}
	}
	if hello.Protocol != wafwire.Protocol || hello.Version != d.Version {
		m.stop()
		return errors.New("WAF version or protocol mismatch")
	}
	if err := m.configureStarted(ctx, c, d); err != nil {
		m.stop()
		return err
	}
	m.runningCPU.Store(d.CpuLimit)
	m.runningMemoryMB.Store(d.MemoryLimitMb)
	return nil
}

// configureStarted gives a new process the current profiles and puts it into service. Configure
// does not wait for it (it only records profiles while no client is set), so a slow start holds
// no routes; profiles that changed meanwhile are sent before the client is published.
func (m *Manager) configureStarted(ctx context.Context, c *wafwire.Client, d *agentpb.SetWAFPlugin) error {
	for {
		m.mu.Lock()
		ps, gen := append([]core.WAFProfile(nil), m.profiles...), m.profilesGen
		m.mu.Unlock()
		var configured wafwire.ConfigureResult
		if err := c.Call(ctx, "/configure", wafwire.Configure{Profiles: ps}, &configured); err != nil {
			return errors.New("WAF configuration failed")
		}
		m.mu.Lock()
		if m.profilesGen == gen {
			m.client.Store(c)
			m.active = d
			m.status = core.WAFPluginStatus{State: "running", Version: d.Version, Isolated: true, RejectedProfiles: configured.Failed}
			m.mu.Unlock()
			return nil
		}
		m.mu.Unlock()
	}
}

// Capacity reports how many concurrent inspections the running plugin can accept, so the edge
// can admit no more inspections at once than the engine actually has slots for. Both
// cmd/berth-waf and the agent derive the slot count via wafwire.Concurrency from CpuLimit /
// GOMAXPROCS, so they agree without an extra round trip over the wire. Zero means no plugin is
// running; the caller should keep its own default.
func (m *Manager) Capacity() int {
	cpu := int(m.runningCPU.Load())
	if cpu <= 0 {
		return 0
	}
	return wafwire.Concurrency(cpu)
}

// ResponseCapacity reports how many inspected requests the running plugin keeps while their
// responses are awaited, so the edge admits no more than that. The engine derives the same
// number from GOMEMLIMIT, which isolatedCommand sets from MemoryLimitMb. Zero means no plugin
// is running; the caller should keep its own default.
func (m *Manager) ResponseCapacity() int {
	mb := int(m.runningMemoryMB.Load())
	if mb <= 0 {
		return 0
	}
	return wafwire.ResponseTransactions(mb)
}
func (m *Manager) stop() {
	m.mu.Lock()
	cmd, c, ln, wait := m.cmd, m.client.Swap(nil), m.listener, m.wait
	m.cmd = nil
	m.listener = nil
	m.wait = nil
	m.active = nil
	m.mu.Unlock()
	m.runningCPU.Store(0)
	m.runningMemoryMB.Store(0)
	if c != nil {
		c.Close()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	if ln != nil {
		_ = ln.Close()
	}
	if wait != nil {
		select {
		case <-wait:
		case <-time.After(5 * time.Second):
		}
	}
}
func processRSS(pid int) uint64 {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "statm"))
	if err != nil {
		return 0
	}
	var size, rss uint64
	_, _ = fmt.Sscanf(string(b), "%d %d", &size, &rss)
	return rss * uint64(os.Getpagesize())
}

func (m *Manager) InspectResponse(ctx context.Context, r wafwire.Response) (wafwire.Verdict, error) {
	c := m.client.Load()
	var v wafwire.Verdict
	if c == nil {
		m.mu.Lock()
		c = m.client.Load()
		rulesOnly := c == nil && m.rulesOnly()
		m.mu.Unlock()
		if rulesOnly {
			return v, errRulesOnly
		}
		if c == nil {
			m.failures.Add(1)
			return v, errors.New("WAF unavailable")
		}
	}
	if err := c.Call(ctx, "/response", r, &v); err != nil {
		m.countFailure(ctx, err)
		return v, err
	}
	if v.Action != "allow" && v.Action != "block" && v.Action != "log" || len(v.Matches) > 32 {
		return wafwire.Verdict{}, errors.New("invalid WAF verdict")
	}
	if v.Action == "block" {
		m.blocked.Add(1)
		m.blocks.add(time.Now())
	}
	if v.Action == "log" {
		m.logged.Add(1)
	}
	return v, nil
}
func (m *Manager) Release(ctx context.Context, r wafwire.Release) {
	if c := m.client.Load(); c != nil {
		_ = c.Call(ctx, "/release", r, &struct{}{})
	}
}

// ReleaseAsync enqueues a pending transaction release onto the manager's bounded background
// worker pool so cache hits and redirects do not block on a Unix-socket /release round-trip.
// onDone runs after the engine confirms the release so edge's held counter stays synchronized.
func (m *Manager) ReleaseAsync(r wafwire.Release, timeout time.Duration, onDone func()) bool {
	if m.releaseCh == nil {
		return false
	}
	m.releaseMu.RLock()
	if m.releaseClosed {
		m.releaseMu.RUnlock()
		return false
	}
	select {
	case m.releaseCh <- wafReleaseJob{rel: r, timeout: timeout, onDone: onDone}:
		m.releaseMu.RUnlock()
		return true
	default:
		m.releaseMu.RUnlock()
		return false
	}
}
