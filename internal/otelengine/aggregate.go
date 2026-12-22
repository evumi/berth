package otelengine

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
)

const (
	maxOpsPerSvcMin             = 200
	overflowOpName              = "__other__"
	maxOpNameBytes              = 128
	maxREDBuckets               = 4096
	maxRetainedTraces           = 2048
	maxSpansPerTrace            = 64
	maxSpanAttrsBytes           = 4 << 10  // 4 KiB per span
	maxSpanEventsBytes          = 20 << 10 // 20 KiB per span (accommodates 16 KiB redacted stacktrace)
	maxExceptionStacktraceBytes = 16 << 10 // 16 KiB cap for exception.stacktrace
	maxExceptionMessageBytes    = 2 << 10  // 2 KiB cap for exception.message
	maxErrorMsgBytes            = 256
	defaultNormalRatio          = 0.1
	maxEventClockFuture         = 5 * time.Minute
	maxEventClockPast           = 90 * 24 * time.Hour
	// Without a memory limit to take a share of.
	defaultRetainedTraceBytes = 32 << 20
)

type redKey struct {
	orgID     string
	serviceID string
	envID     string
	bucket    int64
	operation string
}

type redSvcBucket struct {
	orgID     string
	serviceID string
	envID     string
	bucket    int64
}

type traceKey struct {
	orgID   string
	traceID string
}

type retainedTrace struct {
	key       traceKey
	bundle    otelwire.TraceBundle
	isError   bool
	isSlow    bool
	prio      int // 0=normal, 1=slow, 2=error
	approxSz  int // size on the uplink, for Drain
	heapSz    int // size in memory, for the retention budget
	updatedAt int64
	prev      *retainedTrace // toward head (newer)
	next      *retainedTrace // toward tail (older)
}

type svcLiveness struct {
	lastUnix     int64
	bucketMinute int64
	curMinCount  uint64
	prevMinCount uint64
}

type aggregator struct {
	now func() time.Time

	mu          sync.Mutex
	red         map[redKey]*otelwire.REDBucket
	redOps      map[redSvcBucket]map[string]struct{}
	redSvcCount map[redSvcBucket]int
	traces      map[traceKey]*retainedTrace
	// 3-tier intrusive doubly-linked lists (head=newest, tail=oldest) for O(1) priority eviction and O(N) Drain.
	traceHead           [3]*retainedTrace
	traceTail           [3]*retainedTrace
	retainedBytesByPrio [3]int
	svcLive             map[string]*svcLiveness
	// retainedBytes is the heap held by linked traces; maxRetainedBytes bounds it.
	retainedBytes    int
	maxRetainedBytes int

	dropped atomic.Uint64
}

func newAggregator(now func() time.Time) *aggregator {
	return &aggregator{
		now:         now,
		red:         map[redKey]*otelwire.REDBucket{},
		redOps:      map[redSvcBucket]map[string]struct{}{},
		redSvcCount: map[redSvcBucket]int{},
		traces:      map[traceKey]*retainedTrace{},
		svcLive:     map[string]*svcLiveness{},

		maxRetainedBytes: retainedTraceBudget(debug.SetMemoryLimit(-1)),
	}
}

// retainedTraceBudget leaves most of the process's memory to ingest and egress.
func retainedTraceBudget(memoryLimit int64) int {
	if memoryLimit <= 0 || memoryLimit == math.MaxInt64 {
		return defaultRetainedTraceBytes
	}
	return int(memoryLimit / 4)
}

func (a *aggregator) Dropped() uint64 {
	return a.dropped.Load()
}

func (a *aggregator) RecordLiveness(serviceID, envID string, count uint64) {
	if serviceID == "" || count == 0 {
		return
	}
	now := a.now().Unix()
	curMin := now / 60
	key := serviceID + ":" + envID
	a.mu.Lock()
	st := a.svcLive[key]
	if st == nil {
		st = &svcLiveness{bucketMinute: curMin}
		a.svcLive[key] = st
	}
	if curMin != st.bucketMinute {
		if curMin == st.bucketMinute+1 {
			st.prevMinCount = st.curMinCount
		} else {
			st.prevMinCount = 0
		}
		st.curMinCount = 0
		st.bucketMinute = curMin
	}
	st.lastUnix = now
	st.curMinCount += count
	a.mu.Unlock()
}

func (a *aggregator) ServiceStats() map[string]core.OTelSvcNodeStats {
	now := a.now().Unix()
	curMin := now / 60
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.svcLive) == 0 {
		return nil
	}
	out := make(map[string]core.OTelSvcNodeStats, len(a.svcLive))
	for k, st := range a.svcLive {
		var recent uint64
		switch curMin - st.bucketMinute {
		case 0:
			recent = st.curMinCount
		case 1:
			recent = st.curMinCount
		}
		out[k] = core.OTelSvcNodeStats{
			LastReceivedUnix: st.lastUnix,
			ReceivedLastMin:  recent,
		}
	}
	return out
}

type parsedSpan struct {
	traceID      string
	spanID       string
	parentSpanID string
	serviceName  string
	name         string
	kind         string
	startNS      int64
	endNS        int64
	durationUS   int64
	status       string
	statusMsg    string
	isError      bool
	hasException bool
	isEntry      bool
	httpMethod   string
	httpRoute    string
	httpStatus   int
	operation    string
	errorType    string
	errorMessage string
	requestID    string
	// Raw OTLP span kept until after sampling retains the trace so trimSpanAttributes /
	// trimSpanEvents never run on the ~90% of normal traces that are dropped.
	raw        *tracepb.Span
	fallbackNS int64
	wire       otelwire.SpanWire // optional pre-populated wire used by unit tests when raw == nil
}

func (ps *parsedSpan) toWire(id verifiedIdentity) otelwire.SpanWire {
	if ps.raw == nil {
		return ps.wire
	}
	return otelwire.SpanWire{
		SpanID:        ps.spanID,
		ParentSpanID:  ps.parentSpanID,
		ProjectID:     id.ProjectID,
		ServiceID:     id.ServiceID,
		ServiceName:   ps.serviceName,
		EnvironmentID: id.EnvID,
		DeploymentID:  id.DeploymentID,
		Name:          ps.name,
		Kind:          ps.kind,
		StartUnixNS:   ps.startNS,
		DurationUS:    ps.durationUS,
		Status:        ps.status,
		StatusMessage: ps.statusMsg,
		Attributes:    trimSpanAttributes(ps.raw.GetAttributes(), maxSpanAttrsBytes),
		Events:        trimSpanEvents(ps.raw.GetEvents(), maxSpanEventsBytes, ps.startNS, ps.fallbackNS),
	}
}

