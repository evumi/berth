package configsrv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agent/valkey"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/queues"
)

// Queues and alarms on the node (ARCHITECTURE "Queues and alarms"): /v1/queues and
// /v1/alarms on the config listener, and the push dispatcher (dispatch.go). Both work from
// the environment's cached entry (SetConfig EnvConfig.queues) and talk to the project's
// Valkey as the environment's ACL user, so they keep working while the panel is down and a
// preview can only ever reach its own keys.

const (
	maxQueueRequest = 1 << 20 // one message: 256 KiB of body, base64, JSON
	maxBatchRequest = 4 << 20 // a batch
	maxAckIDs       = 100
	maxRetryDelay   = 12 * time.Hour
)

// qEntry is an environment's queues entry.
type qEntry struct {
	org, project, env string
	resourceEnv       string
	namespace         string
	backend           string
	user, password    string
	key               []byte
	secret            string
	queuesOn, alarms  bool
	perDay            int
	replicaAcks       int // durable writes wait for this many replicas too
	// redis: a Valkey with several members; commands go to the master the environment's
	// tracker reports, backend (the recorded primary) standing in until a probe answers.
	redis *redisProbe
	defs  map[string]qdef
	sum   string // detects a change

	// Regional Valkey (regional.go): backend, redis and replicaAcks above are this node's cell
	// (own); cells are every cell the panel listed, in its order (empty: one Valkey). A send may
	// name any listed region and nothing else.
	cellRegion string
	own        *qCell
	cells      []*qCell
}

// ready reports whether the Valkey can be reached at all (it may not be running yet).
func (q *qEntry) ready() bool { return q.backend != "" || q.redis != nil }

// same reports whether open pooled Valkey connections for this queue entry may stay.
func (a *qEntry) same(b *qEntry) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.user != b.user || a.password != b.password || a.namespace != b.namespace || a.cellRegion != b.cellRegion {
		return false
	}
	ac, bc := a.allCells(), b.allCells()
	if len(ac) != len(bc) {
		return false
	}
	for i := range ac {
		if ac[i].region != bc[i].region || (ac[i].redis == nil) != (bc[i].redis == nil) {
			return false
		}
		if ac[i].redis != nil {
			if !ac[i].redis.sameMembers(bc[i].redis) {
				return false
			}
		} else if ac[i].backend != bc[i].backend {
			return false
		}
	}
	return true
}

type qdef struct {
	queues.Def
	consumer string // push: service id
	path     string
	// route: a send without a region goes to the nearest cell that has a consumer when this
	// node's cell has none (regional.go sendCell). consumerRegions are the cells that have one,
	// as the panel last saw them.
	route           bool
	consumerRegions []string
}

func newQEntry(e *agentpb.EnvConfig) *qEntry {
	q := e.GetQueues()
	if q == nil {
		return nil
	}
	out := &qEntry{namespace: q.GetPrefix(), org: e.GetOrgId(), project: e.GetProjectId(), env: e.GetEnvId(), backend: q.GetBackend(), user: q.GetUser(),
		password: q.GetPassword(), key: append([]byte(nil), q.GetMessageKey()...), secret: q.GetSigningSecret(),
		queuesOn: q.GetQueuesEnabled(), alarms: q.GetAlarms(), perDay: int(q.GetMessagesPerDay()), replicaAcks: int(q.GetReplicaAcks()), defs: map[string]qdef{}}
	out.redis = newRedisProbe(q.GetMembers(), q.GetProbe())
	out.setCells(q)
	out.resourceEnv = q.GetResourceEnvironmentId()
	if out.resourceEnv == "" {
		out.resourceEnv = out.env
	}
	var sum strings.Builder
	fmt.Fprintf(&sum, "%s|%s|%x|%t|%t|%d|%d", out.backend, out.user, out.key[:4], out.queuesOn, out.alarms, out.perDay, out.replicaAcks)
	out.sumCells(&sum)
	for _, d := range q.GetQueues() {
		def := queues.Def{Env: out.resourceEnv, Name: d.GetName(), Mode: d.GetMode(), BatchSize: int(d.GetMaxBatchSize()),
			BatchWait: time.Duration(d.GetMaxBatchTimeoutSeconds()) * time.Second, Concurrency: int(d.GetConcurrency()),
			MaxAttempts: int(d.GetMaxAttempts()), Timeout: time.Duration(d.GetTimeoutSeconds()) * time.Second,
			Retention: time.Duration(d.GetRetentionSeconds()) * time.Second}
		if def.IsAlarms() {
			def = queues.AlarmDef(out.resourceEnv, def.Timeout)
			def.Mode = d.GetMode()
		}
		def.Namespace = out.namespace
		out.defs[d.GetName()] = qdef{Def: def, consumer: d.GetConsumerServiceId(), path: d.GetPath(),
			route: d.GetRouteToConsumers() && !def.IsAlarms(), consumerRegions: d.GetConsumerRegions()}
		fmt.Fprintf(&sum, "|%s/%s/%s/%s/%d/%d/%d/%d/%d", d.GetName(), d.GetMode(), d.GetConsumerServiceId(), d.GetPath(),
			d.GetMaxBatchSize(), d.GetMaxBatchTimeoutSeconds(), d.GetConcurrency(), d.GetMaxAttempts(), d.GetTimeoutSeconds())
	}
	out.sum = out.resourceEnv + "|" + out.namespace + "|" + sum.String()
	return out
}

