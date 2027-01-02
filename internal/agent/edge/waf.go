package edge

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/errorpage"
	"github.com/evumi/berth/internal/wafwire"
)

type responseWAF interface {
	InspectResponse(context.Context, wafwire.Response) (wafwire.Verdict, error)
	Release(context.Context, wafwire.Release)
}

// asyncWAFReleaser is an optional capability implemented by *wafplugin.Manager so releasing a
// kept response transaction on cache hits or early redirects does not block the client response.
type asyncWAFReleaser interface {
	ReleaseAsync(wafwire.Release, time.Duration, func()) bool
}

// wafCapacityReporter is an optional capability: how many concurrent inspections the running
// plugin can accept. Implemented by *wafplugin.Manager; edge falls back to its own default
// (wafCapacity) when the configured WAF does not report one (tests, other implementations).
type wafCapacityReporter interface{ Capacity() int }

// wafResponseCapacityReporter is an optional capability: how many inspected requests the
// running plugin keeps while their responses are awaited. Implemented by *wafplugin.Manager;
// without it (or while no plugin runs) the edge admits wafResponseDefault.
type wafResponseCapacityReporter interface{ ResponseCapacity() int }

// wafResponseDefault is the engine's smallest capacity (wafwire.ResponseTransactions), so the
// default never admits more than a running engine keeps.
const wafResponseDefault = 128

type wafResponseKey struct{}

// wafResponseState follows one request with response inspection from its request inspection
// to its response headers.
type wafResponseState struct {
	token string
	ready bool
	// held: the request holds one of the engine's kept transactions, from its request
	// inspection until done.
	held bool
	// taken: the engine ended the transaction itself, with a response inspection that
	// succeeded. Nothing is left to release.
	taken bool
	once  sync.Once
	// done ends the response phase: the engine's transaction is released and the slot freed.
	// It runs once, whoever calls it first: the response inspection, or the end of the request.
	done func()
}

// finish runs done once. Safe on a nil state.
func (st *wafResponseState) finish() {
	if st != nil && st.done != nil {
		st.once.Do(st.done)
	}
}

// wafResponseLimit is how many requests may hold a kept transaction at once. Read from the
// plugin on every admission (an atomic load), not at Apply: the plugin starts, and restarts
// with another budget, between tables.
func (s *Server) wafResponseLimit() int64 {
	if cw, ok := s.cfg.WAF.(wafResponseCapacityReporter); ok {
		if c := cw.ResponseCapacity(); c > 0 {
			return int64(min(c, 4096))
		}
	}
	return wafResponseDefault
}

// WAFResponseStats is the response-inspection admission: Held requests are between their
// request inspection and their response headers, of at most Capacity. Overflow counts the
// requests that found no room, since the process started: refused with 503 when their profile
// fails closed, otherwise forwarded with their request inspected and their response not.
type WAFResponseStats struct {
	Held, Capacity int64
	Overflow       uint64
}

// WAFResponse returns the response-inspection admission counters (also on /_berth/metrics).
func (s *Server) WAFResponse() WAFResponseStats {
	return WAFResponseStats{Held: s.wafResponseHeld.Load(), Capacity: s.wafResponseLimit(), Overflow: s.wafResponseOverflow.Load()}
}

var errWAFBlocked = errors.New("WAF response blocked")
var errWAFUnavailable = errors.New("WAF response inspection unavailable")

// bodyReceiveTimeout bounds how long inspectWAF waits to buffer the inspected body prefix from
// the client. This is deliberately independent of the profile's (short, 10-500 ms) inspection
// timeout: that budgets the engine call, not however long the client takes to upload. A slow
// client must still not hold the buffer forever, so this is generous but bounded.
const bodyReceiveTimeout = 5 * time.Second

// receiveBody reads the body of a request the edge answers itself, within bodyReceiveTimeout: a
// client that stalls must not keep what the request holds. A longer body comes back with more
// than limit bytes.
func receiveBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(bodyReceiveTimeout)) // not every writer has deadlines
	b, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err == nil && int64(len(b)) <= limit {
		// Otherwise it stays: the server reads the rest of a body before it sends the answer.
		_ = controller.SetReadDeadline(time.Time{})
	}
	return b, err
}

// WAF is an out-of-process inspector. Edge never imports the engine.
type WAF interface {
	Configure(context.Context, []core.WAFProfile) error
	Inspect(context.Context, wafwire.Request) (wafwire.Verdict, error)
	Event(core.WAFEvent)
}