func (a *aggregator) IngestTraces(req *coltracepb.ExportTraceServiceRequest, id verifiedIdentity, pol otelwire.ServicePolicy, hasPol bool, lockedSvcName string) {
	now := a.now()
	nowNS := now.UnixNano()
	byTrace := map[string][]parsedSpan{}

	for _, rs := range req.GetResourceSpans() {
		svcName := lockedSvcName
		if svcName == "" {
			svcName = attrString(rs.GetResource().GetAttributes(), "service.name")
		}
		if svcName == "" {
			svcName = id.ServiceSlug
		}
		for _, ss := range rs.GetScopeSpans() {
			for _, sp := range ss.GetSpans() {
				ps, ok := parseSpan(sp, id, svcName, nowNS)
				if !ok {
					continue
				}
				if ps.isEntry && id.InstanceID != "berth-edge" {
					a.recordREDAt(id, ps, now)
				}
				byTrace[ps.traceID] = append(byTrace[ps.traceID], ps)
			}
		}
	}

	if len(byTrace) == 0 {
		return
	}

	slowThresholdMS := pol.SlowThresholdMS
	if slowThresholdMS <= 0 {
		slowThresholdMS = core.OTelDefaultSlowMS
	}
	slowThresholdUS := int64(slowThresholdMS) * 1000
	normalRatio := pol.StoreNormalRatio
	if !hasPol {
		normalRatio = defaultNormalRatio
	}

	for traceID, spans := range byTrace {
		a.retainTraceAt(id, traceID, spans, slowThresholdUS, normalRatio, nowNS)
	}
}

func (a *aggregator) recordRED(id verifiedIdentity, ps parsedSpan) {
	a.recordREDAt(id, ps, a.now())
}

func (a *aggregator) recordREDAt(id verifiedIdentity, ps parsedSpan, now time.Time) {
	if id.OrgID == "" || id.ServiceID == "" {
		return
	}
	if ps.startNS < now.Add(-24*time.Hour).UnixNano() || ps.startNS > now.Add(5*time.Minute).UnixNano() {
		a.dropped.Add(1)
		return
	}
	bucketUnix := (ps.startNS / 1e9) / 60 * 60
	sb := redSvcBucket{orgID: id.OrgID, serviceID: id.ServiceID, envID: id.EnvID, bucket: bucketUnix}

	a.mu.Lock()
	defer a.mu.Unlock()

	ops := a.redOps[sb]
	op := ps.operation
	if ops != nil {
		if _, exists := ops[op]; !exists && len(ops) >= maxOpsPerSvcMin {
			op = overflowOpName
		}
	}

	k := redKey{orgID: id.OrgID, serviceID: id.ServiceID, envID: id.EnvID, bucket: bucketUnix, operation: op}
	b := a.red[k]
	if b == nil {
		if len(a.red) >= maxREDBuckets {
			a.dropped.Add(1)
			return
		}
		if ops == nil {
			ops = map[string]struct{}{}
			a.redOps[sb] = ops
		}
		if op != overflowOpName {
			ops[op] = struct{}{}
		}
		b = &otelwire.REDBucket{
			OrgID:         id.OrgID,
			OrgSlug:       id.OrgSlug,
			ServiceID:     id.ServiceID,
			EnvironmentID: id.EnvID,
			BucketUnix:    bucketUnix,
			Operation:     op,
			Hist:          make([]uint32, otelwire.NumHistBuckets),
		}
		a.red[k] = b
		a.redSvcCount[sb]++
	}
	b.Requests++
	if ps.isError {
		b.Errors++
	}
	dur := max(int64(0), ps.durationUS)
	b.DurationSumUS += dur
	if dur > b.DurationMaxUS {
		b.DurationMaxUS = dur
	}
	b.Hist[otelwire.HistBucketIndex(dur)]++
}

func tracePriority(isError, isSlow bool) int {
	if isError {
		return 2
	}
	if isSlow {
		return 1
	}
	return 0
}

func (a *aggregator) linkTraceFrontLocked(rt *retainedTrace, prio int) {
	rt.prio = prio
	rt.prev = nil
	rt.next = a.traceHead[prio]
	if a.traceHead[prio] != nil {
		a.traceHead[prio].prev = rt
	} else {
		a.traceTail[prio] = rt
	}
	a.traceHead[prio] = rt
	a.retainedBytes += rt.heapSz
	a.retainedBytesByPrio[prio] += rt.heapSz
}

func (a *aggregator) unlinkTraceLocked(rt *retainedTrace) {
	p := rt.prio
	if rt.prev != nil {
		rt.prev.next = rt.next
	} else if a.traceHead[p] == rt {
		a.traceHead[p] = rt.next
	}
	if rt.next != nil {
		rt.next.prev = rt.prev
	} else if a.traceTail[p] == rt {
		a.traceTail[p] = rt.prev
	}
	rt.prev = nil
	rt.next = nil
	a.retainedBytes -= rt.heapSz
	a.retainedBytesByPrio[p] -= rt.heapSz
}

// protectedBytesLocked returns the total heap held by traces strictly higher priority than prio,
// which an incoming trace of priority prio is not permitted to evict.
func (a *aggregator) protectedBytesLocked(prio int) int {
	total := 0
	for p := prio + 1; p < len(a.retainedBytesByPrio); p++ {
		total += a.retainedBytesByPrio[p]
	}
	return total
}

func (a *aggregator) hasEvictableTraceLocked(prio int) bool {
	for p := 0; p <= prio; p++ {
		if a.traceTail[p] != nil {
			return true
		}
	}
	return false
}

func (a *aggregator) retainTrace(id verifiedIdentity, traceID string, spans []parsedSpan, slowThresholdUS int64, normalRatio float64) {
	a.retainTraceAt(id, traceID, spans, slowThresholdUS, normalRatio, a.now().UnixNano())
}