func validateQueues(e *agentpb.EnvConfig) error {
	q := e.GetQueues()
	if q == nil {
		return nil
	}
	scopeID := q.GetResourceEnvironmentId()
	if scopeID == "" {
		scopeID = e.GetEnvId()
	}
	if !queues.ValidPrefix(scopeID, q.GetPrefix()) {
		return fmt.Errorf("config: environment %s: queues prefix must be e:<env id>:", e.GetEnvId())
	}
	if b := q.GetBackend(); b != "" {
		if ap, err := netip.ParseAddrPort(b); err != nil || !ap.Addr().IsValid() || ap.Port() == 0 || ap.Addr().IsUnspecified() {
			return fmt.Errorf("config: environment %s: queues backend must be ip:port", e.GetEnvId())
		}
	}
	if u := q.GetUser(); u == "" || len(u) > 128 || strings.ContainsAny(u, " \t\r\n") || q.GetPassword() == "" {
		return fmt.Errorf("config: environment %s: queues user and password required", e.GetEnvId())
	}
	if len(q.GetMessageKey()) != queues.KeySize || q.GetSigningSecret() == "" {
		return fmt.Errorf("config: environment %s: queues key and signing secret required", e.GetEnvId())
	}
	if e.GetOrgId() == "" || e.GetProjectId() == "" {
		return fmt.Errorf("config: environment %s: queues need the org and project", e.GetEnvId())
	}
	if err := validateMembers(e.GetEnvId(), "queues", q.GetMembers()); err != nil {
		return err
	}
	if err := validateCells(e.GetEnvId(), q); err != nil {
		return err
	}
	for _, d := range q.GetQueues() {
		if !queues.ValidName(d.GetName()) && d.GetName() != queues.AlarmQueue {
			return fmt.Errorf("config: environment %s: bad queue name", e.GetEnvId())
		}
		switch d.GetMode() {
		case queues.ModePull:
		case queues.ModePush:
			if d.GetConsumerServiceId() == "" || !strings.HasPrefix(d.GetPath(), "/") {
				return fmt.Errorf("config: environment %s: queue %s: push needs a consumer and a path", e.GetEnvId(), d.GetName())
			}
		default:
			return fmt.Errorf("config: environment %s: queue %s: bad mode", e.GetEnvId(), d.GetName())
		}
		if d.GetMaxBatchSize() < 0 || d.GetMaxBatchSize() > queues.MaxBatchSize || d.GetConcurrency() < 0 || d.GetConcurrency() > queues.MaxConcurrency ||
			d.GetMaxAttempts() < 0 || d.GetMaxAttempts() > queues.MaxMaxAttempts || d.GetTimeoutSeconds() < 0 || d.GetTimeoutSeconds() > 900 ||
			d.GetMaxBatchTimeoutSeconds() < 0 || d.GetMaxBatchTimeoutSeconds() > 60 || d.GetRetentionSeconds() < 0 {
			return fmt.Errorf("config: environment %s: queue %s: limits out of range", e.GetEnvId(), d.GetName())
		}
	}
	return nil
}

// ---- Valkey connections ----

// poolKey identifies an authenticated Valkey connection pool bucket. Held in memory only;
// never logged or formatted into error messages.
type poolKey struct {
	backend  string
	user     string
	password string
}

