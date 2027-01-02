package edge

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/signing"
)

// Security events from applications (docs/WAF.md "Events from the application"). The application
// signs what it reports with its environment's key. An event is one more signal about a client of
// that environment and no other; it counts once on every node, however often and wherever it is
// sent again.

const maxWaitingEvents = 1000 // for the panel

// What became of an event; refused is a whole request without a valid signature or form.
const (
	appEventCounted = iota
	appEventRepeated
	appEventIgnored
	appEventLimited
	appEventRefused
	appEventKinds
)

var appEventResults = [appEventKinds]string{"counted", "repeated", "ignored", "limited", "refused"}

type appEvents struct {
	mu   sync.Mutex
	seed maphash.Seed
	// start: what was signed before it may have been counted by the process before this one,
	// whose memory of it is gone.
	start   time.Time
	envs    map[string]*appEventEnv
	waiting []core.WAFAppEventReport
	dropped atomic.Uint64
	results [appEventKinds]atomic.Uint64
}

type appEventEnv struct {
	seen map[uint64]int64 // hashed event ID -> unix second from which it cannot be replayed
	keys map[string]*eventAllowance
}

type eventAllowance struct {
	left float64
	at   time.Time
}

func (a *appEvents) init(now time.Time) {
	a.seed, a.start, a.envs = maphash.MakeSeed(), now, map[string]*appEventEnv{}
}

// env returns an environment's state. The caller holds mu.
func (a *appEvents) env(h *hostDetect) *appEventEnv {
	k := h.org + "/" + h.scope.env
	e := a.envs[k]
	if e == nil {
		e = &appEventEnv{seen: map[uint64]int64{}, keys: map[string]*eventAllowance{}}
		a.envs[k] = e
	}
	return e
}

// allow takes n events from a key's allowance.
func (a *appEvents) allow(h *hostDetect, key string, n int, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.env(h)
	l := e.keys[key]
	if l == nil {
		l = &eventAllowance{left: core.WAFEventBurst, at: now}
		e.keys[key] = l
	}
	if d := now.Sub(l.at); d > 0 {
		l.left, l.at = min(l.left+d.Seconds()*core.WAFEventRate, core.WAFEventBurst), now
	}
	if l.left < float64(n) {
		return false
	}
	l.left -= float64(n)
	return true
}

// claim remembers an event ID until neither its signature nor its own time would be accepted any
// more. ok is false when there is no room: counting an event that could be replayed is worse than
// refusing it.
func (a *appEvents) claim(h *hostDetect, ev core.WAFAppEvent, signed, now time.Time) (first, ok bool) {
	until := signed
	if ev.At.After(until) {
		until = ev.At
	}
	until = until.Add(core.WAFEventTolerance)
	// Another node's clock must not make this one forget at once, or remember for ever.
	if lo := now.Add(time.Minute); until.Before(lo) {
		until = lo
	} else if hi := now.Add(2*core.WAFEventTolerance + time.Minute); until.After(hi) {
		until = hi
	}
	id := maphash.String(a.seed, ev.ID)
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.env(h)
	if end, seen := e.seen[id]; seen && end >= now.Unix() {
		return false, true
	}
	if len(e.seen) >= core.WAFEventIDsPerEnv {
		e.forget(now)
		if len(e.seen) >= core.WAFEventIDsPerEnv {
			return false, false
		}
	}
	e.seen[id] = until.Unix()
	return true, true
}

func (e *appEventEnv) forget(now time.Time) {
	for id, end := range e.seen {
		if end < now.Unix() {
			delete(e.seen, id)
		}
	}
}

func (a *appEvents) sweep(now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, e := range a.envs {
		e.forget(now)
		for id, l := range e.keys {
			if now.Sub(l.at) > time.Minute { // long full again
				delete(e.keys, id)
			}
		}
		if len(e.seen) == 0 && len(e.keys) == 0 {
			delete(a.envs, k)
		}
	}
}

