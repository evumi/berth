package edge

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"maps"
	"math/bits"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Attack detection (docs/WAF.md "Attack detection"): which clients of an environment behave like
// a scanner, judged from what the application and the WAF refused them over 1, 5, 15 and 60
// minutes and 24 hours. Everything here is in memory and local to the node; nothing on a request waits for
// the panel. Bans are in detect_bans.go.
//
// A client gets a record with its first signal, so ordinary visitors cost one lookup that finds
// nothing. Records are bounded for the node and for each environment: a flood of addresses
// against one environment pushes out that environment's own records, not its neighbours'.

const (
	detShards     = 64
	detMaxRecords = 32_768
	detMaxPerEnv  = 4_096
	detFineSlots  = 5  // of one minute
	detWideSlots  = 12 // of five minutes
	detDaySlots   = 8  // of three hours
	detDayMinutes = 180
	// detLimitHold is how long a client stays limited after it last scored enough for it.
	detLimitHold = 5 * time.Minute
	// detEpisodeGap is how many minutes without a signal end an episode: what comes after it is
	// reported anew although the day before still counts.
	detEpisodeGap = 180
	// detEvictSample bounds the work of making room: full shards are the sign of a flood.
	detEvictSample = 16
)

// The signals as indexes; routes has no count of its own. In the order of core.WAFSignals.
const (
	detCRS = iota
	detSSRF
	detProbe
	detMethod
	detRateLimited
	detAuth
	detNotFound
	detApp
	detRoutes
	detGroup
	detKinds
	detNone = -1
)

var detSpecs = core.WAFSignals()

// detWindows are the windows a client is judged over. The same score means less the longer it
// took to collect, so the thresholds rise a little with the window (percent).
var detWindows = [...]struct {
	minutes, slots, percent int
	strong                  int // percent of the limit score that must come from strong signals
	slot                    uint32
}{{1, 1, 90, core.WAFStrongPercent, 1}, {5, 5, 100, core.WAFStrongPercent, 1}, {15, 3, 110, core.WAFStrongPercent, 5},
	{60, 12, 115, core.WAFStrongPercent, 5}, {1440, 8, 130, core.WAFDayStrongPercent, detDayMinutes}}

type detBucket struct {
	slot     uint32 // the minute (or five minutes) it counts, since the epoch
	requests uint32
	refused  uint32
	counts   [detRoutes]uint16
	appUnits uint16 // what the application's events weigh; counts has their number
	appTypes uint8
	routes   uint64 // one bit per hashed route: undercounts when full, never overcounts
	targets  uint64 // the same for what content evidence was about: route and kind of attack
}

// detScope is an environment's share of the records. It outlives route updates.
type detScope struct {
	env     string
	records atomic.Int64
	// scripts: where the environment's applications serve scripts (/index.php, /wp-admin), which
	// scanners also try: see ordinaryHere.
	scripts scriptEvidence
}

type detKey struct {
	scope  *detScope
	client netip.Addr
}

type detRecord struct {
	fine [detFineSlots]detBucket
	wide [detWideSlots]detBucket
	// day is there from the first strong signal: most clients with a few errors never need it.
	day *[detDaySlots]detBucket
	// groupAt is the minute the client was last found in a group, 0 for never.
	groupAt uint32
	// The episode: set when the client reaches its first level, cleared when it calms down.
	id         string
	started    time.Time
	level      int8
	limitUntil time.Time
	// quietUntil: a ban was decided; until it is over nothing is judged (in observe mode this is
	// what keeps the client from being reported again and again).
	quietUntil time.Time
	seen       uint32 // minute of the last request
	signal     uint32 // minute of the last signal
	// The limited client's allowance, by minute.
	limitMinute, limitUsed uint32
	// The browser check's pages in pageMinute.
	pageMinute uint32
	pages      uint8
	// rev counts the states of the detection id.
	rev uint32
	// share is what the other nodes have not heard of: there from the first piece of evidence.
	share *detShare
}

type detShard struct {
	mu        sync.Mutex
	n         atomic.Int64 // len(records), readable without the lock
	records   map[detKey]*detRecord
	lastPurge uint32
}