// pool keeps a few authenticated connections per (backend, user, password).
type pool struct {
	mu   sync.Mutex
	gen  uint64
	idle map[poolKey][]idleConn // oldest first
	dial func(ctx context.Context, addr string) (*valkey.Conn, error)
	now  func() time.Time // nil: time.Now
}

type idleConn struct {
	c     *valkey.Conn
	since time.Time
}

const (
	poolIdle = 4
	// A proxy (HAProxy "timeout client") or a Valkey restart closes idle connections
	// silently; past poolCheckAfter a connection is PINGed before reuse, past poolMaxIdle it
	// is not worth checking.
	poolCheckAfter = 15 * time.Second
	poolMaxIdle    = 5 * time.Minute
	poolPingLimit  = 2 * time.Second
)

func (p *pool) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// get returns a connection, whether it came from the pool, and the pool generation at checkout.
func (p *pool) get(ctx context.Context, backend, user, password string) (*valkey.Conn, bool, uint64, error) {
	k := poolKey{backend: backend, user: user, password: password}
	for {
		p.mu.Lock()
		gen := p.gen
		l := p.idle[k]
		now := p.clock()
		for len(l) > 0 && now.Sub(l[0].since) > poolMaxIdle {
			_ = l[0].c.Close()
			l = l[1:]
		}
		if len(l) == 0 {
			delete(p.idle, k)
			p.mu.Unlock()
			break
		}
		ic := l[len(l)-1]
		p.idle[k] = l[:len(l)-1]
		p.mu.Unlock()
		if now.Sub(ic.since) > poolCheckAfter && !ping(ctx, ic.c) {
			_ = ic.c.Close()
			continue
		}
		ic.c.Reset(ctx)
		return ic.c, true, gen, nil
	}
	c, gen, err := p.fresh(ctx, backend, user, password)
	return c, false, gen, err
}

func (p *pool) fresh(ctx context.Context, backend, user, password string) (*valkey.Conn, uint64, error) {
	p.mu.Lock()
	gen := p.gen
	p.mu.Unlock()
	c, err := p.dial(ctx, backend)
	if err != nil {
		return nil, 0, err
	}
	if err := c.Auth(user, password); err != nil {
		_ = c.Close()
		return nil, 0, err
	}
	return c, gen, nil
}

// ping checks an idle connection within ctx's deadline, else poolPingLimit.
func ping(ctx context.Context, c *valkey.Conn) bool {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, poolPingLimit)
		defer cancel()
	}
	c.Reset(ctx)
	r, err := c.Do([]byte("PING"))
	return err == nil && r.GetError() == "" && string(r.GetStr()) == "PONG"
}

func (p *pool) put(backend, user, password string, gen uint64, c *valkey.Conn) {
	k := poolKey{backend: backend, user: user, password: password}
	p.mu.Lock()
	defer p.mu.Unlock()
	if gen != p.gen {
		_ = c.Close()
		return
	}
	if p.idle == nil {
		p.idle = map[poolKey][]idleConn{}
	}
	if len(p.idle[k]) >= poolIdle {
		_ = c.Close()
		return
	}
	p.idle[k] = append(p.idle[k], idleConn{c: c, since: p.clock()})
}

// dropBackend closes the idle connections to a member that stopped being the master.
func (p *pool) dropBackend(a netip.AddrPort) {
	addr := a.String()
	p.drop(func(k poolKey) bool { return k.backend != addr })
}

// drop closes the idle connections of entries that are gone or changed and bumps gen so any
// connection checked out beforehand is closed on put instead of re-pooled.
func (p *pool) drop(keep func(k poolKey) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gen++
	for k, l := range p.idle {
		if keep(k) {
			continue
		}
		for _, ic := range l {
			_ = ic.c.Close()
		}
		delete(p.idle, k)
	}
}

// envExec runs commands as an environment's user in the Valkey cell of this node.
type envExec struct {
	s *Server
	q *qEntry
}

func (x envExec) Exec(ctx context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) {
	return cellExec{x.s, x.q, x.q.ownCell()}.Exec(ctx, cmds...)
}

// ReplicaAcks makes durable writes wait for the replicas of a Valkey with several members.
func (x envExec) ReplicaAcks() int { return x.q.ownCell().replicaAcks }

// cellExec runs commands as an environment's user in one Valkey cell.
type cellExec struct {
	s *Server
	q *qEntry
	c *qCell
}