func (a *aggregator) retainTraceAt(id verifiedIdentity, traceID string, spans []parsedSpan, slowThresholdUS int64, normalRatio float64, nowNS int64) {
	if id.OrgID == "" || len(spans) == 0 {
		return
	}
	var (
		minStart     = spans[0].startNS
		maxEnd       = spans[0].endNS
		anyError     bool
		anyException bool
		rootIdx      = -1
		entryIdx     = -1
		errType      string
		errMsg       string
		reqID        = normalizeBerthRequestID(id.RequestID)
	)
	for i := range spans {
		sp := &spans[i]
		if reqID == "" && sp.requestID != "" {
			reqID = sp.requestID
		}
		if sp.startNS < minStart {
			minStart = sp.startNS
		}
		if sp.endNS > maxEnd {
			maxEnd = sp.endNS
		}
		if sp.hasException {
			anyException = true
			if errType == "" && sp.errorType != "" {
				errType = sp.errorType
			}
			if errMsg == "" && sp.errorMessage != "" {
				errMsg = sp.errorMessage
			}
		}
		if sp.isError {
			anyError = true
			if errType == "" && sp.errorType != "" {
				errType = sp.errorType
			}
			if errMsg == "" && sp.errorMessage != "" {
				errMsg = sp.errorMessage
			}
		}
		if sp.parentSpanID == "" && (rootIdx == -1 || sp.startNS < spans[rootIdx].startNS) {
			rootIdx = i
		}
		if sp.isEntry && (entryIdx == -1 || sp.startNS < spans[entryIdx].startNS) {
			entryIdx = i
		}
	}
	durUS := int64(0)
	if maxEnd > minStart {
		durUS = (maxEnd - minStart) / 1000
	}
	isSlow := durUS >= slowThresholdUS

	tk := traceKey{orgID: id.OrgID, traceID: traceID}
	a.mu.Lock()
	defer a.mu.Unlock()

	existing := a.traces[tk]
	if existing == nil && !anyError && !anyException && !isSlow && !sampleNormalTrace(traceID, normalRatio) {
		return
	}

	chosenRoot := 0
	if rootIdx >= 0 {
		chosenRoot = rootIdx
	} else if entryIdx >= 0 {
		chosenRoot = entryIdx
	}
	root := spans[chosenRoot]

	if existing != nil {
		// Merge spans into a candidate bundle so an oversized growth is rejected before
		// mutating the retained trace or evicting lower-priority traces.
		merged, addedSpans, addedErrors := mergeSpanWires(existing.bundle.Spans, spans, id)
		nextBundle := existing.bundle
		nextBundle.SpanCount += addedSpans
		nextBundle.ErrorSpanCount += addedErrors
		prevEndNS := nextBundle.StartedAtNS + nextBundle.DurationUS*1000
		if nextBundle.StartedAtNS == 0 || minStart < nextBundle.StartedAtNS {
			nextBundle.StartedAtNS = minStart
		}
		newEndNS := max(prevEndNS, maxEnd)
		if newEndNS > nextBundle.StartedAtNS {
			nextBundle.DurationUS = (newEndNS - nextBundle.StartedAtNS) / 1000
		}
		nextIsError := existing.isError
		if anyError || anyException {
			nextIsError = true
			if anyError {
				nextBundle.Status = "error"
			}
			if nextBundle.ErrorType == "" {
				nextBundle.ErrorType = errType
			}
			if nextBundle.ErrorMessage == "" {
				nextBundle.ErrorMessage = errMsg
			}
		}
		nextIsSlow := existing.isSlow || nextBundle.DurationUS >= slowThresholdUS
		if nextBundle.RequestID == "" && reqID != "" {
			nextBundle.RequestID = reqID
		}
		if nextBundle.HTTPRoute == "" {
			for i := range spans {
				if spans[i].httpRoute != "" {
					nextBundle.HTTPRoute = spans[i].httpRoute
					break
				}
			}
		}
		if rootIdx >= 0 {
			nextBundle.RootSpanName = root.name
			nextBundle.RootKind = root.kind
			if id.ProjectID != "" {
				nextBundle.ProjectID = id.ProjectID
			}
			if id.ServiceID != "" {
				nextBundle.ServiceID = id.ServiceID
			}
			if root.serviceName != "" {
				nextBundle.ServiceName = root.serviceName
			}
			if id.EnvID != "" {
				nextBundle.EnvironmentID = id.EnvID
			}
			if id.DeploymentID != "" {
				nextBundle.DeploymentID = id.DeploymentID
			}
			if id.InstanceID != "" {
				nextBundle.InstanceID = id.InstanceID
			}
			if root.httpMethod != "" {
				nextBundle.HTTPMethod = root.httpMethod
			}
			if root.httpRoute != "" {
				nextBundle.HTTPRoute = root.httpRoute
			}
			if root.httpStatus > 0 {
				nextBundle.HTTPStatus = root.httpStatus
			}
		}
		nextBundle.Spans = trimSpans(merged, maxSpansPerTrace)
		nextHeapSz := retainedTraceBytes(&nextBundle)
		nextPrio := tracePriority(nextIsError, nextIsSlow)
		// Verify the grown trace can fit after evicting <= nextPrio traces before evicting any.
		if a.protectedBytesLocked(nextPrio)+nextHeapSz > a.maxRetainedBytes {
			a.dropped.Add(1)
			return
		}
		a.unlinkTraceLocked(existing) // before its size changes
		existing.bundle = nextBundle
		existing.isError = nextIsError
		existing.isSlow = nextIsSlow
		existing.approxSz = estimateTraceBytes(&existing.bundle)
		existing.heapSz = nextHeapSz
		existing.updatedAt = nowNS
		for a.retainedBytes+existing.heapSz > a.maxRetainedBytes && a.evictOneTraceLocked(existing.isError, existing.isSlow) {
		}
		a.linkTraceFrontLocked(existing, nextPrio)
		return
	}

	incomingError := anyError || anyException
	incomingPrio := tracePriority(incomingError, isSlow)
	if len(a.traces) >= maxRetainedTraces && !a.hasEvictableTraceLocked(incomingPrio) {
		a.dropped.Add(1)
		return
	}

	wires, uniqueSpans, uniqueErrors := mergeSpanWires(nil, spans, id)
	trimmed := trimSpans(wires, maxSpansPerTrace)

	status := root.status
	if anyError {
		status = "error"
	}
	bundle := otelwire.TraceBundle{
		OrgID:          id.OrgID,
		OrgSlug:        id.OrgSlug,
		ProjectID:      id.ProjectID,
		ServiceID:      id.ServiceID,
		ServiceName:    root.serviceName,
		EnvironmentID:  id.EnvID,
		DeploymentID:   id.DeploymentID,
		InstanceID:     id.InstanceID,
		TraceID:        traceID,
		RequestID:      reqID,
		RootSpanName:   root.name,
		RootKind:       root.kind,
		HTTPMethod:     root.httpMethod,
		HTTPRoute:      root.httpRoute,
		HTTPStatus:     root.httpStatus,
		Status:         status,
		StartedAtNS:    minStart,
		DurationUS:     durUS,
		SpanCount:      uniqueSpans,
		ErrorSpanCount: uniqueErrors,
		ErrorType:      errType,
		ErrorMessage:   errMsg,
		Spans:          trimmed,
	}
	rt := &retainedTrace{
		key:       tk,
		bundle:    bundle,
		isError:   incomingError,
		isSlow:    isSlow,
		approxSz:  estimateTraceBytes(&bundle),
		heapSz:    retainedTraceBytes(&bundle),
		updatedAt: nowNS,
	}
	// Confirm the incoming trace can actually fit even after evicting all lower-or-equal
	// priority traces so an oversized incoming trace never wipes out existing traces.
	if a.protectedBytesLocked(incomingPrio)+rt.heapSz > a.maxRetainedBytes {
		a.dropped.Add(1)
		return
	}
	for len(a.traces) >= maxRetainedTraces || a.retainedBytes+rt.heapSz > a.maxRetainedBytes {
		if !a.evictOneTraceLocked(rt.isError, rt.isSlow) {
			a.dropped.Add(1)
			return
		}
	}
	a.traces[tk] = rt
	a.linkTraceFrontLocked(rt, incomingPrio)
}