type detector struct {
	now    func() time.Time
	seed   maphash.Seed
	shards [detShards]detShard

	perShard, perEnv int

	scopesMu sync.Mutex
	scopes   map[string]*detScope

	bans    banTable
	reports detReports
	events  appEvents
	groups  scanGroups
	tallies tallies

	overflow atomic.Uint64
	signals  [detKinds]atomic.Uint64
	levels   [2][4]atomic.Uint64 // [shadow][core.WAFLevelRank]
	limited  atomic.Uint64
	refused  atomic.Uint64
	blocked  atomic.Uint64 // by the block list
}

func newDetector(now func() time.Time) *detector {
	d := &detector{now: now, seed: maphash.MakeSeed(), perShard: detMaxRecords / detShards, perEnv: detMaxPerEnv, scopes: map[string]*detScope{}}
	for i := range d.shards {
		d.shards[i].records = map[detKey]*detRecord{}
	}
	d.bans.init()
	d.reports.init()
	d.events.init(now())
	d.tallies.init()
	return d
}

// hostDetect is an environment's compiled policy; its hosts share one.
type hostDetect struct {
	core.WAFDetectionProfile
	scope    *detScope
	org      string
	banScope string // the ID a ban of this environment is for
	enforce  bool
	weights  [detKinds]int
	allow    []netip.Prefix
	// Keys of the application's events by ID, and the types that are turned off.
	eventKeys map[string][]byte
	eventsOff uint8
}

// decodeDetection compiles a host's profile. Nil without an error: nothing to detect.
func (d *detector) decodeDetection(raw []byte, org, env, scope string) (*hostDetect, error) {
	if len(raw) == 0 || org == "" || env == "" {
		return nil, nil
	}
	if len(raw) > core.WAFMaxDetectionProfileBytes {
		return nil, fmt.Errorf("detection profile too large (%d bytes)", len(raw))
	}
	h := &hostDetect{org: org}
	if err := json.Unmarshal(raw, &h.WAFDetectionProfile); err != nil {
		return nil, err
	}
	h.WAFDetectionPolicy = h.WAFDetectionPolicy.Normalized()
	// What a newer panel knows and this agent does not is left out, not a reason to detect nothing.
	maps.DeleteFunc(h.Weights, func(kind string, _ int) bool {
		return !slices.ContainsFunc(detSpecs, func(s core.WAFSignalSpec) bool { return s.Kind == kind })
	})
	h.AppEventsOff = slices.DeleteFunc(h.AppEventsOff, func(t string) bool { return !slices.Contains(core.WAFAppEventTypes(), t) })
	if err := h.Validate(); err != nil {
		return nil, err
	}
	switch h.Mode {
	case core.WAFDetectOff:
		return nil, nil
	case core.WAFDetectEnforce:
		h.enforce = true
	}
	switch h.BanScope {
	case core.WAFBanEnvironment:
		h.banScope = env
	case core.WAFBanProject:
		h.banScope = h.ProjectID
	case core.WAFBanOrganization:
		h.banScope = org
	}
	if h.ProjectID == "" {
		return nil, errors.New("detection profile without a project")
	}
	for i, s := range detSpecs {
		h.weights[i] = h.Weights[s.Kind]
	}
	for _, s := range h.AllowIPs {
		p, err := core.ParseIPOrPrefix(s)
		if err != nil {
			return nil, err
		}
		h.allow = append(h.allow, p)
	}
	for _, k := range h.EventKeys {
		if k.ID == "" || len(k.Secret) < 32 {
			return nil, errors.New("detection profile with a malformed event key")
		}
		if h.eventKeys == nil {
			h.eventKeys = map[string][]byte{}
		}
		h.eventKeys[k.ID] = []byte(k.Secret)
	}
	h.EventKeys = nil // one copy is enough
	for _, t := range h.AppEventsOff {
		h.eventsOff |= core.WAFAppEvent{Type: t}.TypeBit()
	}
	h.scope = d.scopeFor(scope, env)
	return h, nil
}