func (x cellExec) Exec(ctx context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) {
	p := &x.s.vpool
	backend := x.c.backend
	var mt *masterTracker
	if x.c.redis != nil {
		// The pool is keyed by the resolved member, so after a demotion the next command dials
		// the new master.
		x.s.mu.RLock()
		mt = x.s.trackers[x.q.trackerKey(x.c)]
		x.s.mu.RUnlock()
		if mt == nil {
			return nil, errNoMaster
		}
		a, err := x.s.master(ctx, mt)
		if err != nil {
			return nil, err
		}
		backend = a.String()
	}
	c, reused, gen, err := p.get(ctx, backend, x.q.user, x.q.password)
	if err != nil {
		return nil, err
	}
	r, err := c.Pipeline(cmds)
	// Retry once, and only when no command reached the kernel on a reused connection. A
	// read error with no reply (EOF, reset) is not retried: the server may have run the
	// commands and then closed, and queue writes are not idempotent. PING-before-reuse
	// covers the usual stale case.
	if err != nil && reused && errors.Is(err, valkey.ErrNotSent) {
		_ = c.Close()
		if c, gen, err = p.fresh(ctx, backend, x.q.user, x.q.password); err != nil {
			return nil, err
		}
		r, err = c.Pipeline(cmds)
	}
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	if mt != nil {
		if a, ok := mt.rt.Master(); !ok || a.String() != backend {
			_ = c.Close() // demoted meanwhile: its pooled connections were dropped
			return r, nil
		}
	}
	p.put(backend, x.q.user, x.q.password, gen, c)
	return r, nil
}

// ReplicaAcks makes durable writes wait for the replicas of a Valkey with several members.
func (x cellExec) ReplicaAcks() int { return x.c.replicaAcks }

func (s *Server) dialValkey(ctx context.Context, addr string) (*valkey.Conn, error) {
	if s.cfg.KVDial != nil {
		nc, err := s.cfg.KVDial(ctx, addr)
		if err != nil {
			return nil, err
		}
		return valkey.NewConn(ctx, nc), nil
	}
	return valkey.Dial(ctx, addr)
}

// ---- the app API ----

func (q *qEntry) aad(queue, id string) queues.AAD {
	return queues.AAD{Org: q.org, Project: q.project, Env: q.resourceEnv, Queue: queue, ID: id}
}

// authFail is why a queues or alarms request was refused.
type authFail struct {
	status     int
	code, msg  string
	retryAfter bool
	noToken    bool
}

// queuesAuth authenticates a request with the environment's config token and returns the
// environment's queues entry (the app API and the Cloudflare compatibility layer).
func (s *Server) queuesAuth(r *http.Request, capability string) (string, *qEntry, *authFail) {
	tok, ok := bearerToken(r)
	if !ok || !configdoc.WellFormed(tok) {
		return "", nil, &authFail{status: http.StatusUnauthorized, code: "unauthorized", msg: "a Bearer token from BERTH_CONFIG_TOKEN is required", noToken: !ok || tok == ""}
	}
	s.mu.RLock()
	id, e, err := s.authLocked(r, tok)
	var q *qEntry
	if err == nil {
		q = e.q
	}
	s.mu.RUnlock()
	switch {
	case errors.Is(err, configdoc.ErrUnauthorized):
		return "", nil, &authFail{status: http.StatusUnauthorized, code: "unauthorized", msg: "the token is not valid for this environment"}
	case err != nil:
		return "", nil, &authFail{status: http.StatusServiceUnavailable, code: "unavailable", msg: "not available yet; retry shortly"}
	case q == nil || capability == "queues" && !q.queuesOn || capability == "alarms" && !q.alarms:
		return "", nil, &authFail{status: http.StatusNotFound, code: "capability_disabled", msg: capability + " is not enabled for this project"}
	case !q.ready():
		return "", nil, &authFail{status: http.StatusServiceUnavailable, code: "unavailable", msg: "the project's Valkey is not running yet; retry shortly"}
	}
	if !s.cfg.Limiter.Allow(id) {
		return "", nil, &authFail{status: http.StatusTooManyRequests, code: "rate_limited", msg: "too many requests for this environment", retryAfter: true}
	}
	return id, q, nil
}

