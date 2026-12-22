package configsrv

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agent/invoke"
	"github.com/evumi/berth/internal/queues"
	"github.com/evumi/berth/internal/signing"
)

// The push dispatcher (ARCHITECTURE "Queues and alarms"). Every agent runs it for the
// environments it caches. For a push queue whose consumer has running instances on this node
// it claims batches (the claim script also moves due and expired messages) and POSTs them to
// those instances directly; for every other queue it only ticks now and then so delays,
// alarms and expired leases move on. Agents on several nodes share a queue through Valkey:
// claims are atomic and the queue's concurrency is a limit on its in-flight set, across
// nodes. Nothing here depends on the panel, so deliveries continue while it is down.

const (
	pollMin         = 200 * time.Millisecond
	pollMax         = time.Second
	tickEvery       = 5 * time.Second
	backendsTTL     = 3 * time.Second
	releaseDelay    = 5 * time.Second
	leaseGrace      = 30 * time.Second
	dispatchEvery     = 100 * time.Millisecond
	dispatchWorkers   = 8
	maxEnvPollWorkers = 2
)

type qstate struct {
	active   atomic.Int32 // batches being delivered from this node
	nextPoll time.Time
	interval time.Duration
	lastTick time.Time
	woken    bool // a send arrived since the running poll began
	rr       atomic.Uint32
}

type backendsCache struct {
	addrs []string
	at    time.Time
}

type dueJob struct {
	j  job
	st *qstate
}

type dispatcher struct {
	mu        sync.Mutex
	state     map[string]*qstate // env|queue
	backends  map[string]backendsCache
	wakeAll   bool
	wakeKeys  map[string]struct{} // specific env|queue keys to poll immediately
	polling   map[string]int      // env -> remaining queued/active polls in current round
	envActive map[string]int      // env -> polls currently executing in workers
	queue     []dueJob            // dispatcher-wide pending poll queue
	workers   int                 // live poll worker goroutines (<= dispatchWorkers)
	wg        sync.WaitGroup
}

// wake makes the dispatcher poll every queue now (config/queue definitions changed).
func (s *Server) wake() {
	s.disp.mu.Lock()
	s.disp.wakeAll = true
	s.disp.wakeKeys = nil
	s.disp.mu.Unlock()
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

// wakeQueue makes the dispatcher poll only the target queue now (a message or alarm was sent).
func (s *Server) wakeQueue(envID, queueName string) {
	s.disp.mu.Lock()
	if !s.disp.wakeAll {
		if s.disp.wakeKeys == nil {
			s.disp.wakeKeys = map[string]struct{}{}
		}
		s.disp.wakeKeys[envID+"|"+queueName] = struct{}{}
	}
	s.disp.mu.Unlock()
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

// RunQueues runs the dispatcher until ctx ends, then waits for deliveries in progress.
func (s *Server) RunQueues(ctx context.Context) {
	if s.cfg.Backends == nil {
		return
	}
	t := time.NewTicker(dispatchEvery)
	defer t.Stop()
	defer s.disp.wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.wakeCh:
			s.disp.mu.Lock()
			if s.disp.wakeAll {
				s.disp.wakeAll = false
				s.disp.wakeKeys = nil
				for _, st := range s.disp.state {
					st.nextPoll, st.interval, st.woken = time.Time{}, 0, true
				}
			} else {
				for k := range s.disp.wakeKeys {
					if st := s.disp.state[k]; st != nil {
						st.nextPoll, st.interval, st.woken = time.Time{}, 0, true
					}
					delete(s.disp.wakeKeys, k)
				}
			}
			s.disp.mu.Unlock()
		}
		s.dispatchOnce(ctx)
	}
}

type job struct {
	q   *qEntry
	def qdef
}

func (s *Server) jobs() []job {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []job
	for _, e := range s.envs {
		q := e.q
		if q == nil || !q.ready() {
			continue
		}
		for _, d := range q.defs {
			if d.IsAlarms() && !q.alarms || !d.IsAlarms() && !q.queuesOn {
				continue
			}
			out = append(out, job{q, d})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].q.env+out[i].def.Name < out[j].q.env+out[j].def.Name })
	return out
}