func (d *detector) scopeFor(key, env string) *detScope {
	d.scopesMu.Lock()
	defer d.scopesMu.Unlock()
	sc := d.scopes[key]
	if sc == nil {
		sc = &detScope{env: env}
		d.scopes[key] = sc
	}
	return sc
}

// dropScopes forgets the scopes no host uses any more once their records are gone.
func (d *detector) dropScopes(t *table) {
	used := map[*detScope]bool{}
	for _, e := range t.hosts {
		if e.detect != nil {
			used[e.detect.scope] = true
		}
	}
	d.scopesMu.Lock()
	defer d.scopesMu.Unlock()
	for k, sc := range d.scopes {
		if !used[sc] && sc.records.Load() == 0 {
			delete(d.scopes, k)
		}
	}
}

// detRequest is what a request's stages note down for its verdict (reqState.det).
type detRequest struct {
	h      *hostDetect
	client netip.Addr // the first address of the client's block
	crs    bool       // a high-confidence CRS family matched
	class  string     // what that family is after (core.WAFScan*)
	ssrf   bool       // a parameter is a URL into a network
	// wafRefused: the WAF answered 403 because of it.
	wafRefused  bool
	rateLimited bool // over a custom rate rule, whatever its action
	// reached: the request got past the edge, so a refusal is the application's own.
	reached bool
	// graded: the check by standing turned it away, so the application never answered.
	graded bool
	minute uint32 // when it finished
}

// detectedCRS reports whether a CRS rule belongs to the families that mean an attack rather than
// an odd client: file access, code and command injection, XSS, SQL injection, session fixation
// and Java. Protocol, method, scanner-name (User-Agent) and response rules stay out.
func detectedCRS(rule int) bool {
	switch rule / 1000 {
	case 930, 931, 932, 933, 934, 941, 942, 943, 944:
		return true
	}
	return false
}

// crsClass says what a family of detectedCRS is after.
func crsClass(rule int) string {
	switch rule / 1000 {
	case 930: // file access
		return core.WAFScanFiles
	case 931: // remote file inclusion
		return core.WAFScanSSRF
	}
	return core.WAFScanInjection
}

// literalPath is the cleaned request path, or false when the path carries traversal, path
// parameters or encoded separators: such a path must never match an exemption.
func literalPath(r *http.Request) (string, bool) {
	p := r.URL.Path
	if strings.Contains(p, "..") || strings.ContainsAny(p, "\\;\x00") || strings.Contains(p, "//") || !strings.HasPrefix(p, "/") {
		return "", false
	}
	// RawPath is only set when the escaped form is not the default one.
	if raw := r.URL.RawPath; raw != "" {
		l := strings.ToLower(raw)
		if strings.Contains(l, "%2e") || strings.Contains(l, "%2f") || strings.Contains(l, "%5c") {
			return "", false
		}
	}
	return p, true
}

func (h *hostDetect) exempt(r *http.Request) bool {
	if len(h.ExemptPaths) == 0 {
		return false
	}
	p, ok := literalPath(r)
	if !ok {
		return false
	}
	for _, e := range h.ExemptPaths {
		if p == e || e[len(e)-1] == '/' && strings.HasPrefix(p, e) {
			return true
		}
	}
	return false
}

// judgeable returns the client an address stands for, or false for one that is never held
// responsible: private and shared addresses, proxies, and the allow list.
func judgeable(h *hostDetect, e *hostEntry, addr netip.Addr) (netip.Addr, bool) {
	addr = addr.Unmap()
	// A proxy's own address stands for everyone behind it (its visitor header was missing).
	if !core.WAFBannable(addr) || cloudflarePolicy.trusts(addr) || e.clientPolicy().trusts(addr) {
		return netip.Addr{}, false
	}
	for i := range h.allow {
		if h.allow[i].Contains(addr) {
			return netip.Addr{}, false
		}
	}
	return core.WAFBanPrefix(addr).Addr(), true
}