// evictOneTraceLocked makes room for a new trace in O(1) by popping the oldest normal fast
// trace first, then slow traces, preserving error traces as highest priority.
func (a *aggregator) evictOneTraceLocked(incomingError, incomingSlow bool) bool {
	incomingPrio := tracePriority(incomingError, incomingSlow)
	for p := 0; p <= incomingPrio; p++ {
		if victim := a.traceTail[p]; victim != nil {
			a.unlinkTraceLocked(victim)
			delete(a.traces, victim.key)
			a.dropped.Add(1)
			return true
		}
	}
	return false
}

// Drain atomically removes and returns buffered RED buckets and traces up to maxBytes.
// RED buckets and error traces are prioritized ahead of slow and normal traces.
func (a *aggregator) Drain(nodeID string, maxBytes int) otelwire.UplinkBatch {
	batch := otelwire.UplinkBatch{
		Version:         1,
		NodeID:          nodeID,
		GeneratedAtUnix: a.now().Unix(),
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	used := 128

	// 1. Drain RED buckets first (tiny & highest analytical priority).
	if len(a.red) > 0 {
		keys := make([]redKey, 0, len(a.red))
		for k := range a.red {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].bucket != keys[j].bucket {
				return keys[i].bucket < keys[j].bucket
			}
			if keys[i].orgID != keys[j].orgID {
				return keys[i].orgID < keys[j].orgID
			}
			if keys[i].serviceID != keys[j].serviceID {
				return keys[i].serviceID < keys[j].serviceID
			}
			return keys[i].operation < keys[j].operation
		})
		for _, k := range keys {
			b := a.red[k]
			const approxREDBucketBytes = 256
			if used+approxREDBucketBytes > maxBytes && len(batch.REDBuckets) > 0 {
				break
			}
			batch.REDBuckets = append(batch.REDBuckets, *b)
			delete(a.red, k)
			sb := redSvcBucket{orgID: k.orgID, serviceID: k.serviceID, envID: k.envID, bucket: k.bucket}
			if a.redSvcCount[sb] <= 1 {
				delete(a.redSvcCount, sb)
				delete(a.redOps, sb)
			} else {
				a.redSvcCount[sb]--
			}
			used += approxREDBucketBytes
		}
		if len(a.red) == 0 {
			a.redOps = map[redSvcBucket]map[string]struct{}{}
			a.redSvcCount = map[redSvcBucket]int{}
		}
	}

	// 2. Drain retained traces prioritized: error > slow > normal, oldest first within each tier.
	if len(a.traces) > 0 {
		budgetFull := false
		for p := 2; p >= 0 && !budgetFull; p-- {
			for rt := a.traceTail[p]; rt != nil; {
				prev := rt.prev
				sz := rt.approxSz
				if sz <= 0 {
					sz = 512
				}
				if used+sz > maxBytes && (len(batch.REDBuckets) > 0 || len(batch.Traces) > 0) {
					budgetFull = true
					break
				}
				batch.Traces = append(batch.Traces, rt.bundle)
				a.unlinkTraceLocked(rt)
				delete(a.traces, rt.key)
				used += sz
				rt = prev
			}
		}
	}

	return batch
}