// appAuth authenticates a /v1/queues or /v1/alarms request and returns the environment's
// queues entry; it has answered when ok is false.
func (s *Server) appAuth(w http.ResponseWriter, r *http.Request, capability string) (string, *qEntry, bool) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	id, q, f := s.queuesAuth(r, capability)
	if f != nil {
		if f.retryAfter {
			w.Header().Set("Retry-After", "1")
		}
		kvErr(w, f.status, f.code, f.msg)
		return "", nil, false
	}
	return id, q, true
}

func writeQJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func readJSON(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	if r.Body == nil {
		kvErr(w, http.StatusBadRequest, "bad_request", "a JSON body is required")
		return false
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			kvErr(w, http.StatusRequestEntityTooLarge, "too_large", "the request body is too large")
		} else {
			kvErr(w, http.StatusBadRequest, "bad_request", "could not read the body")
		}
		return false
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		b = []byte("{}")
	}
	if err := json.Unmarshal(b, v); err != nil {
		kvErr(w, http.StatusBadRequest, "bad_request", "the body is not valid JSON for this request")
		return false
	}
	return true
}

func inputErr(w http.ResponseWriter, e *queues.InputError) {
	if e.TooLarge {
		kvErr(w, http.StatusRequestEntityTooLarge, "too_large", e.Error())
		return
	}
	kvErr(w, http.StatusBadRequest, "bad_request", e.Error())
}

func engineErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, queues.ErrDurabilityUnknown):
		w.Header().Set("X-Should-Retry", "false")
		kvErr(w, http.StatusServiceUnavailable, "durability_unknown", queues.ErrDurabilityUnknown.Error())
	case errors.Is(err, queues.ErrFull):
		kvErr(w, http.StatusInsufficientStorage, "queue_full", "the project's Valkey memory limit is reached")
	case errors.Is(err, queues.ErrQuota):
		kvErr(w, http.StatusTooManyRequests, "quota_exceeded", "the environment's daily message limit is reached")
	default:
		kvErr(w, http.StatusBadGateway, "unavailable", "the project's Valkey did not answer")
	}
}