// detectAdmit refuses a banned or limited client and reports whether the request goes on. It
// fills det for detectFinish; det.h stays nil when the request is not judged.
func (s *Server) detectAdmit(w http.ResponseWriter, r *http.Request, e *hostEntry, det *detRequest, rid string) bool {
	h := e.detect
	if h == nil || h.exempt(r) {
		return true
	}
	addr, _, ok := s.clientIP(r, e)
	if !ok {
		return true
	}
	client, ok := judgeable(h, e, addr)
	if !ok {
		return true
	}
	d := s.detect
	if h.enforce && d.bans.any() {
		if left := d.bans.check(h, client, d.now()); left > 0 {
			d.refused.Add(1)
			w.Header().Set("Retry-After", strconv.Itoa(left))
			refuse(w, r, &pageBlocked, rid)
			return false
		}
	}
	// The signature says who this is, so a ban holds; but the request may be a copy, which nothing
	// is held against.
	if st := reqStateOf(r); st != nil && st.gatewayUnsure {
		return true
	}
	limited, retry := d.arrive(h, client)
	if limited {
		d.limited.Add(1)
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		refuse(w, r, &pageRateLimited, rid)
		return false
	}
	// A sleeping environment answers with the panel's wake page: its statuses say nothing.
	if !e.cfg.GetWake() {
		det.h, det.client = h, client
	}
	return true
}

func (d *detector) shard(k detKey) *detShard {
	return &d.shards[maphash.Comparable(d.seed, k)%detShards]
}

func minuteOf(t time.Time) uint32 { return uint32(t.Unix() / 60) }

// arrive counts a request of a client that has a record, and applies its rate limit. Refused
// requests are not counted: being refused must not make a client look worse.
func (d *detector) arrive(h *hostDetect, client netip.Addr) (limited bool, retry int) {
	k := detKey{h.scope, client}
	sh := d.shard(k)
	if sh.n.Load() == 0 {
		return false, 0
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	rec := sh.records[k]
	if rec == nil {
		return false, 0
	}
	now := d.now()
	m := minuteOf(now)
	if h.enforce && rec.level >= 2 && now.Before(rec.limitUntil) {
		if rec.limitMinute != m {
			rec.limitMinute, rec.limitUsed = m, 0
		}
		if int(rec.limitUsed) >= h.LimitRPM {
			return true, 60 - int(now.Unix()%60)
		}
		rec.limitUsed++
	}
	rec.seen = m
	rec.fineAt(m).requests++
	rec.wideAt(m).requests++
	if rec.day != nil {
		rec.dayAt(m).requests++
	}
	if rec.share != nil {
		rec.share.requests++
	}
	return false, 0
}

func (r *detRecord) fineAt(m uint32) *detBucket { return slotOf(r.fine[:], m) }
func (r *detRecord) wideAt(m uint32) *detBucket { return slotOf(r.wide[:], m/5) }
func (r *detRecord) dayAt(m uint32) *detBucket  { return slotOf(r.day[:], m/detDayMinutes) }

func slotOf(bs []detBucket, slot uint32) *detBucket {
	b := &bs[int(slot)%len(bs)]
	if b.slot != slot {
		*b = detBucket{slot: slot}
	}
	return b
}

// signalOf names the one signal a finished request gives, and whether its route counts as
// refused. A request that succeeded gives none, but for an SSRF attempt.
func signalOf(r *http.Request, det *detRequest, status int) (kind int, route bool) {
	refused := status >= 400 && status < 500
	switch {
	case det.ssrf:
		// The attack is in the URL, and it works best when the application answers 200.
		return detSSRF, false
	case det.crs && (det.wafRefused || refused):
		return detCRS, false
	case !det.reached:
		if det.rateLimited {
			return detRateLimited, false
		}
		if det.graded && scanClass(r, det, detProbe) == core.WAFScanFiles {
			return detProbe, true // nobody's business anywhere, or the check would shield a scan from its ban
		}
		return detNone, false // the edge's own refusal: a custom rule, a challenge, no backend
	case !refused || r.Method == http.MethodOptions:
		if det.rateLimited {
			return detRateLimited, false
		}
		return detNone, false // OPTIONS: a CORS preflight the application does not answer
	}
	rawPath := r.URL.RawPath
	if rawPath == "" {
		rawPath = r.URL.Path
	}
	lower := strings.ToLower(r.URL.Path)
	if isProbePath(rawPath, lower) && !ordinaryHere(rawPath, lower, status, det.h.scope.scripts.servesHere(det.client, lower, det.minute)) {
		return detProbe, true
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		if status == http.StatusMethodNotAllowed && r.Method != http.MethodHead {
			return detMethod, true
		}
	default:
		if status == http.StatusMethodNotAllowed || r.Method == http.MethodTrace || r.Method == http.MethodConnect {
			return detMethod, true
		}
	}
	switch {
	case det.rateLimited:
		return detRateLimited, false
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return detAuth, true
	case status == http.StatusNotFound && !isAssetExtension(lower):
		return detNotFound, true
	}
	return detNone, false
}

// ordinaryHere says that a refusal of a path scanners like may as well be a visitor's. Files with
// secrets and traversal are nobody's business anywhere. A script or an admin page is part of many
// applications: one that answers 400, 401, 403 or 422 is there, and where such pages are served
// (scripted) a missing one is a missing page.
func ordinaryHere(rawPath, lower string, status int, scripted bool) bool {
	if probeClass(rawPath, lower) != core.WAFScanPanels {
		return false
	}
	return scripted && scriptedPath(lower) || status != http.StatusNotFound && status != http.StatusGone || isAssetExtension(lower)
}

// scriptedPath is a cheap look at whether a path may be one ordinaryHere is about.
func scriptedPath(p string) bool {
	return strings.Contains(p, "/wp-") || strings.Contains(p, ".php") || strings.Contains(p, ".asp") || strings.Contains(p, ".jsp") || strings.Contains(p, ".cgi") || strings.Contains(p, "/cgi-bin/")
}

// routeBit hashes a path with its ids taken out, so /orders/1 and /orders/2 are one route. The
// path itself is not kept.
func (d *detector) routeBit(p string) uint64 {
	var mh maphash.Hash
	mh.SetSeed(d.seed)
	for n := 0; p != "" && n < 8; n++ {
		p = strings.TrimLeft(p, "/")
		seg, rest, _ := strings.Cut(p, "/")
		if looksLikeID(seg) {
			seg = ":id"
		}
		_ = mh.WriteByte('/')
		_, _ = mh.WriteString(seg[:min(len(seg), 64)])
		p = rest
	}
	return 1 << (mh.Sum64() % 64)
}

// looksLikeID: a number, or a token with digits in it that no one would name a route.
func looksLikeID(s string) bool {
	digits := 0
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			digits++
		}
	}
	return digits > 0 && (digits == len(s) || len(s) >= 16 || digits >= 4)
}