func sampleNormalTrace(traceID string, ratio float64) bool {
	if ratio <= 0 {
		return false
	}
	if ratio >= 1 {
		return true
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(traceID))
	return float64(h.Sum64())/float64(^uint64(0)) < ratio
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func parseSpan(sp *tracepb.Span, id verifiedIdentity, svcName string, fallbackNS int64) (parsedSpan, bool) {
	if sp == nil || len(sp.TraceId) != 16 || allZero(sp.TraceId) || len(sp.SpanId) != 8 || allZero(sp.SpanId) {
		return parsedSpan{}, false
	}
	traceID := hex.EncodeToString(sp.TraceId)
	spanID := hex.EncodeToString(sp.SpanId)
	var parentID string
	if len(sp.ParentSpanId) == 8 && !allZero(sp.ParentSpanId) {
		parentID = hex.EncodeToString(sp.ParentSpanId)
	}
	startNS := int64(sp.StartTimeUnixNano)
	if startNS <= 0 {
		startNS = fallbackNS
	}
	endNS := int64(sp.EndTimeUnixNano)
	if endNS < startNS {
		endNS = startNS
	}
	durUS := (endNS - startNS) / 1000

	// Single pass over span attributes for all RED/routing/error/requestID fields.
	var (
		httpMethodPrimary, httpMethodFallback string
		httpRoutePrimary, httpRouteFallback   string
		httpStatusPrimary, httpStatusFallback int64
		hasStatusPrimary, hasStatusFallback   bool
		rpcSvc, rpcMethod                     string
		reqID                                 = normalizeBerthRequestID(id.RequestID)
		reqIDPrio                             = 7 // lower is higher priority (0..5)
		reqIDRaw                              string
	)
	for _, kv := range sp.GetAttributes() {
		if kv == nil || kv.Value == nil {
			continue
		}
		switch kv.Key {
		case "http.request.method":
			if httpMethodPrimary == "" {
				httpMethodPrimary = anyValueToString(kv.Value)
			}
		case "http.method":
			if httpMethodFallback == "" {
				httpMethodFallback = anyValueToString(kv.Value)
			}
		case "http.route":
			if httpRoutePrimary == "" {
				httpRoutePrimary = anyValueToString(kv.Value)
			}
		case "url.template":
			if httpRouteFallback == "" {
				httpRouteFallback = anyValueToString(kv.Value)
			}
		case "http.response.status_code":
			if !hasStatusPrimary {
				if n, ok := anyValueToInt64(kv.Value); ok {
					httpStatusPrimary = n
					hasStatusPrimary = true
				}
			}
		case "http.status_code":
			if !hasStatusFallback {
				if n, ok := anyValueToInt64(kv.Value); ok {
					httpStatusFallback = n
					hasStatusFallback = true
				}
			}
		case "rpc.service":
			if rpcSvc == "" {
				rpcSvc = anyValueToString(kv.Value)
			}
		case "rpc.method":
			if rpcMethod == "" {
				rpcMethod = anyValueToString(kv.Value)
			}
		case "berth.request_id":
			if reqID == "" && reqIDPrio > 0 {
				if s := scalarOrArrayString(kv.Value); s != "" {
					reqIDRaw, reqIDPrio = s, 0
				}
			}
		case "berth.id":
			if reqID == "" && reqIDPrio > 1 {
				if s := scalarOrArrayString(kv.Value); s != "" {
					reqIDRaw, reqIDPrio = s, 1
				}
			}
		case "http.request.header.x_berth_request_id":
			if reqID == "" && reqIDPrio > 2 {
				if s := scalarOrArrayString(kv.Value); s != "" {
					reqIDRaw, reqIDPrio = s, 2
				}
			}
		case "http.request.header.x-berth-request-id":
			if reqID == "" && reqIDPrio > 3 {
				if s := scalarOrArrayString(kv.Value); s != "" {
					reqIDRaw, reqIDPrio = s, 3
				}
			}
		case "http.response.header.x_berth_id":
			if reqID == "" && reqIDPrio > 4 {
				if s := scalarOrArrayString(kv.Value); s != "" {
					reqIDRaw, reqIDPrio = s, 4
				}
			}
		case "http.response.header.x-berth-id":
			if reqID == "" && reqIDPrio > 5 {
				if s := scalarOrArrayString(kv.Value); s != "" {
					reqIDRaw, reqIDPrio = s, 5
				}
			}
		}
	}
	httpMethod := httpMethodPrimary
	if httpMethod == "" {
		httpMethod = httpMethodFallback
	}
	httpRoute := httpRoutePrimary
	if httpRoute == "" {
		httpRoute = httpRouteFallback
	}
	httpStatus := int(httpStatusPrimary)
	if !hasStatusPrimary && hasStatusFallback {
		httpStatus = int(httpStatusFallback)
	}
	if reqID == "" && reqIDRaw != "" {
		reqID = normalizeBerthRequestID(reqIDRaw)
	}

	kind := spanKindString(sp.Kind)
	status := spanStatusString(sp.GetStatus().GetCode())
	statusMsg := truncateStr(sp.GetStatus().GetMessage(), maxErrorMsgBytes)
	isError := sp.GetStatus().GetCode() == tracepb.Status_STATUS_CODE_ERROR || httpStatus >= 500
	if isError {
		status = "error"
	}

	var errType, errMsg string
	hasException := false
	for _, ev := range sp.GetEvents() {
		if isExceptionSpanEvent(ev) {
			hasException = true
			for _, kv := range ev.GetAttributes() {
				if kv == nil || kv.Value == nil {
					continue
				}
				switch kv.Key {
				case "exception.type":
					if errType == "" {
						if t := anyValueToString(kv.Value); t != "" {
							errType = truncateStr(t, maxErrorMsgBytes)
						}
					}
				case "exception.message":
					if errMsg == "" {
						if m := anyValueToString(kv.Value); m != "" {
							errMsg = truncateStr(m, maxErrorMsgBytes)
						}
					}
				}
			}
		}
	}
	if errMsg == "" && isError && statusMsg != "" {
		errMsg = statusMsg
	}

	op := normalizeOperation(httpMethod, httpRoute, rpcSvc, rpcMethod, sp.Name)
	isEntry := sp.Kind == tracepb.Span_SPAN_KIND_SERVER || sp.Kind == tracepb.Span_SPAN_KIND_CONSUMER || parentID == ""

	return parsedSpan{
		traceID:      traceID,
		spanID:       spanID,
		parentSpanID: parentID,
		serviceName:  svcName,
		name:         truncateStr(sp.Name, 256),
		kind:         kind,
		startNS:      startNS,
		endNS:        endNS,
		durationUS:   durUS,
		status:       status,
		statusMsg:    statusMsg,
		isError:      isError,
		hasException: hasException,
		isEntry:      isEntry,
		httpMethod:   truncateStr(httpMethod, 32),
		httpRoute:    truncateStr(httpRoute, 128),
		httpStatus:   httpStatus,
		operation:    op,
		errorType:    errType,
		errorMessage: errMsg,
		requestID:    reqID,
		raw:          sp,
		fallbackNS:   fallbackNS,
	}, true
}

func scalarOrArrayString(v *commonpb.AnyValue) string {
	if v == nil {
		return ""
	}
	switch x := v.Value.(type) {
	case *commonpb.AnyValue_StringValue:
		return strings.TrimSpace(x.StringValue)
	case *commonpb.AnyValue_ArrayValue:
		if x.ArrayValue == nil {
			return ""
		}
		for _, elem := range x.ArrayValue.Values {
			if elem == nil {
				continue
			}
			if sv, ok := elem.Value.(*commonpb.AnyValue_StringValue); ok {
				if s := strings.TrimSpace(sv.StringValue); s != "" {
					return s
				}
			}
		}
	}
	return ""
}

func anyValueToInt64(v *commonpb.AnyValue) (int64, bool) {
	if v == nil {
		return 0, false
	}
	switch x := v.Value.(type) {
	case *commonpb.AnyValue_IntValue:
		return x.IntValue, true
	case *commonpb.AnyValue_DoubleValue:
		return int64(x.DoubleValue), true
	case *commonpb.AnyValue_StringValue:
		if n, err := strconv.ParseInt(x.StringValue, 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

// normalizeBerthRequestID extracts the trailing request id segment from either a raw
// X-Berth-Request-Id ("Fjwmxyhgzoc") or a full X-Berth-Id ("401a9e65::dep_xxx::Fjwmxyhgzoc").
func normalizeBerthRequestID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if i := strings.LastIndex(s, "::"); i >= 0 {
		s = strings.TrimSpace(s[i+2:])
	}
	if len(s) > 128 {
		return ""
	}
	return s
}

// firstScalarOrArrayString extracts either a scalar string attribute or the first non-empty
// string element of an OTLP ArrayValue (used by Traefik and OTel HTTP header conventions)
// without wrapping array values in "[...]" brackets.
func firstScalarOrArrayString(attrs []*commonpb.KeyValue, keys ...string) string {
	for _, want := range keys {
		for _, kv := range attrs {
			if kv == nil || kv.Key != want || kv.Value == nil {
				continue
			}
			switch v := kv.Value.Value.(type) {
			case *commonpb.AnyValue_StringValue:
				if s := strings.TrimSpace(v.StringValue); s != "" {
					return s
				}
			case *commonpb.AnyValue_ArrayValue:
				if v.ArrayValue == nil {
					continue
				}
				for _, elem := range v.ArrayValue.Values {
					if elem == nil {
						continue
					}
					if sv, ok := elem.Value.(*commonpb.AnyValue_StringValue); ok {
						if s := strings.TrimSpace(sv.StringValue); s != "" {
							return s
						}
					}
				}
			}
		}
	}
	return ""
}

func extractBerthRequestID(attrs []*commonpb.KeyValue, fallback string) string {
	if v := normalizeBerthRequestID(fallback); v != "" {
		return v
	}
	raw := firstScalarOrArrayString(attrs,
		"berth.request_id",
		"berth.id",
		"http.request.header.x_berth_request_id",
		"http.request.header.x-berth-request-id",
		"http.response.header.x_berth_id",
		"http.response.header.x-berth-id",
	)
	return normalizeBerthRequestID(raw)
}

func normalizeOperation(httpMethod, httpRoute, rpcSvc, rpcMethod, spanName string) string {
	var op string
	switch {
	case httpMethod != "" && httpRoute != "":
		op = strings.ToUpper(httpMethod) + " " + httpRoute
	case rpcSvc != "" && rpcMethod != "":
		op = rpcSvc + "/" + rpcMethod
	case strings.TrimSpace(spanName) != "":
		op = strings.TrimSpace(spanName)
	default:
		op = "unknown"
	}
	return truncateStr(op, maxOpNameBytes)
}

func spanKindString(k tracepb.Span_SpanKind) string {
	switch k {
	case tracepb.Span_SPAN_KIND_INTERNAL:
		return "internal"
	case tracepb.Span_SPAN_KIND_SERVER:
		return "server"
	case tracepb.Span_SPAN_KIND_CLIENT:
		return "client"
	case tracepb.Span_SPAN_KIND_PRODUCER:
		return "producer"
	case tracepb.Span_SPAN_KIND_CONSUMER:
		return "consumer"
	default:
		return "unspecified"
	}
}

func spanStatusString(c tracepb.Status_StatusCode) string {
	switch c {
	case tracepb.Status_STATUS_CODE_OK:
		return "ok"
	case tracepb.Status_STATUS_CODE_ERROR:
		return "error"
	default:
		return "unset"
	}
}

func mergeSpanWires(existing []otelwire.SpanWire, incoming []parsedSpan, id verifiedIdentity) (merged []otelwire.SpanWire, addedSpans, addedErrors int) {
	seen := make(map[string]struct{}, len(existing)+len(incoming))
	out := make([]otelwire.SpanWire, 0, len(existing)+len(incoming))
	for _, s := range existing {
		seen[s.SpanID] = struct{}{}
		out = append(out, s)
	}
	for i := range incoming {
		s := &incoming[i]
		if _, dup := seen[s.spanID]; dup {
			continue
		}
		seen[s.spanID] = struct{}{}
		out = append(out, s.toWire(id))
		addedSpans++
		if s.isError {
			addedErrors++
		}
	}
	return out, addedSpans, addedErrors
}

// trimSpans caps a trace at limit spans, always preserving root spans, all error spans,
// and then the slowest remaining spans. Output is sorted chronologically by StartUnixNS.
func trimSpans(spans []otelwire.SpanWire, limit int) []otelwire.SpanWire {
	if len(spans) <= limit {
		sort.Slice(spans, func(i, j int) bool { return spans[i].StartUnixNS < spans[j].StartUnixNS })
		return spans
	}
	var roots, errs, rest []otelwire.SpanWire
	for _, s := range spans {
		switch {
		case s.ParentSpanID == "":
			roots = append(roots, s)
		case s.Status == "error" || spanWireHasException(s):
			errs = append(errs, s)
		default:
			rest = append(rest, s)
		}
	}
	sort.Slice(errs, func(i, j int) bool { return errs[i].DurationUS > errs[j].DurationUS })
	sort.Slice(rest, func(i, j int) bool { return rest[i].DurationUS > rest[j].DurationUS })

	out := make([]otelwire.SpanWire, 0, limit)
	appendCapped := func(src []otelwire.SpanWire) {
		for _, s := range src {
			if len(out) >= limit {
				return
			}
			out = append(out, s)
		}
	}
	appendCapped(roots)
	appendCapped(errs)
	appendCapped(rest)

	sort.Slice(out, func(i, j int) bool { return out[i].StartUnixNS < out[j].StartUnixNS })
	return out
}

var priorityAttrPrefixes = []string{
	"http.", "url.", "db.", "rpc.", "messaging.", "exception.", "error.",
	"berth.", "service.", "net.", "server.", "client.", "traefik.", "peer.", "code.",
}

func isPriorityAttr(k string) bool {
	for _, p := range priorityAttrPrefixes {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	return false
}

// jsonInvalidUTF8Bytes is the exact byte length encoding/json emits for each invalid UTF-8
// byte in the active Go toolchain/GOEXPERIMENT configuration (3 bytes for literal UTF-8 U+FFFD
// under Go 1.27's jsonv2 engine, or 6 bytes for \ufffd under the v1 encoder).
var jsonInvalidUTF8Bytes = func() int {
	if b, err := json.Marshal(string([]byte{0xff})); err == nil && len(b) > 2 {
		return len(b) - 2
	}
	return 6
}()

// jsonStringBytes returns the exact byte length of json.Marshal(s) (with HTML escaping enabled),
// avoiding repeated json.Marshal allocations during attribute and event budget trimming.
func jsonStringBytes(s string) int {
	n := 2 // surrounding quotes
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			switch b {
			case '"', '\\', '\n', '\r', '\t', '\b', '\f':
				n += 2
			case '<', '>', '&':
				n += 6 // \u003c, \u003e, \u0026
			default:
				if b < 0x20 {
					n += 6 // \u00xx
				} else {
					n++
				}
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			n += jsonInvalidUTF8Bytes
		} else if r == '\u2028' || r == '\u2029' {
			n += 6 // \u2028, \u2029
		} else {
			n += size
		}
		i += size
	}
	return n
}

func jsonMapBytes(m map[string]string) int {
	if len(m) == 0 {
		return 2
	}
	n := 2 + len(m) - 1 // "{}" + commas between entries
	for k, v := range m {
		n += jsonStringBytes(k) + 1 + jsonStringBytes(v) // key:val
	}
	return n
}

func int64DecimalBytes(v int64) int {
	var u uint64
	n := 0
	if v < 0 {
		n = 1
		u = uint64(-(v + 1)) + 1
	} else {
		u = uint64(v)
	}
	for {
		n++
		u /= 10
		if u == 0 {
			return n
		}
	}
}

// jsonSpanEventBytes returns the exact byte length of json.Marshal(ev) for core.OTelSpanEvent.
func jsonSpanEventBytes(ev core.OTelSpanEvent) int {
	// {"name":<str>,"time_unix_ns":<int>[, "attributes":<map>]}
	n := 25 + jsonStringBytes(ev.Name) + int64DecimalBytes(ev.TimeUnixNS)
	if len(ev.Attributes) > 0 {
		n += 14 + jsonMapBytes(ev.Attributes) // ,"attributes":<map>
	}
	return n
}

// trimSpanAttributes flattens attributes to map[string]string and enforces a <= budget JSON size.
func trimSpanAttributes(kvs []*commonpb.KeyValue, budget int) map[string]string {
	if len(kvs) == 0 || budget < 2 {
		return nil
	}
	type pair struct {
		k, v string
		prio bool
	}
	pairs := make([]pair, 0, len(kvs))
	for _, kv := range kvs {
		if kv == nil || kv.Key == "" {
			continue
		}
		v := anyValueToString(kv.GetValue())
		if len(v) > 1024 {
			v = truncateUTF8(v, 1024)
		}
		pairs = append(pairs, pair{k: kv.Key, v: v, prio: isPriorityAttr(kv.Key)})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].prio != pairs[j].prio {
			return pairs[i].prio
		}
		return pairs[i].k < pairs[j].k
	})
	out := make(map[string]string, len(pairs))
	used := 2 // "{}"
	for _, p := range pairs {
		vLen := jsonStringBytes(p.v)
		if oldV, exists := out[p.k]; exists {
			delta := vLen - jsonStringBytes(oldV)
			if used+delta > budget {
				continue
			}
			out[p.k] = p.v
			used += delta
			continue
		}
		cost := jsonStringBytes(p.k) + 1 + vLen
		if len(out) > 0 {
			cost++ // comma
		}
		if used+cost > budget {
			continue
		}
		out[p.k] = p.v
		used += cost
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func isExceptionSpanEvent(ev *tracepb.Span_Event) bool {
	if ev == nil {
		return false
	}
	if ev.Name == "exception" {
		return true
	}
	for _, kv := range ev.Attributes {
		if kv == nil {
			continue
		}
		switch kv.Key {
		case "exception.type", "exception.message", "exception.stacktrace":
			if anyValueToString(kv.GetValue()) != "" {
				return true
			}
		}
	}
	return false
}

func spanWireHasException(s otelwire.SpanWire) bool {
	for _, ev := range s.Events {
		if ev.Name == "exception" {
			return true
		}
		if ev.Attributes["exception.type"] != "" || ev.Attributes["exception.message"] != "" || ev.Attributes["exception.stacktrace"] != "" {
			return true
		}
	}
	return false
}

// trimExceptionEventAttributes preserves redacted exception.type, exception.message (up to 2 KiB),
// and exception.stacktrace (up to 16 KiB) within the given JSON byte budget.
func trimExceptionEventAttributes(kvs []*commonpb.KeyValue, budget int) map[string]string {
	if len(kvs) == 0 || budget <= 16 {
		return nil
	}
	out := make(map[string]string, len(kvs))
	// Pull priority exception fields first with dedicated bounds.
	var extra []*commonpb.KeyValue
	for _, kv := range kvs {
		if kv == nil || kv.Key == "" {
			continue
		}
		switch kv.Key {
		case "exception.type":
			out[kv.Key] = truncateUTF8(anyValueToString(kv.GetValue()), maxErrorMsgBytes)
		case "exception.message":
			out[kv.Key] = truncateUTF8(anyValueToString(kv.GetValue()), maxExceptionMessageBytes)
		case "exception.stacktrace":
			out[kv.Key] = truncateStacktraceUTF8(anyValueToString(kv.GetValue()), maxExceptionStacktraceBytes)
		default:
			extra = append(extra, kv)
		}
	}
	curBytes := jsonMapBytes(out)
	// Fit optional extra event attributes if remaining budget allows.
	if curBytes < budget-64 && len(extra) > 0 {
		for k, v := range trimSpanAttributes(extra, min(budget-curBytes-32, 1024)) {
			if _, exists := out[k]; !exists {
				cost := jsonStringBytes(k) + 1 + jsonStringBytes(v)
				if len(out) > 0 {
					cost++
				}
				if curBytes+cost <= budget {
					out[k] = v
					curBytes += cost
				}
			}
		}
	}
	if curBytes <= budget {
		if len(out) == 0 {
			return nil
		}
		return out
	}
	// Drop non-core keys first.
	for k := range out {
		if k != "exception.type" && k != "exception.message" && k != "exception.stacktrace" {
			delete(out, k)
		}
	}
	curBytes = jsonMapBytes(out)
	for _, key := range []string{"exception.stacktrace", "exception.message"} {
		if curBytes <= budget {
			break
		}
		v, ok := out[key]
		if !ok || len(v) == 0 {
			continue
		}
		baseWithoutVal := curBytes - jsonStringBytes(v)
		maxValBytes := budget - baseWithoutVal
		// Binary search the longest UTF-8 slice whose JSON encoding fits budget,
		// preserving the tail for Python tracebacks and the prefix otherwise.
		lo, hi := 0, len(v)
		best := ""
		bestLen := 2 // ""
		for lo <= hi {
			mid := (lo + hi) / 2
			var cand string
			if key == "exception.stacktrace" {
				cand = truncateStacktraceUTF8(v, mid)
			} else {
				cand = truncateUTF8(v, mid)
			}
			cl := jsonStringBytes(cand)
			if cl <= maxValBytes {
				best = cand
				bestLen = cl
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		out[key] = best
		curBytes = baseWithoutVal + bestLen
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func clampEventTimeNS(raw uint64, spanStartNS, nowNS int64) int64 {
	minNS := nowNS - int64(maxEventClockPast)
	maxNS := nowNS + int64(maxEventClockFuture)
	inWindow := func(ns int64) bool {
		return ns > 0 && ns >= minNS && ns <= maxNS
	}
	if raw > 0 && raw <= math.MaxInt64 {
		if ts := int64(raw); inWindow(ts) {
			return ts
		}
	}
	if inWindow(spanStartNS) {
		return spanStartNS
	}
	return nowNS
}

// trimSpanEvents keeps exception events first (and others if budget permits) capped at <= budget JSON bytes.
func trimSpanEvents(evs []*tracepb.Span_Event, budget int, spanStartNS, nowNS int64) []core.OTelSpanEvent {
	if len(evs) == 0 || budget < 2 {
		return nil
	}
	type orderedEv struct {
		ev    *tracepb.Span_Event
		isExc bool
	}
	ordered := make([]orderedEv, 0, len(evs))
	for _, ev := range evs {
		if isExceptionSpanEvent(ev) {
			ordered = append(ordered, orderedEv{ev: ev, isExc: true})
		}
	}
	for _, ev := range evs {
		if ev != nil && !isExceptionSpanEvent(ev) {
			ordered = append(ordered, orderedEv{ev: ev, isExc: false})
		}
	}
	var out []core.OTelSpanEvent
	used := 2 // "[]"
	for _, item := range ordered {
		ev := item.ev
		rem := budget - used - 64
		if rem <= 32 {
			break
		}
		var attrs map[string]string
		if len(ev.Attributes) > 0 {
			if item.isExc {
				attrs = trimExceptionEventAttributes(ev.Attributes, rem)
			} else {
				attrs = trimSpanAttributes(ev.Attributes, min(rem, 1536))
			}
		}
		we := core.OTelSpanEvent{
			Name:       truncateStr(ev.Name, 128),
			TimeUnixNS: clampEventTimeNS(ev.TimeUnixNano, spanStartNS, nowNS),
			Attributes: attrs,
		}
		evCost := jsonSpanEventBytes(we)
		if len(out) > 0 {
			evCost++ // comma
		}
		if used+evCost > budget {
			// If even a single exception event is over budget, shrink its stacktrace to fit.
			if len(out) == 0 && len(we.Attributes) > 0 {
				we.Attributes = trimExceptionEventAttributes(ev.Attributes, max(budget-128, 64))
				if 2+jsonSpanEventBytes(we) <= budget {
					out = append(out, we)
				}
			}
			break
		}
		out = append(out, we)
		used += evCost
	}
	return out
}

func estimateTraceBytes(tb *otelwire.TraceBundle) int {
	sz := 256 + len(tb.RootSpanName) + len(tb.ErrorMessage)
	for _, s := range tb.Spans {
		sz += 160 + len(s.Name) + len(s.StatusMessage)
		for k, v := range s.Attributes {
			sz += len(k) + len(v) + 6
		}
		for _, ev := range s.Events {
			sz += 48 + len(ev.Name)
			for k, v := range ev.Attributes {
				sz += len(k) + len(v) + 6
			}
		}
	}
	return sz
}

// retainedTraceBytes estimates the heap behind a retained trace. Unlike the uplink size it
// counts struct, slice and map overhead, which dominates spans with many short attributes.
func retainedTraceBytes(tb *otelwire.TraceBundle) int {
	const (
		traceOverhead = 1024
		spanOverhead  = 448
		eventOverhead = 96
		mapOverhead   = 64
		entryOverhead = 80
	)
	attrs := func(m map[string]string) int {
		if m == nil {
			return 0
		}
		n := mapOverhead
		for k, v := range m {
			n += entryOverhead + len(k) + len(v)
		}
		return n
	}
	sz := traceOverhead + len(tb.RootSpanName) + len(tb.HTTPRoute) + len(tb.ErrorMessage)
	for _, s := range tb.Spans {
		sz += spanOverhead + len(s.Name) + len(s.StatusMessage) + attrs(s.Attributes)
		for _, ev := range s.Events {
			sz += eventOverhead + len(ev.Name) + attrs(ev.Attributes)
		}
	}
	return sz
}

func attrString(kvs []*commonpb.KeyValue, key string) string {
	for _, kv := range kvs {
		if kv.GetKey() == key {
			return anyValueToString(kv.GetValue())
		}
	}
	return ""
}

func firstAttrString(kvs []*commonpb.KeyValue, keys ...string) string {
	for _, k := range keys {
		if v := attrString(kvs, k); v != "" {
			return v
		}
	}
	return ""
}

func firstAttrInt(kvs []*commonpb.KeyValue, keys ...string) int64 {
	for _, k := range keys {
		for _, kv := range kvs {
			if kv.GetKey() == k && kv.GetValue() != nil {
				switch v := kv.Value.Value.(type) {
				case *commonpb.AnyValue_IntValue:
					return v.IntValue
				case *commonpb.AnyValue_DoubleValue:
					return int64(v.DoubleValue)
				case *commonpb.AnyValue_StringValue:
					if n, err := strconv.ParseInt(v.StringValue, 10, 64); err == nil {
						return n
					}
				}
			}
		}
	}
	return 0
}

func anyValueToString(v *commonpb.AnyValue) string {
	if v == nil {
		return ""
	}
	switch x := v.Value.(type) {
	case *commonpb.AnyValue_StringValue:
		return x.StringValue
	case *commonpb.AnyValue_BoolValue:
		return strconv.FormatBool(x.BoolValue)
	case *commonpb.AnyValue_IntValue:
		return strconv.FormatInt(x.IntValue, 10)
	case *commonpb.AnyValue_DoubleValue:
		return strconv.FormatFloat(x.DoubleValue, 'f', -1, 64)
	case *commonpb.AnyValue_BytesValue:
		return hex.EncodeToString(x.BytesValue)
	case *commonpb.AnyValue_ArrayValue:
		if x.ArrayValue == nil {
			return "[]"
		}
		parts := make([]string, 0, len(x.ArrayValue.Values))
		for _, item := range x.ArrayValue.Values {
			parts = append(parts, anyValueToString(item))
		}
		return "[" + strings.Join(parts, ",") + "]"
	case *commonpb.AnyValue_KvlistValue:
		if x.KvlistValue == nil {
			return "{}"
		}
		parts := make([]string, 0, len(x.KvlistValue.Values))
		for _, kv := range x.KvlistValue.Values {
			parts = append(parts, fmt.Sprintf("%s=%s", kv.GetKey(), anyValueToString(kv.GetValue())))
		}
		return "{" + strings.Join(parts, ",") + "}"
	default:
		return ""
	}
}

func truncateStr(s string, maxLen int) string {
	return truncateUTF8(s, maxLen)
}