const (
	// wafBufferingMax bounds the requests whose body prefix is being received for inspection
	// (at the largest body limit, 1 MiB each).
	wafBufferingMax = 256
	// wafBufferingOrgMax is one organization's share of them: its slow uploads leave a quarter
	// to the other organizations on the node.
	wafBufferingOrgMax = wafBufferingMax * 3 / 4
	// wafQueueMax bounds requests waiting for an inspection slot when all engine slots are
	// busy. Waiters share the inspection timeout budget so short bursts queue briefly and get
	// inspected instead of immediately failing closed (503) or silently bypassing (fail-open).
	wafQueueMax = 256
	// wafPerKiB is the inspection time allowed per KiB of body on top of the configured
	// timeout: an inspection takes ~3 ms per KiB of JSON on a slow shared 2 vCPU node at paranoia
	// level 1, and shares the CPU with the others.
	wafPerKiB = 20 * time.Millisecond
)

// wafInspectBudget computes the inspection timeout budget for a request with bodyBytes of
// inspected body, rounding fractional KiB up so small multi-KiB JSON bodies do not time out.
func wafInspectBudget(timeoutMS, bodyBytes int) time.Duration {
	kib := 0
	if bodyBytes > 0 {
		kib = (bodyBytes + 1023) / 1024
	}
	return time.Duration(timeoutMS)*time.Millisecond + time.Duration(kib)*wafPerKiB
}

// wafSlotLimit returns how many concurrent request inspections the edge will admit to the
// engine. Read from the plugin on admission (an atomic load) so capacity stays aligned even if
// the plugin starts or restarts with a new CPU budget between Apply calls.
func (s *Server) wafSlotLimit() int64 {
	if cw, ok := s.cfg.WAF.(wafCapacityReporter); ok {
		if c := cw.Capacity(); c > 0 {
			return int64(min(max(c, 1), 1024))
		}
	}
	return max(s.wafCapacity.Load(), 1)
}

// WAFQueueStats reports request-phase WAF inspection slot utilization and queue rejections.
type WAFQueueStats struct {
	InFlight, Capacity, Queued int64
	RejectedFull               uint64
	RejectedTimeout            uint64
	RejectedCanceled           uint64 // the client left while its request waited
	RejectedBuffering          uint64
}

// WAFQueue returns the current request-phase WAF admission counters (also on /_berth/metrics).
func (s *Server) WAFQueue() WAFQueueStats {
	return WAFQueueStats{
		InFlight:         s.wafSlots.inFlight.Load(),
		Capacity:         s.wafSlotLimit(),
		Queued:           s.wafSlots.queued.Load() + s.wafLarge.queued.Load(),
		RejectedFull:     s.wafSlots.full.Load() + s.wafLarge.full.Load(),
		RejectedTimeout:  s.wafSlots.timeout.Load() + s.wafLarge.timeout.Load(),
		RejectedCanceled: s.wafSlots.canceled.Load() + s.wafLarge.canceled.Load(),

		RejectedBuffering: s.wafBufferingRefused.Load(),
	}
}

func (s *Server) setWAFCapacity(c int64) {
	s.wafCapacity.Store(max(c, 1))
	s.wafSlots.wake()
	s.wafLarge.wake()
}

// wafLargeBody is the inspected size from which a body counts as large. It takes some ten
// milliseconds of CPU on a slow node.
const wafLargeBody = 4 << 10

// wafLargeLimit is how many large bodies are inspected at once: all places but one, so small
// requests pass next to them instead of waiting behind them.
func (s *Server) wafLargeLimit() int64 { return max(s.wafSlotLimit()-1, 1) }

// acquireWAFSlot reserves one of the engine's slots for a request with body inspected bytes. It
// returns how to give it back, or why there is none (core.WAFOutcome*).
func (s *Server) acquireWAFSlot(ctx context.Context, client netip.Addr, body int) (release func(), refused string) {
	line := wafClient(client)
	if body < wafLargeBody {
		if refused = s.wafSlots.acquire(ctx, line); refused != "" {
			return nil, refused
		}
		return s.wafSlots.release, ""
	}
	if refused = s.wafLarge.acquire(ctx, line); refused != "" {
		return nil, refused
	}
	if refused = s.wafSlots.acquire(ctx, line); refused != "" {
		s.wafLarge.release()
		return nil, refused
	}
	return func() {
		s.wafSlots.release()
		s.wafLarge.release()
	}, ""
}