// serveQueues implements /v1/queues/{q}/messages[/batch|/pull|/ack] (docs/API.md "Queues and
// alarms from an app").
func (s *Server) serveQueues(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/queues/")
	name, op, _ := strings.Cut(rest, "/")
	switch op {
	case "messages", "messages/batch", "messages/pull", "messages/ack":
	default:
		kvErr(w, http.StatusNotFound, "not_found", "no such path")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		kvErr(w, http.StatusMethodNotAllowed, "bad_request", "use POST")
		return
	}
	_, q, ok := s.appAuth(w, r, "queues")
	if !ok {
		return
	}
	d, ok := q.defs[name]
	if !ok || !queues.ValidName(name) {
		kvErr(w, http.StatusNotFound, "not_found", "no such queue in this environment")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	switch op {
	case "messages":
		var in struct {
			queues.MessageInput
			Region string `json:"region"`
			Spill  bool   `json:"spill"`
		}
		if !readJSON(w, r, maxQueueRequest, &in) {
			return
		}
		if !s.knownRegion(w, q, in.Region) {
			return
		}
		m, ierr := queues.ParseMessage(in.MessageInput, nil, "")
		if ierr != nil {
			inputErr(w, ierr)
			return
		}
		res, meta, err := s.publishRegional(ctx, q, d, []queues.Message{m}, in.Region, in.Spill)
		if err != nil {
			engineErr(w, err)
			return
		}
		res[0].Region, res[0].SpilledFrom = meta.region, meta.spilledFrom
		writeQJSON(w, http.StatusCreated, res[0])
	case "messages/batch":
		var in struct {
			Messages     []queues.MessageInput `json:"messages"`
			DelaySeconds *float64              `json:"delay_seconds"`
			Region       string                `json:"region"`
			Spill        bool                  `json:"spill"`
		}
		if !readJSON(w, r, maxBatchRequest, &in) {
			return
		}
		if !s.knownRegion(w, q, in.Region) {
			return
		}
		if len(in.Messages) == 0 || len(in.Messages) > queues.MaxBatch {
			kvErr(w, http.StatusBadRequest, "bad_request", "messages: 1 to 100 messages")
			return
		}
		ms := make([]queues.Message, 0, len(in.Messages))
		for i, mi := range in.Messages {
			m, ierr := queues.ParseMessage(mi, in.DelaySeconds, fmt.Sprintf("messages[%d]", i))
			if ierr != nil {
				inputErr(w, ierr)
				return
			}
			ms = append(ms, m)
		}
		res, meta, err := s.publishRegional(ctx, q, d, ms, in.Region, in.Spill)
		if err != nil {
			engineErr(w, err)
			return
		}
		for i := range res {
			res[i].Region, res[i].SpilledFrom = meta.region, meta.spilledFrom
		}
		writeQJSON(w, http.StatusCreated, map[string]any{"items": res})
	case "messages/pull":
		s.pull(ctx, w, r, q, d)
	case "messages/ack":
		s.ack(ctx, w, r, q, d)
	}
}

type sent struct {
	ID           string `json:"id"`
	Deduplicated bool   `json:"deduplicated"`
	// Region is the cell the message was stored in and SpilledFrom the cell it should have gone
	// to when spill sent it elsewhere (a regional project only).
	Region      string `json:"region,omitempty"`
	SpilledFrom string `json:"spilled_from,omitempty"`
}

// knownRegion answers 400 and reports false when region is not one of the regions the panel
// listed for this environment ("" is the node's own cell).
func (s *Server) knownRegion(w http.ResponseWriter, q *qEntry, region string) bool {
	if q.cellFor(region) != nil {
		return true
	}
	if len(q.cells) == 0 {
		kvErr(w, http.StatusBadRequest, "invalid_region", "this project's KV store is not regional: leave region out")
		return false
	}
	kvErr(w, http.StatusBadRequest, "invalid_region", "region is not one of this project's regions: "+strings.Join(q.regions(), ", "))
	return false
}

type sendMeta struct{ region, spilledFrom string }

// publishRegional stores messages in the cell region names ("": the node's own cell, or the
// nearest cell with a consumer when the queue routes to consumers: sendCell). With spill
// and no region named, a send whose own cell cannot take it goes to the next cell in the
// panel's order: it is the sender's explicit permission to leave the region, and it is not
// duplicate-safe on its own (durability_unknown may have stored the first copy), which an
// at-least-once consumer already has to cope with. Quota and a full Valkey are the cell's
// answers and are never retried elsewhere.
func (s *Server) publishRegional(ctx context.Context, q *qEntry, d qdef, ms []queues.Message, region string, spill bool) ([]sent, sendMeta, error) {
	cell := q.cellFor(region)
	if region == "" {
		cell = q.sendCell(d)
	}
	meta := sendMeta{}
	if len(q.cells) > 0 {
		meta.region = cell.region
	}
	res, err := s.publish(ctx, cellExec{s, q, cell}, q, d, ms)
	if err == nil || !spill || region != "" || len(q.cells) < 2 || errors.Is(err, queues.ErrQuota) || errors.Is(err, queues.ErrFull) {
		return res, meta, err
	}
	for _, c := range q.cells {
		if c.region == cell.region {
			continue
		}
		res2, err2 := s.publish(ctx, cellExec{s, q, c}, q, d, ms)
		if err2 != nil {
			continue
		}
		s.cfg.Log.Warn("queue send spilled to another cell", "environment", q.env, "queue", d.Name, "from", cell.region, "to", c.region)
		return res2, sendMeta{region: c.region, spilledFrom: cell.region}, nil
	}
	return nil, meta, err
}

// publish seals and stores messages, one script call each in one pipeline.
func (s *Server) publish(ctx context.Context, ex queues.Execer, q *qEntry, d qdef, ms []queues.Message) ([]sent, error) {
	now := s.cfg.Now()
	messages := make([]queues.New, 0, len(ms))
	for _, m := range ms {
		id := queues.NewID()
		sealed, err := queues.Seal(q.key, q.aad(d.Name, id), m.Payload)
		if err != nil {
			return nil, err
		}
		messages = append(messages, queues.New{ID: id, Sealed: sealed, Size: len(m.Payload.Body), Delay: m.Delay, DedupID: m.DedupID})
	}
	published, err := queues.PublishBatch(ctx, ex, d.Def, messages, now, q.perDay)
	if err != nil {
		return nil, err
	}
	out := make([]sent, 0, len(published))
	for _, p := range published {
		out = append(out, sent{ID: p.ID, Deduplicated: p.Deduplicated})
	}
	s.wakeQueue(q.env, d.Name)
	return out, nil
}

type pulledMessage struct {
	ID          string          `json:"id"`
	LeaseID     string          `json:"lease_id"`
	Body        json.RawMessage `json:"body"`
	ContentType string          `json:"content_type"`
	Attempts    int             `json:"attempts"`
	TimestampMS int64           `json:"timestamp_ms"`
}

func (s *Server) pull(ctx context.Context, w http.ResponseWriter, r *http.Request, q *qEntry, d qdef) {
	var in struct {
		BatchSize           *int   `json:"batch_size"`
		VisibilityTimeoutMS *int64 `json:"visibility_timeout_ms"`
		Region              string `json:"region"`
	}
	if !readJSON(w, r, 4096, &in) {
		return
	}
	if !s.knownRegion(w, q, in.Region) {
		return
	}
	cell := q.cellFor(in.Region)
	// A lease taken in another cell says so, so the ack finds its way back to that cell.
	leaseRegion := ""
	if cell.region != q.cellRegion {
		leaseRegion = cell.region
	}
	if d.Mode != queues.ModePull {
		kvErr(w, http.StatusConflict, "conflict", "this queue delivers by push; only pull queues can be pulled")
		return
	}
	n, vis := queues.DefaultPullBatch, queues.DefaultVisibility
	if in.BatchSize != nil {
		if *in.BatchSize < 1 || *in.BatchSize > queues.MaxBatch {
			kvErr(w, http.StatusBadRequest, "bad_request", "batch_size must be 1 to 100")
			return
		}
		n = *in.BatchSize
	}
	if in.VisibilityTimeoutMS != nil {
		v := time.Duration(*in.VisibilityTimeoutMS) * time.Millisecond
		if v < queues.MinVisibility || v > queues.MaxVisibility {
			kvErr(w, http.StatusBadRequest, "bad_request", "visibility_timeout_ms must be 1000 to 43200000")
			return
		}
		vis = v
	}
	cl, err := queues.Claim(ctx, cellExec{s, q, cell}, d.Def, s.cfg.Now(), n, vis, 0, 0, s.cfg.NodeID)
	if err != nil {
		engineErr(w, err)
		return
	}
	s.markPulled(ctx, q, d, cell)
	out := make([]pulledMessage, 0, len(cl))
	for _, c := range cl {
		p, err := queues.Open(q.key, q.aad(d.Name, c.ID), c.Sealed)
		if err != nil {
			continue // a payload that does not open (another key): it expires to the DLQ
		}
		out = append(out, pulledMessage{ID: c.ID, LeaseID: prefixLease(leaseRegion, c.Lease()), Body: queues.Body(p), ContentType: p.ContentType,
			Attempts: c.Attempt, TimestampMS: c.Published.UnixMilli()})
	}
	writeQJSON(w, http.StatusOK, map[string]any{"messages": out})
}

// leaseRef accepts {"lease_id": "..."} or a bare string.
type leaseRef struct {
	LeaseID      string   `json:"lease_id"`
	DelaySeconds *float64 `json:"delay_seconds"`
}

func (l *leaseRef) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		l.LeaseID = s
		return nil
	}
	type plain leaseRef
	return json.Unmarshal(b, (*plain)(l))
}