func (s *Server) qstate(key string) *qstate {
	s.disp.mu.Lock()
	defer s.disp.mu.Unlock()
	if s.disp.state == nil {
		s.disp.state = map[string]*qstate{}
	}
	st := s.disp.state[key]
	if st == nil {
		st = &qstate{}
		s.disp.state[key] = st
	}
	return st
}

// dispatchOnce starts polls of the queues that are due. It does not wait for them: each
// environment has at most one round under way, and all environments share one bounded worker
// pool so many environments cannot spawn unbounded goroutines or sockets.
func (s *Server) dispatchOnce(ctx context.Context) {
	now := time.Now()
	jobs := s.jobs()
	live := make(map[string]bool, len(jobs))
	due := map[string][]dueJob{}
	var envs []string
	for _, j := range jobs {
		key := j.q.env + "|" + j.def.Name
		live[key] = true
		st := s.qstate(key)
		s.disp.mu.Lock()
		skip := now.Before(st.nextPoll) || s.disp.polling[j.q.env] > 0
		s.disp.mu.Unlock()
		if skip {
			continue
		}
		if len(due[j.q.env]) == 0 {
			envs = append(envs, j.q.env)
		}
		due[j.q.env] = append(due[j.q.env], dueJob{j: j, st: st})
	}
	sort.Strings(envs)
	var batch []dueJob
	for idx := 0; ; idx++ {
		added := false
		for _, env := range envs {
			if idx < len(due[env]) {
				batch = append(batch, due[env][idx])
				added = true
			}
		}
		if !added {
			break
		}
	}
	s.disp.mu.Lock()
	if len(batch) > 0 && ctx.Err() == nil {
		if s.disp.polling == nil {
			s.disp.polling = map[string]int{}
		}
		if s.disp.envActive == nil {
			s.disp.envActive = map[string]int{}
		}
		for env, ej := range due {
			s.disp.polling[env] += len(ej)
		}
		s.disp.queue = append(s.disp.queue, batch...)
		need := min(s.runnableSlotsLocked(), dispatchWorkers-s.disp.workers)
		for range need {
			s.disp.workers++
			s.disp.wg.Go(func() { s.pollWorker(ctx) })
		}
	}
	for k := range s.disp.state {
		if !live[k] {
			delete(s.disp.state, k)
		}
	}
	s.disp.mu.Unlock()
}

// runnableSlotsLocked reports how many queued jobs can start right now without exceeding
// maxEnvPollWorkers for any environment. Caller holds s.disp.mu.
func (s *Server) runnableSlotsLocked() int {
	perEnv := map[string]int{}
	for _, dj := range s.disp.queue {
		perEnv[dj.j.q.env]++
	}
	total := 0
	for env, qn := range perEnv {
		avail := maxEnvPollWorkers - s.disp.envActive[env]
		if avail > 0 {
			total += min(qn, avail)
		}
	}
	return total
}

// pickJobLocked pops the next queued job whose environment is below maxEnvPollWorkers,
// preferring environments with fewer active polls. Caller holds s.disp.mu.
func (s *Server) pickJobLocked() (dueJob, bool) {
	bestIdx := -1
	bestActive := maxEnvPollWorkers
	for i, dj := range s.disp.queue {
		a := s.disp.envActive[dj.j.q.env]
		if a < bestActive {
			bestActive = a
			bestIdx = i
			if a == 0 {
				break
			}
		}
	}
	if bestIdx < 0 {
		return dueJob{}, false
	}
	dj := s.disp.queue[bestIdx]
	copy(s.disp.queue[bestIdx:], s.disp.queue[bestIdx+1:])
	s.disp.queue[len(s.disp.queue)-1] = dueJob{}
	s.disp.queue = s.disp.queue[:len(s.disp.queue)-1]
	if len(s.disp.queue) == 0 {
		s.disp.queue = nil
	}
	s.disp.envActive[dj.j.q.env]++
	return dj, true
}

func (s *Server) finishEnvJobLocked(env string) {
	if n := s.disp.polling[env]; n <= 1 {
		delete(s.disp.polling, env)
	} else {
		s.disp.polling[env] = n - 1
	}
}