// wafNeedsHeaderStrip reports (with 0 allocations) whether h contains any Berth gate cookie
// or sandbox token header that must be stripped before sending headers to the WAF engine.
func wafNeedsHeaderStrip(h http.Header, e *hostEntry) bool {
	if vals := h["Cookie"]; len(vals) > 0 {
		for _, line := range vals {
			for part := range strings.SplitSeq(line, ";") {
				p := strings.TrimSpace(part)
				if p == "" {
					continue
				}
				name, _, _ := strings.Cut(p, "=")
				if isBerthCookie(strings.TrimSpace(name)) {
					return true
				}
			}
		}
	}
	checkSandboxAuth := e != nil && e.cfg.GetSandboxTokenHash() != ""
	for k, vals := range h {
		if equalFoldDash(k, "x-berth-sandbox-token") {
			return true
		}
		if checkSandboxAuth && strings.EqualFold(k, "Authorization") {
			for _, val := range vals {
				tok := bearerToken(val)
				if tok != "" && (matchSandboxToken(e, tok) || strings.HasPrefix(tok, "bsx_")) {
					return true
				}
			}
		}
	}
	return false
}

// readBoundedBody reads at most limit+1 bytes from r using a pre-sized buffer (bounded to
// avoid untrusted Content-Length OOM amplification) to avoid io.ReadAll's repeated doublings.
func readBoundedBody(r io.Reader, limit, contentLength int64) ([]byte, error) {
	maxRead := limit + 1
	initCap := int64(512)
	if contentLength > 0 {
		initCap = min(contentLength, maxRead, 64<<10)
	} else if maxRead < initCap {
		initCap = maxRead
	}
	buf := make([]byte, 0, initCap)
	for int64(len(buf)) < maxRead {
		if len(buf) == cap(buf) {
			newCap := min(int64(cap(buf))*2, maxRead)
			if newCap <= int64(cap(buf)) {
				newCap = maxRead
			}
			grown := make([]byte, len(buf), newCap)
			copy(grown, buf)
			buf = grown
		}
		rem := int(min(int64(cap(buf)-len(buf)), maxRead-int64(len(buf))))
		n, err := r.Read(buf[len(buf) : len(buf)+rem])
		buf = buf[:len(buf)+n]
		if err != nil {
			if err == io.EOF {
				return buf, nil
			}
			return buf, err
		}
	}
	return buf, nil
}

func wafResponseOf(r *http.Request) *wafResponseState {
	if st := reqStateOf(r); st != nil {
		if st.hasWAFResp {
			return &st.wafResp
		}
		return nil
	}
	state, _ := r.Context().Value(wafResponseKey{}).(*wafResponseState)
	return state
}