func (s *Server) ack(ctx context.Context, w http.ResponseWriter, r *http.Request, q *qEntry, d qdef) {
	var in struct {
		Acks    []leaseRef `json:"acks"`
		Retries []leaseRef `json:"retries"`
	}
	if !readJSON(w, r, 64<<10, &in) {
		return
	}
	if len(in.Acks) > maxAckIDs || len(in.Retries) > maxAckIDs {
		kvErr(w, http.StatusBadRequest, "bad_request", "at most 100 acks and 100 retries")
		return
	}
	// Leases are grouped by the cell they were taken in (see pull).
	type group struct {
		cell    *qCell
		acks    []string
		retries map[time.Duration][]string
	}
	groups := map[string]*group{}
	groupOf := func(field, lease string) (*group, string, bool) {
		region, bare := regionOfLease(lease)
		cell := q.cellFor(region)
		if cell == nil {
			kvErr(w, http.StatusBadRequest, "bad_request", field+": the lease is from a region this project does not have")
			return nil, "", false
		}
		if _, _, ok := queues.ParseLease(bare); !ok {
			kvErr(w, http.StatusBadRequest, "bad_request", field+": not a lease_id")
			return nil, "", false
		}
		g := groups[cell.region]
		if g == nil {
			g = &group{cell: cell, retries: map[time.Duration][]string{}}
			groups[cell.region] = g
		}
		return g, bare, true
	}
	for _, a := range in.Acks {
		g, bare, ok := groupOf("acks", a.LeaseID)
		if !ok {
			return
		}
		g.acks = append(g.acks, bare)
	}
	for _, rt := range in.Retries {
		g, bare, ok := groupOf("retries", rt.LeaseID)
		if !ok {
			return
		}
		delay := time.Duration(-1)
		if rt.DelaySeconds != nil {
			dd, ierr := queues.ParseDelaySeconds(rt.DelaySeconds, maxRetryDelay, "retries.delay_seconds")
			if ierr != nil {
				inputErr(w, ierr)
				return
			}
			delay = dd
		}
		g.retries[delay] = append(g.retries[delay], bare)
	}
	now := s.cfg.Now()
	res := struct {
		Acked   int `json:"acked"`
		Retried int `json:"retried"`
		Dead    int `json:"dead"`
	}{}
	for _, g := range groups {
		ex := cellExec{s, q, g.cell}
		n, err := queues.Ack(ctx, ex, d.Def, now, queues.Outcome{Result: "ack", Node: s.cfg.NodeID}, g.acks...)
		if err != nil {
			engineErr(w, err)
			return
		}
		res.Acked += n
		for delay, ids := range g.retries {
			rn, dn, err := queues.Fail(ctx, ex, d.Def, now, queues.Outcome{Result: "retry", Node: s.cfg.NodeID}, delay, ids...)
			if err != nil {
				engineErr(w, err)
				return
			}
			res.Retried += rn
			res.Dead += dn
		}
	}
	writeQJSON(w, http.StatusOK, res)
}