func (a *appEvents) giveBack(rs []core.WAFAppEventReport) {
	if len(rs) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if over := len(a.waiting) + len(rs) - maxWaitingEvents; over > 0 {
		over = min(over, len(rs))
		rs = rs[over:]
		a.dropped.Add(uint64(over))
	}
	a.waiting = append(a.waiting, rs...)
}

// take drains what is due for the other nodes. An event they would find too old is dropped.
func (a *appEvents) take(now time.Time, limit int) (out []core.WAFAppEventReport) {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for ; n < len(a.waiting) && len(out) < limit; n++ {
		if now.Sub(a.waiting[n].SignedAt) > core.WAFEventTolerance {
			a.dropped.Add(1)
			continue
		}
		out = append(out, a.waiting[n])
	}
	if a.waiting = a.waiting[n:]; len(a.waiting) == 0 {
		a.waiting = nil
	}
	return out
}

// eventSignature reads the key ID and the time of a Berth-Signature header.
func eventSignature(header string) (key string, at time.Time, ok bool) {
	if len(header) > 1024 {
		return "", time.Time{}, false
	}
	for part := range strings.SplitSeq(header, ",") {
		switch k, v, _ := strings.Cut(strings.TrimSpace(part), "="); k {
		case "k":
			key = v
		case "t":
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return "", time.Time{}, false
			}
			at = time.Unix(n, 0)
		}
	}
	return key, at, key != "" && !at.IsZero()
}

// decodeAppEvents reads one event or a list of them, and refuses a field it does not know: the
// application must not send account data believing that it is used.
func decodeAppEvents(body []byte) ([]core.WAFAppEvent, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var evs []core.WAFAppEvent
	var err error
	if b := bytes.TrimLeft(body, " \t\r\n"); len(b) > 0 && b[0] == '[' {
		err = dec.Decode(&evs)
	} else {
		evs = make([]core.WAFAppEvent, 1)
		err = dec.Decode(&evs[0])
	}
	if err != nil {
		return nil, fmt.Errorf("not a security event: %s", strings.TrimPrefix(err.Error(), "json: "))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("one JSON value expected")
	}
	if len(evs) == 0 || len(evs) > core.WAFMaxEventsPerRequest {
		return nil, fmt.Errorf("1-%d events expected", core.WAFMaxEventsPerRequest)
	}
	for i, ev := range evs {
		if err := ev.Validate(); err != nil {
			return nil, fmt.Errorf("event %d: %s", i, strings.TrimSuffix(err.Error(), ": "+core.ErrInvalid.Error()))
		}
	}
	return evs, nil
}