func (s *Server) inspectWAF(w http.ResponseWriter, r *http.Request, e *hostEntry, rid string) bool {
	p := e.waf
	if p == nil && e.wafBroken && !e.cfg.GetWake() {
		// The profile was rejected and asked for fail_closed: no inspection is possible, so
		// no request is served.
		errorpage.Write(w, r, errorpage.Page{Kind: errorpage.WAFUnavailable, RequestID: rid})
		return false
	}
	if p == nil || e.cfg.GetWake() {
		return true
	}
	// Every way out below that did not end in a custom rule's block goes through sample once.
	clientAddr, trustedCF := resolveAddr(r, &e.wafIP)
	source, peer := clientSource(r, e, clientAddr, trustedCF)
	sample := wafSample{outcome: core.WAFOutcomeOK, source: source}
	if st := reqStateOf(r); st != nil {
		sample.gateway = st.gatewayResult
	}
	record := func() {
		s.wafHealth.add(healthKey{e.cfg.GetOrgId(), e.cfg.GetEnvId(), e.cfg.GetServiceId()}, sample, s.cfg.Now())
	}
	unavailable := func(outcome string) bool {
		if r.Context().Err() != nil {
			outcome = core.WAFOutcomeCanceled // whatever failed, it failed because of that
		}
		sample.outcome = outcome
		// A client that left got neither an answer nor an uninspected way in.
		gone := outcome == core.WAFOutcomeCanceled
		sample.passed, sample.refused = !gone && !p.FailClosed, !gone && p.FailClosed
		record()
		if !p.FailClosed {
			return true
		}
		errorpage.Write(w, r, errorpage.Page{Kind: errorpage.WAFUnavailable, RequestID: rid})
		return false
	}
	origin := wafOrigin{source: source, peer: peer}
	clientIP := ""
	if clientAddr.IsValid() {
		clientIP = clientAddr.String()
	}
	// Custom rules come first: before the body is buffered, before an inspection slot is taken,
	// and before the plugin is even asked, so they hold when it is down (fail-open) and a
	// blocked request costs the engine nothing.
	var ruleCodes []int
	if e.rules != nil {
		res := s.evalWAFRules(r, e, clientAddr)
		ruleCodes = res.codes
		if st := reqStateOf(r); st != nil {
			st.det.rateLimited = res.overRate
		}
		if res.blocked {
			s.wafRuleEvent(r, e, rid, clientIP, "block", ruleCodes, nil, origin)
			if res.retryAfter > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(res.retryAfter))
				errorpage.Write(w, r, errorpage.Page{Kind: errorpage.WAFRateLimited, RequestID: rid})
				return false
			}
			errorpage.Write(w, r, errorpage.Page{Kind: errorpage.WAFBlocked, RequestID: rid})
			return false
		}
	}
	if s.cfg.WAF == nil {
		return unavailable(core.WAFOutcomeNoEngine)
	}
	// A verified gateway's own headers are as good as its signature.
	if p.ClientIP.Mode == "cloudflare" && !trustedCF && source != core.WAFSourceGateway {
		r.Header.Del("CF-Connecting-IP")
		invalidateClientIPCache(r)
	}
	hdrs := r.Header
	if wafNeedsHeaderStrip(hdrs, e) {
		hdrs = r.Header.Clone()
		// The WAF has no reason to see gate credentials, share tokens, or sandbox preview tokens.
		stripGateCookiesHeader(hdrs)
		stripSandboxTokenHeader(hdrs)
		stripSandboxAuthHeader(hdrs, e)
	}
	uri := r.URL.EscapedPath()
	if query := cutTokenParams(r.URL.RawQuery); query != "" {
		uri += "?" + query
	}
	req := wafwire.Request{ProfileID: p.ID, RequestID: rid, Method: r.Method, URI: uri, Protocol: r.Proto, Host: r.Host, ClientIP: clientIP, Headers: hdrs}
	// Only acquire a body-buffering slot and touch read deadlines when the request actually
	// carries a body: GET/HEAD/empty requests use http.NoBody, and leaving r.Body untouched
	// preserves pool.go's failover retry eligibility while avoiding two deadline syscalls.
	if r.Body != nil && r.Body != http.NoBody && p.BodyLimitKB > 0 {
		// Two bounds. Buffering body prefixes is bounded by memory, with room for slow uploads: a
		// client that trickles its body holds a buffer, never an inspection slot. Inspection is
		// bounded by the engine's slots and admitted only once the body is here (below), so two
		// slow uploads cannot leave every other request of the node uninspected.
		org := e.cfg.GetOrgId()
		if !s.beginWAFBuffering(org) {
			return unavailable(core.WAFOutcomeBufferFull)
		}
		// Buffering the body prefix gets its own generous, bounded deadline so a slow upload
		// cannot hold the buffer forever, but also cannot eat into the inspection timeout below:
		// the two are unrelated budgets. A failed deadline setup is handled safely.
		controller := http.NewResponseController(w)
		if err := controller.SetReadDeadline(time.Now().Add(bodyReceiveTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			s.endWAFBuffering(org)
			return unavailable(core.WAFOutcomeError)
		}
		saved, err := readBoundedBody(r.Body, int64(p.BodyLimitKB*1024), r.ContentLength)
		if err == nil {
			// Otherwise it stays, and the server closes the connection. For Go a read that ran out
			// of time ends the connection's context: with the deadline cleared, the server read the
			// rest of the body and kept the connection, and every later request on it (the ingress
			// shares them among all sites) arrived as if its client had already left.
			_ = controller.SetReadDeadline(time.Time{})
		}
		s.endWAFBuffering(org)
		original := r.Body
		r.Body = &replayedBody{Reader: io.MultiReader(bytes.NewReader(saved), original), Closer: original}
		if err != nil {
			sample.outcome, sample.body, sample.refused = core.WAFOutcomeBodyTimeout, len(saved), true
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				sample.outcome, sample.refused = core.WAFOutcomeCanceled, false // the upload broke off
			}
			record()
			if r.ProtoMajor == 1 {
				w.Header().Set("Connection", "close")
			}
			http.Error(w, "request body unavailable", http.StatusRequestTimeout)
			return false
		}
		req.Truncated = len(saved) > p.BodyLimitKB*1024
		req.Body = saved[:min(len(saved), p.BodyLimitKB*1024)]
		if req.Truncated {
			sample.outcome = core.WAFOutcomePartial // unless it gets no inspection at all
		}
	}
	var key wafRequestKey
	remember := !p.ResponseHeaders && !clientAddr.IsLoopback()
	if remember {
		// Not with response inspection: the engine must know the request then.
		key = wafKey(&req)
		if v, ok := s.wafKnown.get(key, s.cfg.Now()); ok {
			if c, ok := s.cfg.WAF.(wafVerdictCounter); ok {
				c.CountKnownVerdict(v.Action)
			}
			sample.body = len(req.Body)
			record()
			return s.applyVerdict(w, r, e, rid, v, ruleCodes, clientIP, origin)
		}
	}
	// The inspection timeout starts only now, so it budgets the slot wait + engine call alone
	// rather than however long the client took to upload the body prefix above. Inspecting a
	// body takes time in proportion to its size, so the configured timeout is the budget of a
	// request without one and each KiB (rounded up) adds wafPerKiB to it.
	budget := wafInspectBudget(p.TimeoutMS, len(req.Body))
	ctx, cancel := context.WithTimeout(r.Context(), budget)
	defer cancel()
	sample.body, sample.timed = len(req.Body), true
	began := time.Now()
	// Capacity is kept aligned with the plugin's advertised slot count (see Apply). Bursts
	// above capacity wait briefly in a bounded queue, client by client, up to the inspection budget instead
	// of immediately rejecting or silently bypassing under fail-open.
	release, refused := s.acquireWAFSlot(ctx, clientAddr, len(req.Body))
	sample.wait = time.Since(began)
	sample.total = sample.wait
	if refused != "" {
		return unavailable(refused)
	}
	defer release()
	org, size := e.cfg.GetOrgId(), len(req.Body)+headerBytes(uri, hdrs)
	if !s.wafCost.fits(org, size, sample.wait, budget) {
		// It would use the engine until its time is over and come to no verdict, and so would the
		// next one in the queue: an overloaded engine was busy all the time and finished nothing.
		return unavailable(core.WAFOutcomeQueueTimeout)
	}
	started := time.Now()
	state := wafResponseOf(r)
	if state != nil {
		// The engine keeps this request's transaction until its response headers arrive, and
		// keeps a bounded number of them. The edge counts them itself and never sends the
		// engine one more than it keeps: the engine used to refuse it after inspecting the
		// request, and the verdict (and its event) was lost with the refusal. Taken here, once
		// the body has arrived, so slow uploads hold none.
		if s.wafResponseHeld.Add(1) > s.wafResponseLimit() {
			s.wafResponseHeld.Add(-1)
			s.wafResponseOverflow.Add(1)
			// At most one line a minute: this is the path of a node at its limit.
			if now, last := time.Now().Unix(), s.wafResponseWarned.Load(); now-last >= 60 && s.wafResponseWarned.CompareAndSwap(last, now) {
				s.log.Warn("edge: WAF response inspection is at capacity; requests beyond it follow their failure policy",
					"host", e.cfg.GetHost(), "fail_closed", p.FailClosed, "capacity", s.wafResponseLimit())
			}
			if p.FailClosed {
				// Refused before the application sees the request, not after it has run.
				return unavailable(core.WAFOutcomeQueueFull)
			}
			// Fail-open: the request is still inspected and its verdict enforced; only its
			// response goes uninspected (state.ready stays false), and that is counted above.
			state = nil
		} else {
			state.held = true
			req.Transaction = state.token
		}
	}
	v, err := s.cfg.WAF.Inspect(ctx, req)
	sample.total = time.Since(began)
	if v.Timing != nil {
		sample.wait += time.Duration(v.Timing.WaitUS) * time.Microsecond
		sample.run, sample.ran = time.Duration(v.Timing.RunUS)*time.Microsecond, true
	}
	if err == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		took := time.Since(started)
		if sample.ran {
			took = sample.run // without the way there and the wait for a slot
		}
		s.wafCost.add(org, size, took)
	}
	if err != nil {
		outcome := wafwire.Outcome(ctx, err)
		if outcome == core.WAFOutcomeEngineRun {
			if c, ok := s.cfg.WAF.(wafReloader); ok && c.Reloading(began) {
				outcome = core.WAFOutcomeReload
			}
		}
		return unavailable(outcome)
	}
	record()
	if state != nil {
		state.ready = true
	}
	if remember {
		s.wafKnown.put(key, v, s.cfg.Now())
	}
	return s.applyVerdict(w, r, e, rid, v, ruleCodes, clientIP, origin)
}