func (s *Server) pollWorker(ctx context.Context) {
	for {
		s.disp.mu.Lock()
		if ctx.Err() != nil {
			for _, dj := range s.disp.queue {
				s.finishEnvJobLocked(dj.j.q.env)
			}
			s.disp.queue = nil
			s.disp.workers--
			s.disp.mu.Unlock()
			return
		}
		dj, ok := s.pickJobLocked()
		if !ok {
			s.disp.workers--
			s.disp.mu.Unlock()
			return
		}
		s.disp.mu.Unlock()

		s.runOne(ctx, dj)

		s.disp.mu.Lock()
		if n := s.disp.envActive[dj.j.q.env]; n <= 1 {
			delete(s.disp.envActive, dj.j.q.env)
		} else {
			s.disp.envActive[dj.j.q.env] = n - 1
		}
		s.finishEnvJobLocked(dj.j.q.env)
		s.disp.mu.Unlock()
	}
}

func (s *Server) runOne(ctx context.Context, dj dueJob) {
	j, st := dj.j, dj.st
	s.disp.mu.Lock()
	st.woken = false
	s.disp.mu.Unlock()
	var addrs []string
	if j.def.Mode == queues.ModePush {
		addrs = s.localBackends(ctx, j.q.env, j.def.consumer)
	}
	if len(addrs) == 0 {
		// Nothing to deliver to here: keep delays and expiries moving.
		tickNow := time.Now()
		s.disp.mu.Lock()
		doTick := tickNow.Sub(st.lastTick) >= tickEvery
		if doTick {
			st.lastTick = tickNow
		}
		s.disp.mu.Unlock()
		if doTick {
			tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			if err := queues.Tick(tctx, s.execFor(j.q, j.def.IsAlarms()), j.def.Def, s.cfg.Now(), s.cfg.NodeID); err != nil {
				s.cfg.Log.Debug("queue tick", "environment", j.q.env, "queue", j.def.Name, "err", err)
			}
			cancel()
		}
		doneAt := time.Now()
		s.disp.mu.Lock()
		if doTick {
			st.lastTick = doneAt
		}
		if !st.woken {
			st.nextPoll = doneAt.Add(pollMax)
		}
		s.disp.mu.Unlock()
		return
	}
	found := s.pump(ctx, j, st, addrs)
	doneAt := time.Now()
	s.disp.mu.Lock()
	if found {
		st.interval = 0
	} else {
		st.interval = min(max(st.interval*2, pollMin), pollMax)
	}
	if !st.woken {
		st.nextPoll = doneAt.Add(st.interval)
	}
	s.disp.mu.Unlock()
}

// localBackends lists the consumer's running instances on this node (cached briefly).
func (s *Server) localBackends(ctx context.Context, envID, serviceID string) []string {
	if serviceID == "" {
		return nil
	}
	key := envID + "|" + serviceID
	s.disp.mu.Lock()
	c, ok := s.disp.backends[key]
	s.disp.mu.Unlock()
	if ok && time.Since(c.at) < backendsTTL {
		return c.addrs
	}
	bctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := s.cfg.Backends(bctx, envID, serviceID)
	if err != nil {
		s.cfg.Log.Debug("queue consumers", "environment", envID, "err", err)
		// A removed container's published port can already belong to another environment.
		// Never extend a stale address list when Docker cannot verify the current owners.
		s.invalidateBackends(envID, serviceID)
		return nil
	}
	sort.Strings(addrs)
	s.disp.mu.Lock()
	if s.disp.backends == nil {
		s.disp.backends = map[string]backendsCache{}
	}
	s.disp.backends[key] = backendsCache{addrs: addrs, at: time.Now()}
	s.disp.mu.Unlock()
	return addrs
}

// pump claims batches while this node has delivery slots; it reports whether it found work.
func (s *Server) pump(ctx context.Context, j job, st *qstate, addrs []string) bool {
	d := j.def
	conc := max(d.Concurrency, 1)
	batch := max(d.BatchSize, 1)
	timeout := d.Timeout
	if timeout <= 0 {
		timeout = queues.DefaultTimeout
	}
	found := false
	for int(st.active.Load()) < conc {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		cl, err := queues.Claim(cctx, s.execFor(j.q, d.IsAlarms()), d.Def, s.cfg.Now(), batch, timeout+leaseGrace, conc*batch, d.BatchWait, s.cfg.NodeID)
		cancel()
		if err != nil {
			s.cfg.Log.Debug("queue claim", "environment", j.q.env, "queue", d.Name, "err", err)
			return found
		}
		if len(cl) == 0 {
			return found
		}
		found = true
		st.active.Add(1)
		s.disp.wg.Go(func() {
			defer st.active.Add(-1)
			s.deliver(context.WithoutCancel(ctx), j, st, addrs, cl)
		})
	}
	return found
}