// detectFinish judges a finished request.
func (s *Server) detectFinish(r *http.Request, e *hostEntry, det *detRequest, status int) {
	if det.h == nil || status == 0 {
		return
	}
	det.minute = minuteOf(s.cfg.Now())
	if status < 300 && status >= 200 && det.reached && scriptedPath(r.URL.Path) {
		det.h.scope.scripts.add(det.client, strings.ToLower(r.URL.Path), det.minute)
	}
	kind, route := signalOf(r, det, status)
	if kind == detNone || det.h.weights[kind] == 0 {
		return
	}
	d := s.detect
	d.signals[kind].Add(1)
	var bit uint64
	if route {
		bit = d.routeBit(r.URL.Path)
	}
	sig := detSignal{kind: kind, route: bit, host: e.cfg.GetHost()}
	if detSpecs[kind].Content {
		sig.target = d.routeBit(detSpecs[kind].Kind + "-" + det.class + "/" + r.URL.Path)
	}
	if det.h.weights[detGroup] > 0 {
		sig.group = s.seen(det.h, e, det.client, scanClass(r, det, kind))
	}
	if rep := d.score(det.h, det.client, sig); rep != nil {
		rep.ServiceID, rep.Host = e.cfg.GetServiceId(), e.cfg.GetHost()
		d.report(det.h, rep, det.client)
	}
}

// detSignal is one observation: of a refused request, or an event of the application (units).
type detSignal struct {
	kind  int
	route uint64
	units uint16
	types uint8
	group bool // others did the same
	// target is what content evidence was about.
	target uint64
	host   string
}