// applyVerdict does what the engine's verdict means for the request: false when it was answered.
func (s *Server) applyVerdict(w http.ResponseWriter, r *http.Request, e *hostEntry, rid string, v wafwire.Verdict, ruleCodes []int, clientIP string, origin wafOrigin) bool {
	p := e.waf
	if st := reqStateOf(r); st != nil && v.Action != "allow" {
		// A match alone is not a signal: the request must be refused as well (signalOf), so a
		// post that merely quotes SQL and succeeds never counts against its author.
		if i := slices.IndexFunc(v.Matches, func(m core.WAFMatch) bool { return detectedCRS(m.RuleID) }); i >= 0 {
			st.det.crs, st.det.class = true, crsClass(v.Matches[i].RuleID)
		}
		st.det.ssrf = slices.ContainsFunc(v.Matches, func(m core.WAFMatch) bool { return core.WAFSSRFSignal(m.RuleID) })
		st.det.wafRefused = v.Action == "block" && p.Block
	}
	if len(ruleCodes) > 0 && v.Action == "allow" {
		// Rule hits in log mode on a request the engine let through: the plugin counted nothing.
		s.countWAFRuleHit("log")
		v.Action = "log"
	}
	if v.Action == "log" || v.Action == "block" {
		// Paths and parameter names may themselves carry secrets; only fixed rule IDs leave the node.
		s.wafRuleEvent(r, e, rid, clientIP, v.Action, ruleCodes, v.Matches, origin)
	}
	if v.Action == "block" && p.Block {
		errorpage.Write(w, r, errorpage.Page{Kind: errorpage.WAFBlocked, RequestID: rid})
		return false
	}
	return true
}