type batchMessage struct {
	ID          string          `json:"id"`
	Timestamp   int64           `json:"timestamp"`
	Body        json.RawMessage `json:"body"`
	Attempts    int             `json:"attempts"`
	ContentType string          `json:"contentType"`
}

type alarmInfo struct {
	Key           string          `json:"key"`
	ScheduledTime int64           `json:"scheduledTime"`
	Data          json.RawMessage `json:"data"`
	RetryCount    int             `json:"retryCount"`
	IsRetry       bool            `json:"isRetry"`
}

// settleBody is the consumer's 2xx answer (all optional).
type settleBody struct {
	Acks    []string `json:"acks"`
	Retries []struct {
		ID           string   `json:"id"`
		DelaySeconds *float64 `json:"delaySeconds"`
	} `json:"retries"`
	AckAll   bool `json:"ackAll"`
	RetryAll *struct {
		DelaySeconds *float64 `json:"delaySeconds"`
	} `json:"retryAll"`
	// Failed: the handler ended with an error after it had acknowledged messages.
	Failed bool `json:"failed"`
}

func delayOf(v *float64) time.Duration {
	if v == nil || *v != *v || *v < 0 {
		return -1
	}
	d := time.Duration(*v * float64(time.Second))
	return min(d, maxRetryDelay)
}

// deliver POSTs one claimed batch (or one alarm) and settles it from the answer.
func (s *Server) deliver(ctx context.Context, j job, st *qstate, addrs []string, cl []queues.Claimed) {
	d, q := j.def, j.q
	ex := s.execFor(q, d.IsAlarms())
	leases := make([]string, 0, len(cl))
	ids := make([]string, 0, len(cl))
	byID := map[string]string{}
	var msgs []batchMessage
	var alarm *alarmInfo
	var undecryptable []string
	for _, c := range cl {
		p, err := queues.Open(q.key, q.aad(d.Name, c.ID), c.Sealed)
		if err != nil {
			undecryptable = append(undecryptable, c.Lease())
			continue
		}
		leases = append(leases, c.Lease())
		ids = append(ids, c.ID)
		byID[c.ID] = c.Lease()
		if d.IsAlarms() {
			due := c.Due
			if due.IsZero() {
				due = c.Published
			}
			alarm = &alarmInfo{Key: c.AlarmKey, ScheduledTime: due.UnixMilli(), Data: queues.Body(p), RetryCount: c.Attempt - 1, IsRetry: c.Attempt > 1}
			continue
		}
		msgs = append(msgs, batchMessage{ID: c.ID, Timestamp: c.Published.UnixMilli(), Body: queues.Body(p), Attempts: c.Attempt, ContentType: p.ContentType})
	}
	if len(undecryptable) > 0 {
		settleCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		_, _, _ = queues.Fail(settleCtx, ex, d.Def, s.cfg.Now(), queues.Outcome{Result: "failed", Error: "the payload does not decrypt", Node: s.cfg.NodeID}, -1, undecryptable...)
		cancel()
	}
	if len(leases) == 0 {
		return
	}
	var body []byte
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	if d.IsAlarms() {
		body, _ = json.Marshal(alarm)
		h.Set("Berth-Source", queues.SourceAlarm)
		h.Set("Berth-Alarm-Key", alarm.Key)
	} else {
		body, _ = json.Marshal(struct {
			Queue    string         `json:"queue"`
			Messages []batchMessage `json:"messages"`
		}{d.Name, msgs})
		h.Set("Berth-Source", queues.SourceQueue)
		h.Set("Berth-Queue", d.Name)
	}
	h.Set(signing.Header, signing.HeaderValue([]byte(q.secret), time.Now(), body))
	timeout := d.Timeout
	if timeout <= 0 {
		timeout = queues.DefaultTimeout
	}
	var res invoke.Result
	start := int(st.rr.Add(1))
	for i := range addrs {
		a := addrs[(start+i)%len(addrs)]
		res = s.invoker().Do(ctx, invoke.Request{Backend: a, Path: d.path, Header: h, Body: body, Timeout: timeout})
		if !res.Unreachable {
			break
		}
	}
	now := s.cfg.Now()
	// Consumer work has its own deadline and may legitimately take minutes. Give settlement
	// a fresh budget afterwards, otherwise any response after 15s can never acknowledge its lease.
	settleCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if res.Unreachable {
		// No instance took the connection (starting, stopping): not an attempt.
		if err := queues.Release(settleCtx, ex, d.Def, now, releaseDelay, "no instance accepted the connection", leases...); err != nil {
			s.cfg.Log.Debug("queue release", "queue", d.Name, "err", err)
		}
		s.invalidateBackends(q.env, d.consumer)
		return
	}
	out := queues.Outcome{Status: res.Status, Duration: res.Duration, Node: s.cfg.NodeID}
	if res.Status < 200 || res.Status > 299 || res.Error != "" {
		out.Result, out.Error = "failed", failure(res)
		if _, _, err := queues.Fail(settleCtx, ex, d.Def, now, out, -1, leases...); err != nil {
			s.cfg.Log.Debug("queue settle", "queue", d.Name, "err", err)
		}
		return
	}
	acks, retries, failed := settle(d.IsAlarms(), ids, res.Body)
	out.Result = "ok"
	ackLeases := make([]string, 0, len(acks))
	for _, id := range acks {
		ackLeases = append(ackLeases, byID[id])
	}
	if _, err := queues.Ack(settleCtx, ex, d.Def, now, out, ackLeases...); err != nil {
		s.cfg.Log.Debug("queue settle", "queue", d.Name, "err", err)
	}
	out.Result = "retry"
	if failed {
		out.Result, out.Error = "failed", "the handler failed after acknowledging messages"
	}
	for delay, rids := range retries {
		ls := make([]string, 0, len(rids))
		for _, id := range rids {
			ls = append(ls, byID[id])
		}
		if _, _, err := queues.Fail(settleCtx, ex, d.Def, now, out, delay, ls...); err != nil {
			s.cfg.Log.Debug("queue settle", "queue", d.Name, "err", err)
		}
	}
}