// scanClass is what a signal is about, for the groups; "" for one that says nothing.
func scanClass(r *http.Request, det *detRequest, kind int) string {
	switch kind {
	case detCRS:
		return det.class
	case detSSRF:
		return core.WAFScanSSRF
	case detProbe:
		raw := r.URL.RawPath
		if raw == "" {
			raw = r.URL.Path
		}
		return probeClass(raw, strings.ToLower(r.URL.Path))
	}
	return ""
}

// score adds one signal to a client's record and returns the detection when the client reached a
// new level.
func (d *detector) score(h *hostDetect, client netip.Addr, sig detSignal) *core.WAFDetection {
	now := d.now()
	m := minuteOf(now)
	k := detKey{h.scope, client}
	sh := d.shard(k)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	rec := sh.records[k]
	if rec == nil {
		if !d.makeRoom(sh, h.scope, m) {
			d.overflow.Add(1)
			return nil
		}
		rec = &detRecord{seen: m}
		if sig.kind != detApp { // an event is no request
			rec.fineAt(m).requests++
			rec.wideAt(m).requests++
		}
		sh.records[k] = rec
		sh.n.Add(1)
		h.scope.records.Add(1)
	}
	if now.Before(rec.quietUntil) {
		return nil
	}
	if rec.level > 0 && m-rec.signal >= detEpisodeGap {
		rec.level, rec.id, rec.rev = 0, "", 0
	}
	rec.signal = m
	rec.seen = max(rec.seen, m) // an application's event comes without a request here
	if sig.group {
		rec.groupAt = m
	}
	bs := [3]*detBucket{rec.fineAt(m), rec.wideAt(m)}
	n := 2
	if rec.day == nil && !detSpecs[sig.kind].Weak {
		rec.day = new([detDaySlots]detBucket)
		if sig.kind != detApp {
			rec.dayAt(m).requests++
		}
	}
	if rec.day != nil {
		bs[2], n = rec.dayAt(m), 3
	}
	for _, b := range bs[:n] {
		if sig.kind == detApp {
			b.appUnits = uint16(min(int(b.appUnits)+int(sig.units), 1<<16-1))
			b.appTypes |= sig.types
		} else {
			b.refused++
			b.routes |= sig.route
			b.targets |= sig.target
		}
		if b.counts[sig.kind] < 1<<16-1 {
			b.counts[sig.kind]++
		}
	}
	rec.note(h, sig)
	v := h.judge(rec, m)
	if v.level < 1 {
		if rec.level > 0 && !now.Before(rec.limitUntil) {
			rec.level, rec.id, rec.rev = 0, "", 0
		}
		return nil
	}
	if v.level >= 2 {
		rec.limitUntil = now.Add(detLimitHold)
	}
	if v.level <= int(rec.level) {
		return nil
	}
	if rec.id == "" {
		rec.id, rec.started = newDetectionID(now), now
	}
	rec.level = int8(v.level)
	rec.rev++
	out := v.detection(rec, h, now)
	if v.level == 3 {
		// Start over once the ban is done: the same hour must not ban the client twice.
		until := now.Add(time.Duration(h.BanMinutes) * time.Minute)
		out.ExpiresAt = &until
		*rec = detRecord{seen: m, quietUntil: until}
	}
	return out
}

type detVerdict struct {
	level, score, window, requests int
	signals                        []core.WAFDetectionSignal
}