// wafReloader is an optional capability of the WAF: whether the engine compiled rules at some time
// since began. It does so with the CPU the inspections need.
type wafReloader interface{ Reloading(began time.Time) bool }

// beginWAFBuffering admits one more request of org to receive its body prefix.
func (s *Server) beginWAFBuffering(org string) bool {
	s.wafBufferMu.Lock()
	defer s.wafBufferMu.Unlock()
	if s.wafBuffering.Load() >= wafBufferingMax || s.wafBufferingOrgs[org] >= wafBufferingOrgMax {
		s.wafBufferingRefused.Add(1)
		return false
	}
	if s.wafBufferingOrgs == nil {
		s.wafBufferingOrgs = map[string]int{}
	}
	s.wafBufferingOrgs[org]++
	s.wafBuffering.Add(1)
	return true
}

func (s *Server) endWAFBuffering(org string) {
	s.wafBufferMu.Lock()
	defer s.wafBufferMu.Unlock()
	if s.wafBufferingOrgs[org]--; s.wafBufferingOrgs[org] <= 0 {
		delete(s.wafBufferingOrgs, org)
	}
	s.wafBuffering.Add(-1)
}

// wafRuleCounter is an optional capability of the WAF: counting a hit the edge itself judged
// (custom rules), so the node's blocked and logged totals include them. Implemented by
// *wafplugin.Manager.
type wafRuleCounter interface{ CountRuleHit(action string) }

func (s *Server) countWAFRuleHit(action string) {
	if c, ok := s.cfg.WAF.(wafRuleCounter); ok {
		c.CountRuleHit(action)
	}
}

// evalWAFRules runs the host's custom rules against the request.
func (s *Server) evalWAFRules(r *http.Request, e *hostEntry, clientAddr netip.Addr) wafRuleResult {
	q := wafRuleRequest{method: r.Method, userAgent: r.UserAgent(), rawPath: r.URL.EscapedPath()}
	if clientAddr.IsValid() {
		q.ip = clientAddr.Unmap()
	}
	if e.rules.needsCountry && q.ip.IsValid() && s.cfg.Geo != nil {
		q.country = s.cfg.Geo.Country(q.ip)
	}
	return e.rules.eval(&q, e.waf.Block, s.wafRate, e.rateScope)
}