// settle splits a batch by the consumer's 2xx answer: explicit acks and retries first, then
// retryAll for the rest, else everything else is acknowledged (implicit ack).
func settle(alarm bool, ids []string, body []byte) (acks []string, retries map[time.Duration][]string, failed bool) {
	retries = map[time.Duration][]string{}
	var sb settleBody
	if alarm || len(body) == 0 || json.Unmarshal(body, &sb) != nil {
		return ids, retries, false
	}
	in := map[string]bool{}
	for _, id := range ids {
		in[id] = true
	}
	done := map[string]bool{}
	for _, id := range sb.Acks {
		if in[id] && !done[id] {
			done[id] = true
			acks = append(acks, id)
		}
	}
	for _, r := range sb.Retries {
		if in[r.ID] && !done[r.ID] {
			done[r.ID] = true
			dl := delayOf(r.DelaySeconds)
			retries[dl] = append(retries[dl], r.ID)
		}
	}
	for _, id := range ids {
		if done[id] {
			continue
		}
		if sb.RetryAll != nil {
			dl := delayOf(sb.RetryAll.DelaySeconds)
			retries[dl] = append(retries[dl], id)
		} else {
			acks = append(acks, id)
		}
	}
	return acks, retries, sb.Failed
}

func failure(r invoke.Result) string {
	if r.Error != "" {
		return r.Error
	}
	return "HTTP " + strconv.Itoa(r.Status)
}

func (s *Server) invalidateBackends(envID, serviceID string) {
	s.disp.mu.Lock()
	delete(s.disp.backends, envID+"|"+serviceID)
	s.disp.mu.Unlock()
}

func (s *Server) invoker() *invoke.Client {
	if s.cfg.Invoke != nil {
		return s.cfg.Invoke
	}
	s.invokeOnce.Do(func() { s.defInvoke = invoke.New() })
	return s.defInvoke
}