// judge scores every window and keeps the one that weighs most against its thresholds.
func (h *hostDetect) judge(rec *detRecord, m uint32) detVerdict {
	var best detVerdict
	bestShare := -1
	for _, w := range detWindows {
		var sum detBucket
		slot := m / w.slot
		var bs []detBucket
		switch w.slot {
		case 1:
			bs = rec.fine[:]
		case 5:
			bs = rec.wide[:]
		default:
			if rec.day == nil {
				continue
			}
			bs = rec.day[:]
		}
		var counts [detKinds]int
		units := 0
		for i := range bs {
			if b := &bs[i]; b.slot <= slot && slot-b.slot < uint32(w.slots) {
				sum.requests += b.requests
				sum.refused += b.refused
				sum.routes |= b.routes
				sum.targets |= b.targets
				sum.appTypes |= b.appTypes
				units += int(b.appUnits)
				for j, c := range b.counts {
					counts[j] += int(c)
				}
			}
		}
		counts[detRoutes] = bits.OnesCount64(sum.routes)
		weak := sum.requests >= core.WAFMinSample && int(sum.refused)*100 >= int(sum.requests)*h.MinErrorPercent
		total, kinds, strong := 0, 0, 0
		evidence, evidenceRequests := 0, 0 // what only an attack looks like
		content := counts[detCRS] + counts[detSSRF]
		trusted := bits.OnesCount64(sum.targets) >= core.WAFBanTargets || content*100 >= int(sum.requests)*core.WAFBanAttackPercent
		var points [detKinds]int
		for j, spec := range detSpecs {
			if spec.Context {
				continue
			}
			n := counts[j]
			if j == detRoutes {
				n = max(n-core.WAFFreeRoutes, 0)
			}
			if j == detApp {
				n = units
			}
			if spec.Weak && !weak {
				n = 0
			}
			if points[j] = min(n*h.weights[j], spec.Cap); points[j] > 0 {
				total += points[j]
				kinds++
				if spec.Content && !trusted {
					continue // it is part of the score, and by itself only watches
				}
				if !spec.Weak {
					strong += points[j]
				}
				if spec.Evidence {
					evidence += points[j]
					evidenceRequests += n
				}
			}
		}
		// A busy office behind one address gives 401, 404 and 429, and what its applications report:
		// none of it bans, however much there is, without enough evidence. Before the group is
		// added: that others did the same, perhaps in a preview, is no reason to ban this one.
		proven := total*100 >= h.BanScore*w.percent && kinds >= h.MinSignals &&
			evidence*100 >= h.LimitScore*max(core.WAFBanEvidencePercent, w.strong) && evidenceRequests >= core.WAFBanEvidenceRequests
		if strong > points[detApp] && rec.groupAt != 0 && m-rec.groupAt < uint32(core.WAFGroupWindow/time.Minute) {
			counts[detGroup] = 1
			points[detGroup] = min(h.weights[detGroup], detSpecs[detGroup].Cap)
			total += points[detGroup]
		}
		at := func(score int) bool { return total*100 >= score*w.percent }
		// An office behind one address gives plenty of 401 and 404: they add to what is there, but
		// only watch a client by themselves.
		backed := func(score int) bool { return at(score) && strong*100 >= h.LimitScore*w.strong }
		level := 0
		switch {
		case proven:
			level = 3
		case backed(h.LimitScore):
			level = 2
		case at(h.ObserveScore):
			level = 1
		}
		if share := level*1_000_000 + total*10_000/w.percent; share > bestShare {
			bestShare = share
			best = detVerdict{level: level, score: total, window: w.minutes, requests: int(sum.requests)}
			if level > 0 {
				for j, spec := range detSpecs {
					if points[j] > 0 {
						sig := core.WAFDetectionSignal{Kind: spec.Kind, Count: counts[j], Points: points[j]}
						if j == detApp {
							sig.Types = core.WAFAppEventNames(sum.appTypes)
						}
						best.signals = append(best.signals, sig)
					}
				}
			}
		}
	}
	return best
}

func (v detVerdict) detection(rec *detRecord, h *hostDetect, now time.Time) *core.WAFDetection {
	return &core.WAFDetection{ID: rec.id, Rev: rec.rev, OrgID: h.org, ProjectID: h.ProjectID, EnvironmentID: h.scope.env,
		Level: [...]string{"", core.WAFLevelObserve, core.WAFLevelLimit, core.WAFLevelBan}[v.level], Shadow: !h.enforce,
		Scope: h.BanScope, ScopeID: h.banScope, Score: v.score, WindowMinutes: v.window, Requests: v.requests, Signals: v.signals,
		StartedAt: rec.started.UTC(), UpdatedAt: now.UTC()}
}