// serveSecurityEvents takes POST /_berth/security-events. It is reached before the preview gate
// and the WAF: the signature is the authentication, and it is checked before anything is parsed.
func (s *Server) serveSecurityEvents(w http.ResponseWriter, r *http.Request, e *hostEntry) {
	h := e.detect
	if h == nil || len(h.eventKeys) == 0 {
		http.NotFound(w, r)
		return
	}
	a := &s.detect.events
	w.Header().Set("Cache-Control", "no-store")
	answer := func(status int, body map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	refuse := func(status int, code, message string) {
		a.results[appEventRefused].Add(1)
		answer(status, map[string]any{"error": map[string]string{"code": code, "message": message}})
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		refuse(http.StatusMethodNotAllowed, "method_not_allowed", "use POST")
		return
	}
	now := s.cfg.Now()
	header := r.Header.Get(signing.Header)
	key, signed, ok := eventSignature(header)
	secret := h.eventKeys[key]
	if !ok || secret == nil {
		refuse(http.StatusUnauthorized, "bad_signature", "the signature is missing, malformed or of an unknown key")
		return
	}
	// Seconds are all the header has: one signed in the second this process started is refused.
	if now.Sub(signed).Abs() > core.WAFEventTolerance || signed.Before(a.start) {
		refuse(http.StatusUnauthorized, "stale_signature", "the signature is too old or from the future; sign again")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, core.WAFMaxEventBody))
	if err != nil {
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			refuse(http.StatusRequestEntityTooLarge, "too_large", "the body is over 16 KiB")
		} else {
			refuse(http.StatusBadRequest, "invalid", "the body could not be read")
		}
		return
	}
	if signing.Verify(secret, header, body, now, core.WAFEventTolerance) != nil {
		refuse(http.StatusUnauthorized, "bad_signature", "the signature does not match the body")
		return
	}
	evs, err := decodeAppEvents(body)
	if err != nil {
		refuse(http.StatusBadRequest, "invalid", err.Error())
		return
	}
	limited := func() {
		a.results[appEventLimited].Add(uint64(len(evs)))
		w.Header().Set("Retry-After", "1")
		answer(http.StatusTooManyRequests, map[string]any{"error": map[string]string{"code": "rate_limited", "message": "too many events; send them again with the same ids"}})
	}
	if !a.allow(h, key, len(evs), now) {
		limited()
		return
	}
	ignored := 0
	var pass []core.WAFAppEventReport
	full := false
	for _, ev := range evs {
		switch s.takeAppEvent(h, e, ev, signed, now) {
		case appEventIgnored:
			ignored++
		case appEventLimited:
			full = true
		case appEventCounted:
			pass = append(pass, core.WAFAppEventReport{OrgID: h.org, EnvironmentID: h.scope.env, Host: e.cfg.GetHost(), SignedAt: signed.UTC(), Event: ev})
		}
	}
	if len(pass) > 0 {
		a.giveBack(pass)
		s.detect.reports.signal()
	}
	if full {
		limited()
		return
	}
	answer(http.StatusAccepted, map[string]any{"accepted": len(evs) - ignored, "ignored": ignored})
}

// takeAppEvent counts one verified event on this node, unless it has been counted already.
func (s *Server) takeAppEvent(h *hostDetect, e *hostEntry, ev core.WAFAppEvent, signed, now time.Time) (result int) {
	d := s.detect
	defer func() {
		if result != appEventLimited { // counted with its request
			d.events.results[result].Add(1)
		}
	}()
	addr, err := netip.ParseAddr(ev.ClientIP)
	if err != nil || now.Sub(ev.At).Abs() > core.WAFEventTolerance || h.eventsOff&ev.TypeBit() != 0 || h.weights[detApp] == 0 {
		return appEventIgnored
	}
	client, ok := judgeable(h, e, addr)
	if !ok {
		return appEventIgnored
	}
	first, ok := d.events.claim(h, ev, signed, now)
	if !ok {
		return appEventLimited
	}
	if !first {
		return appEventRepeated
	}
	d.signals[detApp].Add(1)
	if rep := d.score(h, client, detSignal{kind: detApp, units: uint16(ev.Units()), types: ev.TypeBit()}); rep != nil {
		rep.ServiceID, rep.Host = e.cfg.GetServiceId(), e.cfg.GetHost()
		d.report(h, rep, client)
	}
	return appEventCounted
}

// ApplyAppEvents counts events another node accepted. The client they are about may be attacking
// through this one. Repeating them changes nothing.
func (s *Server) ApplyAppEvents(b []byte) error {
	var rs []core.WAFAppEventReport
	if len(b) > core.WAFMaxEventsPayloadBytes {
		return errors.New("too many security events")
	}
	if err := json.Unmarshal(b, &rs); err != nil {
		return fmt.Errorf("security events: %w", err)
	}
	t, now := s.tab.Load(), s.cfg.Now()
	for _, r := range rs {
		e := t.hosts[strings.ToLower(r.Host)]
		if e == nil || e.detect == nil || e.detect.org != r.OrgID || e.detect.scope.env != r.EnvironmentID || r.Event.Validate() != nil {
			continue // not served here, or moved meanwhile
		}
		s.takeAppEvent(e.detect, e, r.Event, r.SignedAt, now)
	}
	return nil
}