// wafRuleEvent reports a request's WAF hits as one event: the custom rules' codes first, then
// the engine's matches. Of the request itself only the fields of wafOrigin.fill leave the node.
func (s *Server) wafRuleEvent(r *http.Request, e *hostEntry, rid, clientIP, action string, codes []int, engine []core.WAFMatch, origin wafOrigin) {
	if action == "block" && len(engine) == 0 {
		// Blocked by a rule alone: the engine never saw the request, so count it here.
		s.countWAFRuleHit("block")
	}
	if s.cfg.WAF == nil {
		return
	}
	matches := make([]core.WAFMatch, 0, min(len(codes)+len(engine), 32))
	for _, c := range codes {
		matches = append(matches, core.WAFMatch{RuleID: c})
	}
	matches = append(matches, engine...)
	if len(matches) > 32 {
		matches = matches[:32]
	}
	ev := core.WAFEvent{At: s.cfg.Now().UTC(), RequestID: rid, OrgID: e.cfg.GetOrgId(), EnvironmentID: e.cfg.GetEnvId(), ServiceID: e.cfg.GetServiceId(), Host: e.cfg.GetHost(), Method: methodName(r.Method), ClientIP: clientIP, Action: action, Matches: matches}
	origin.fill(&ev, r)
	s.cfg.WAF.Event(ev)
}

// wafOrigin is where a request came from.
type wafOrigin struct {
	source string
	peer   netip.Addr
}

// fill adds what an event says about the request besides the rules: never its path, query, header
// values or body, which may carry secrets, but the path's shape, the media type and the IDs that
// find it in the application's log.
func (o wafOrigin) fill(ev *core.WAFEvent, r *http.Request) {
	ev.Source = o.source
	if o.peer.IsValid() {
		ev.PeerIP = o.peer.String()
	}
	ev.Route = routeTemplate(r.URL.Path)
	ev.ContentType = core.WAFMediaType(r.Header.Get("Content-Type"))
	ev.ClientRequestID = core.WAFCorrelationID(r.Header.Get("X-Request-Id"))
	ev.TraceID = core.WAFTraceID(r.Header.Get("Traceparent"))
}

// routeWord is a path segment that reads like a route's name: letters, with a few digits at the
// end (v2, oauth2), a dot in front (.env) or an extension.
var routeWord = regexp.MustCompile(`^\.?[A-Za-z][A-Za-z_-]{0,23}[0-9]{0,2}(\.[A-Za-z][A-Za-z0-9]{0,4})?$`)

// routeNames are segments after which comes a name or a token, whatever it looks like.
var routeNames = map[string]bool{"u": true, "user": true, "users": true, "profile": true, "profiles": true, "member": true, "members": true, "account": true, "accounts": true, "customer": true, "customers": true,
	"invite": true, "invites": true, "invitation": true, "invitations": true, "reset": true, "reset-password": true, "verify": true, "confirm": true, "activate": true, "unsubscribe": true,
	"token": true, "tokens": true, "share": true, "shared": true, "s": true, "magic": true, "session": true, "sessions": true, "key": true, "keys": true, "secret": true, "secrets": true, "email": true}

// routeTemplate is a path with every segment that is not such a word, or that names someone,
// replaced by ":id", and no more than six of them. It is a shape to recognize a route by and no
// promise: a word alone cannot tell a route from a secret made of words.
func routeTemplate(p string) string {
	var b strings.Builder
	p = strings.Trim(p, "/")
	before := ""
	for n := 0; p != ""; n++ {
		if n == 6 {
			b.WriteString("/...")
			break
		}
		seg, rest, _ := strings.Cut(p, "/")
		p = strings.TrimLeft(rest, "/")
		named := routeNames[before]
		before = strings.ToLower(seg)
		if named || len(seg) > 32 || !routeWord.MatchString(seg) || mixedCase(seg) || tokenLike(seg) {
			seg = ":id"
		}
		b.WriteString("/" + seg)
	}
	if b.Len() == 0 {
		return "/"
	}
	return b.String()
}

// tokenLike: six or more capitals and nothing else, or ten letters in a row with hardly a vowel.
func tokenLike(s string) bool {
	if len(s) >= 6 && strings.ToUpper(s) == s {
		return true
	}
	run, vowels := 0, 0
	for i := 0; i < len(s) && s[i] != '.'; i++ {
		switch c := s[i] | 0x20; {
		case c < 'a' || c > 'z':
			run, vowels = 0, 0
			continue
		case strings.IndexByte("aeiouy", c) >= 0:
			vowels++
		}
		if run++; run >= 10 && vowels*5 < run {
			return true
		}
	}
	return false
}

// mixedCase: a name changes from small to capital letters once or twice (getUserName), a token
// all the time.
func mixedCase(s string) bool {
	n := 0
	for i := 1; i < len(s); i++ {
		if s[i-1] >= 'a' && s[i-1] <= 'z' && s[i] >= 'A' && s[i] <= 'Z' {
			n++
		}
	}
	return n > 2
}

type replayedBody struct {
	io.Reader
	io.Closer
}