// report applies a new level on this node and queues it for the panel.
func (d *detector) report(h *hostDetect, rep *core.WAFDetection, client netip.Addr) {
	rep.Client = core.WAFClientText(core.WAFBanPrefix(client))
	if rep.Level == core.WAFLevelBan && h.enforce && !d.bans.add(h, client, rep.ID, *rep.ExpiresAt) {
		// No room for another ban. The client is judged afresh and is limited meanwhile.
		rep.Level, rep.ExpiresAt = core.WAFLevelLimit, nil
		d.calm(h, client)
	}
	shadow := 0
	if rep.Shadow {
		shadow = 1
	}
	d.levels[shadow][core.WAFLevelRank(rep.Level)].Add(1)
	d.reports.put(*rep, d.now())
}

// calm puts a client whose ban found no room back under the limit.
func (d *detector) calm(h *hostDetect, client netip.Addr) {
	k := detKey{h.scope, client}
	sh := d.shard(k)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if rec := sh.records[k]; rec != nil {
		rec.quietUntil, rec.level, rec.limitUntil = time.Time{}, 2, d.now().Add(detLimitHold)
	}
}

// forget drops what is known about a client in an environment.
func (d *detector) forget(scope *detScope, client netip.Addr) {
	k := detKey{scope, client}
	sh := d.shard(k)
	if sh.n.Load() == 0 {
		return
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.records[k] != nil {
		d.remove(sh, k)
	}
}

func (d *detector) remove(sh *detShard, k detKey) {
	delete(sh.records, k)
	sh.n.Add(-1)
	k.scope.records.Add(-1)
}

// makeRoom makes sure a record of scope fits. The caller holds sh's lock.
func (d *detector) makeRoom(sh *detShard, scope *detScope, m uint32) bool {
	full := len(sh.records) >= d.perShard
	over := scope.records.Load() >= int64(d.perEnv)
	if !full && !over {
		return true
	}
	if sh.lastPurge != m {
		sh.lastPurge = m
		d.purge(sh, m)
		full, over = len(sh.records) >= d.perShard, scope.records.Load() >= int64(d.perEnv)
		if !full && !over {
			return true
		}
	}
	// Replace one of a few records: this environment's own when it is at its bound, otherwise
	// also one of an environment that holds more than it does. Clients at no level go first, then
	// the lowest level, and of those the longest idle. None is beyond it: otherwise a flood of
	// clients that reached a level would keep everybody else from being judged for a day.
	var victim detKey
	var idle *detRecord
	n, rank := 0, 0
	now := d.now()
	for k, rec := range sh.records {
		if n++; n > detEvictSample {
			break
		}
		if k.scope != scope && (over || k.scope.records.Load() <= scope.records.Load()) {
			continue
		}
		if r := rec.rank(now, m); idle == nil || r < rank || r == rank && rec.seen < idle.seen {
			victim, idle, rank = k, rec, r
		}
	}
	if idle == nil {
		return false
	}
	d.remove(sh, victim)
	return true
}

// rank is the level a record still has.
func (r *detRecord) rank(now time.Time, m uint32) int {
	switch {
	case now.Before(r.quietUntil):
		return 3
	case r.level > 0 && (now.Before(r.limitUntil) || m-r.signal < detEpisodeGap):
		return int(r.level)
	}
	return 0
}

// purge drops the records whose windows are empty.
func (d *detector) purge(sh *detShard, m uint32) {
	now := d.now()
	for k, rec := range sh.records {
		idle := uint32(65)
		if rec.day != nil {
			idle = detDaySlots * detDayMinutes
		}
		if m > rec.seen && m-rec.seen > idle && !now.Before(rec.quietUntil) {
			d.remove(sh, k)
		}
	}
}

// sweep is the once-a-minute upkeep.
func (d *detector) sweep() {
	m := minuteOf(d.now())
	for i := range d.shards {
		sh := &d.shards[i]
		if sh.n.Load() == 0 {
			continue
		}
		sh.mu.Lock()
		d.purge(sh, m)
		d.collect(sh)
		sh.mu.Unlock()
	}
	d.bans.expire(d.now())
	d.events.sweep(d.now())
	d.groups.sweep(d.now())
	d.tallies.sweep(d.now())
}

// tracked is the number of records held.
func (d *detector) tracked() (n int64) {
	for i := range d.shards {
		n += d.shards[i].n.Load()
	}
	return n
}