// serveAlarms implements PUT, GET and DELETE /v1/alarms/{key}.
func (s *Server) serveAlarms(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/v1/alarms/")
	if !queues.ValidAlarmKey(key) {
		kvErr(w, http.StatusNotFound, "not_found", "an alarm key of 1 to 200 characters [A-Za-z0-9._:@-] is required: /v1/alarms/{key}")
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodPut, http.MethodDelete:
	default:
		w.Header().Set("Allow", "GET, PUT, DELETE")
		kvErr(w, http.StatusMethodNotAllowed, "bad_request", "use GET, PUT or DELETE")
		return
	}
	_, q, ok := s.appAuth(w, r, "alarms")
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	ex := s.execFor(q, true) // one alarm per key needs one store: the home cell, from every region
	d := queues.AlarmDef(q.resourceEnv, queues.DefaultTimeout)
	d.Namespace = q.namespace
	switch r.Method {
	case http.MethodPut:
		var in queues.AlarmInput
		if !readJSON(w, r, maxQueueRequest, &in) {
			return
		}
		now := s.cfg.Now()
		p, at, ierr := queues.ParseAlarm(in, now)
		if ierr != nil {
			inputErr(w, ierr)
			return
		}
		id := queues.NewID()
		sealed, err := queues.Seal(q.key, q.aad(queues.AlarmQueue, id), p)
		if err != nil {
			kvErr(w, http.StatusInternalServerError, "internal", "could not seal the alarm")
			return
		}
		replaced, err := queues.SetAlarm(ctx, ex, d, key, queues.New{ID: id, Sealed: sealed, Size: len(p.Body)}, at, now, q.perDay)
		if err != nil {
			engineErr(w, err)
			return
		}
		s.wakeQueue(q.env, queues.AlarmQueue)
		writeQJSON(w, http.StatusOK, map[string]any{"key": key, "scheduled_time": at.UnixMilli(), "replaced": replaced})
	case http.MethodGet:
		a, err := queues.GetAlarm(ctx, ex, d, key)
		if errors.Is(err, queues.ErrNotFound) {
			kvErr(w, http.StatusNotFound, "not_found", "no pending alarm with this key")
			return
		}
		if err != nil {
			engineErr(w, err)
			return
		}
		var data json.RawMessage = json.RawMessage("null")
		if p, err := queues.Open(q.key, q.aad(queues.AlarmQueue, a.ID), a.Sealed); err == nil {
			data = queues.Body(p)
		}
		writeQJSON(w, http.StatusOK, map[string]any{"key": key, "scheduled_time": a.At.UnixMilli(), "data": data})
	case http.MethodDelete:
		if err := queues.CancelAlarm(ctx, ex, d, key); err != nil && !errors.Is(err, queues.ErrNotFound) {
			engineErr(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