func decodeWAF(b []byte) (*core.WAFProfile, error) {
	if len(b) == 0 {
		return nil, nil
	}
	if len(b) > core.WAFMaxProfileBytes {
		return nil, errors.New("WAF profile too large")
	}
	var p core.WAFProfile
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, errors.New("invalid WAF profile")
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

// wafFailClosedHint reads only the fail_closed field of a profile decodeWAF rejected, so a
// host whose profile this agent cannot use (too large, a newer panel) still gets the failure
// policy it asked for. The field is found without decoding the rest, which may be what is
// wrong; a body that does not parse at all is treated as fail-open, as before.
func wafFailClosedHint(b []byte) bool {
	var h struct {
		FailClosed bool `json:"fail_closed"`
	}
	return json.Unmarshal(b, &h) == nil && h.FailClosed
}

// The lifetime follows the upstream request; a ten-minute engine lease is a crash cleanup bound.
func (s *Server) prepareWAFResponse(r *http.Request, e *hostEntry) (*http.Request, func()) {
	p := e.waf
	if p == nil || !p.ResponseHeaders || e.cfg.GetWake() {
		return r, func() {}
	}
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return r, func() {}
	}
	var state *wafResponseState
	if st := reqStateOf(r); st != nil {
		st.wafResp = wafResponseState{token: hex.EncodeToString(b[:])}
		st.hasWAFResp = true
		state = &st.wafResp
	} else {
		state = &wafResponseState{token: hex.EncodeToString(b[:])}
		r = r.WithContext(context.WithValue(r.Context(), wafResponseKey{}, state))
	}
	state.done = func() {
		// Only a transaction the engine still keeps is released: one never sent (the response
		// phase was at capacity, or the request inspection did not get that far) and one the
		// engine ended with its response inspection need no call. This runs before the
		// response headers go out, so a call that is not needed is one the client waits for.
		if state.held {
			if !state.taken {
				rel := wafwire.Release{Transaction: state.token, ProfileID: p.ID}
				timeout := time.Duration(p.TimeoutMS) * time.Millisecond
				if ar, ok := s.cfg.WAF.(asyncWAFReleaser); ok {
					if ar.ReleaseAsync(rel, timeout, func() { s.wafResponseHeld.Add(-1) }) {
						return
					}
				}
				if inspector, ok := s.cfg.WAF.(responseWAF); ok {
					ctx, cancel := context.WithTimeout(context.Background(), timeout)
					defer cancel()
					inspector.Release(ctx, rel)
				}
			}
			s.wafResponseHeld.Add(-1)
		}
	}
	return r, state.finish
}
func (s *Server) inspectWAFResponse(r *http.Request, resp *http.Response, e *hostEntry, rid string) error {
	p := e.waf
	state := wafResponseOf(r)
	// The response phase ends with this call, inspected or not: the transaction is released
	// here, not when the response body ends. A WebSocket (101), a download or an event stream
	// used to keep one for as long as the connection lived, and that many long connections
	// left the whole node without response inspection.
	defer state.finish()
	if p == nil || !p.ResponseHeaders || e.cfg.GetWake() || resp.StatusCode == 101 {
		return nil
	}
	unavailable := func() error {
		if p.FailClosed {
			return errWAFUnavailable
		}
		return nil
	}
	inspector, ok := s.cfg.WAF.(responseWAF)
	if !ok || state == nil || !state.ready {
		return unavailable()
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(p.TimeoutMS)*time.Millisecond)
	defer cancel()
	v, err := inspector.InspectResponse(ctx, wafwire.Response{Transaction: state.token, ProfileID: p.ID, Status: resp.StatusCode, Protocol: resp.Proto, Headers: resp.Header.Clone()})
	if err != nil {
		return unavailable()
	}
	state.taken = true
	if v.Action == "log" || v.Action == "block" {
		ip, _ := resolveClientIP(r, &e.wafIP)
		client, cf := resolveAddr(r, &e.wafIP)
		source, peer := clientSource(r, e, client, cf)
		ev := core.WAFEvent{At: s.cfg.Now().UTC(), RequestID: rid, OrgID: e.cfg.GetOrgId(), EnvironmentID: e.cfg.GetEnvId(), ServiceID: e.cfg.GetServiceId(), Host: e.cfg.GetHost(), Method: methodName(r.Method), ClientIP: ip, Action: v.Action, Matches: v.Matches}
		wafOrigin{source: source, peer: peer}.fill(&ev, r)
		s.cfg.WAF.Event(ev)
	}
	if v.Action == "block" && p.Block {
		return errWAFBlocked
	}
	return nil
}
