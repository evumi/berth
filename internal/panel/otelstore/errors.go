package otelstore

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/panel/ids"
)

const (
	maxSampleMessageBytes    = 2 << 10  // 2 KiB
	maxSampleStacktraceBytes = 16 << 10 // 16 KiB
	maxSampleAttrsBytes      = 6 << 10  // 6 KiB (accommodates sanitized breadcrumbs JSON)
	maxBreadcrumbsAttrBytes  = 3 << 10  // 3 KiB
	maxSampleRouteBytes      = 256
	hourMS                   = int64(3_600_000)
	minuteMS                 = int64(60_000)
	regressionNoDeployGrace  = int64(60_000) // 60s grace when deployment_id is absent
	regressionDeploySkewMS   = int64(5_000)  // 5s clock-skew tolerance on newer deployment
	listBucketsWindow        = 24 * time.Hour
	detailBucketsWindow      = 14 * 24 * time.Hour
	errorEvents1mRetainDays  = 7
)

// ErrorFilter narrows QueryErrors results within one organization's traces.db.
type ErrorFilter struct {
	ProjectID         string
	ProjectServiceIDs []string
	ServiceID         string
	EnvironmentID     string
	Status            string // open | regressed | resolved | ignored | unresolved | all
	Query             string
	From              time.Time
	To                time.Time
	Sort              string // last_seen | first_seen | count
	Limit             int
	Cursor            string
}

// ErrorUpdate modifies mutable workflow fields on one error issue.
type ErrorUpdate struct {
	Status                 *string
	AssignedTo             *string
	ResolvedInDeploymentID string
	ResolvedInDeploymentAt int64
	Now                    time.Time
}

// RecentErrorIssue is a newly seen or recently regressed error issue returned for alerting.
type RecentErrorIssue struct {
	ID               string
	ServiceID        string
	EnvironmentID    string
	ErrorType        string
	Title            string
	Culprit          string
	Status           string
	TotalCount       int64
	LastDeploymentID string
	LastCommitSHA    string
	SampleTraceID    string
	FirstSeenAt      time.Time
	RegressedAt      time.Time
	LastSeenAt       time.Time
}

// ErrorSpikeSummary aggregates recent exception counts and top issue context for alerting.
type ErrorSpikeSummary struct {
	Count         int64
	TopIssueID    string
	TopErrorType  string
	TopTitle      string
	TopCulprit    string
	TopCommitSHA  string
	SampleTraceID string
}

type extractedErrorEvent struct {
	orgID               string
	projectID           string
	serviceID           string
	environmentID       string
	deploymentID        string
	deploymentCreatedAt int64
	commitSHA           string
	traceID             string
	spanID              string
	eventTsMs           int64
	errorType           string
	message             string
	stacktrace          string
	route               string
	spanName            string
	attrsJSON           string
}

// clampErrorTimestampMS selects the first timestamp among event, span, trace, or now
// that lies within [now - DefaultRetentionDays, now + clockSkewFuture].
func clampErrorTimestampMS(evNS, spanNS, traceNS int64, now time.Time) int64 {
	minNS := now.Add(-time.Duration(DefaultRetentionDays) * 24 * time.Hour).UnixNano()
	maxNS := now.Add(clockSkewFuture).UnixNano()
	for _, ns := range []int64{evNS, spanNS, traceNS} {
		if ns > 0 && ns >= minNS && ns <= maxNS {
			return ns / 1e6
		}
	}
	return now.UTC().UnixMilli()
}

func bundlesHaveErrorCandidates(bundles []otelwire.TraceBundle) bool {
	for _, tb := range bundles {
		if normalizeStatus(tb.Status) == "error" {
			return true
		}
		for _, sp := range tb.Spans {
			if normalizeStatus(sp.Status) == "error" {
				return true
			}
			for _, ev := range sp.Events {
				if isWireExceptionEvent(ev) {
					return true
				}
			}
		}
	}
	return false
}

const (
	maxBatchSourceMaps      = 8
	maxBatchSourceMapsTotal = 32
)

var ingestSourceMapDecodeTimeout = 250 * time.Millisecond

type ingestSourceMapKey struct {
	serviceID    string
	commitSHA    string
	deploymentID string
	filePath     string
}

func resolveSpanMeta(tb otelwire.TraceBundle, sp otelwire.SpanWire) (projectID, svcID, envID, depID string, depCreatedAt int64, sha string) {
	svcID = sp.ServiceID
	if svcID == "" {
		svcID = tb.ServiceID
	}
	envID = sp.EnvironmentID
	if envID == "" {
		envID = tb.EnvironmentID
	}
	projectID = sp.ProjectID
	if projectID == "" && svcID == tb.ServiceID {
		projectID = tb.ProjectID
	}
	depID = sp.DeploymentID
	if depID == "" && svcID == tb.ServiceID {
		depID = tb.DeploymentID
	}
	depCreatedAt = sp.DeploymentCreatedAtNS
	if depCreatedAt == 0 && depID != "" && depID == tb.DeploymentID {
		depCreatedAt = tb.DeploymentCreatedAtNS
	}
	sha = sp.CommitSHA
	if sha == "" && depID != "" && depID == tb.DeploymentID {
		sha = tb.CommitSHA
	}
	return projectID, svcID, envID, depID, depCreatedAt, sha
}

func truncateExceptionStacktrace(rawStack string) string {
	if len(rawStack) > maxSampleStacktraceBytes && isPythonTraceback(rawStack) {
		// Preserve innermost raising frames at the tail of deep Python tracebacks.
		return truncateTailUTF8(rawStack, maxSampleStacktraceBytes)
	}
	return truncateUTF8(rawStack, maxSampleStacktraceBytes)
}

// preloadTraceSourceMaps resolves and decodes any SourceMaps needed for error stacktraces in
// traces BEFORE acquiring h.writeMu.Lock() or starting the traces.db SQLite write transaction.
func (h *orgHandle) preloadTraceSourceMaps(ctx context.Context, traces []otelwire.TraceBundle, now time.Time) (map[ingestSourceMapKey]*SourceMap, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var candidates []ingestSourceMapKey
	seen := map[ingestSourceMapKey]struct{}{}
	for _, tb := range traces {
		traceSeen := 0
		for _, sp := range tb.Spans {
			_, svcID, _, depID, _, sha := resolveSpanMeta(tb, sp)
			if svcID == "" || (sha == "" && depID == "") {
				continue
			}
			for _, ev := range sp.Events {
				if !isWireExceptionEvent(ev) {
					continue
				}
				rawStack := ev.Attributes["exception.stacktrace"]
				if strings.TrimSpace(rawStack) == "" {
					continue
				}
				stack := truncateExceptionStacktrace(rawStack)
				for _, fp := range extractStacktraceFilePaths(stack) {
					k := ingestSourceMapKey{
						serviceID:    svcID,
						commitSHA:    sha,
						deploymentID: depID,
						filePath:     fp,
					}
					if _, dup := seen[k]; dup {
						continue
					}
					if traceSeen >= maxBatchSourceMaps || len(candidates) >= maxBatchSourceMapsTotal {
						break
					}
					seen[k] = struct{}{}
					candidates = append(candidates, k)
					traceSeen++
				}
			}
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	type resolvedCandidate struct {
		key   ingestSourceMapKey
		smKey sourceMapKey
	}
	var (
		resolved []resolvedCandidate
		openErr  error
	)
	func() {
		h.writeMu.RLock()
		defer h.writeMu.RUnlock()

		db, derr := h.getTracesReadDB(ctx, now)
		if derr != nil {
			openErr = derr
			return
		}
		if db == nil || !hasSourceMapSchema(ctx, db) {
			return
		}
		for _, cand := range candidates {
			rels := []string{cand.commitSHA, cand.deploymentID}
			if smKey, ok := resolveSourceMap(ctx, db, h.orgID, cand.serviceID, rels, cand.filePath); ok {
				resolved = append(resolved, resolvedCandidate{key: cand, smKey: smKey})
			}
		}
	}()
	if openErr != nil {
		return nil, openErr
	}
	if len(resolved) == 0 {
		return nil, nil
	}

	// Best-effort bounded decode outside any lock/transaction so a saturated decode slot pool
	// never stalls OTLP trace ingestion.
	symCtx, cancel := context.WithTimeout(ctx, ingestSourceMapDecodeTimeout)
	defer cancel()

	memo := SourceMapMemo{}
	out := make(map[ingestSourceMapKey]*SourceMap, len(resolved))
	for _, rc := range resolved {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if symCtx.Err() != nil {
			break
		}
		sm, err := loadSourceMap(symCtx, func(fctx context.Context, k sourceMapKey) ([]byte, error) {
			return h.fetchSourceMapBlob(fctx, k, now)
		}, rc.smKey, memo)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err == nil && sm != nil {
			out[rc.key] = sm
		}
	}
	return out, nil
}

func upsertErrorEventsForTrace(ctx context.Context, tx *sql.Tx, orgID string, tb otelwire.TraceBundle, insertedSpans []otelwire.SpanWire, summaryInserted bool, preloadedMaps map[ingestSourceMapKey]*SourceMap, now time.Time) error {
	events := extractErrorEvents(orgID, tb, insertedSpans, summaryInserted, now)
	if len(events) == 0 {
		return nil
	}
	for _, ev := range events {
		if len(preloadedMaps) > 0 && ev.stacktrace != "" && (ev.commitSHA != "" || ev.deploymentID != "") {
			if sym, n := SymbolicateStacktrace(ev.stacktrace, func(fp string) *SourceMap {
				return preloadedMaps[ingestSourceMapKey{
					serviceID:    ev.serviceID,
					commitSHA:    ev.commitSHA,
					deploymentID: ev.deploymentID,
					filePath:     fp,
				}]
			}); n > 0 {
				ev.stacktrace = truncateUTF8(sym, maxSampleStacktraceBytes)
			}
		}
		if err := upsertExtractedError(ctx, tx, ev, now); err != nil {
			return err
		}
	}
	return nil
}

func extractErrorEvents(orgID string, tb otelwire.TraceBundle, insertedSpans []otelwire.SpanWire, summaryInserted bool, now time.Time) []extractedErrorEvent {
	var out []extractedErrorEvent
	svcHasExplicit := map[string]bool{}
	fallbackBySvc := map[string]otelwire.SpanWire{}
	fallbackScore := map[string]int{}

	// Pass 1: extract every explicit OTel exception event on newly inserted spans.
	for _, sp := range insertedSpans {
		projID, svcID, envID, depID, depCreatedAt, sha := resolveSpanMeta(tb, sp)
		if svcID == "" {
			continue
		}
		svcKey := svcID + "|" + envID
		route := spanRoute(sp, tb)
		httpStatus := spanHTTPStatus(sp, tb, svcID == tb.ServiceID)

		for _, ev := range sp.Events {
			if !isWireExceptionEvent(ev) {
				continue
			}
			svcHasExplicit[svcKey] = true
			errType := strings.TrimSpace(ev.Attributes["exception.type"])
			if errType == "" {
				errType = strings.TrimSpace(sp.Attributes["error.type"])
			}
			if errType == "" && httpStatus >= 500 {
				errType = fmt.Sprintf("HTTP %d", httpStatus)
			}
			if errType == "" {
				errType = "Exception"
			}
			msg := strings.TrimSpace(ev.Attributes["exception.message"])
			if msg == "" {
				msg = strings.TrimSpace(sp.StatusMessage)
			}
			if msg == "" {
				msg = strings.TrimSpace(sp.Name)
			}
			stack := truncateExceptionStacktrace(ev.Attributes["exception.stacktrace"])
			out = append(out, extractedErrorEvent{
				orgID:               orgID,
				projectID:           projID,
				serviceID:           svcID,
				environmentID:       envID,
				deploymentID:        depID,
				deploymentCreatedAt: depCreatedAt,
				commitSHA:           sha,
				traceID:             tb.TraceID,
				spanID:              strings.ToLower(strings.TrimSpace(sp.SpanID)),
				eventTsMs:           clampErrorTimestampMS(ev.TimeUnixNS, sp.StartUnixNS, tb.StartedAtNS, now),
				errorType:           errType,
				message:             truncateUTF8(msg, maxSampleMessageBytes),
				stacktrace:          stack,
				route:               truncateUTF8(route, maxSampleRouteBytes),
				spanName:            sp.Name,
				attrsJSON:           buildSampleAttrsJSON(sp.Attributes, ev.Attributes),
			})
		}

		// Track best error-status span per (service, env) as fallback when no explicit exception event exists.
		if normalizeStatus(sp.Status) == "error" {
			score := 1
			if sp.Attributes["error.type"] != "" {
				score += 4
			}
			if strings.TrimSpace(sp.StatusMessage) != "" {
				score += 3
			}
			if httpStatus >= 500 {
				score += 2
			}
			if sp.Kind == "server" || sp.Kind == "consumer" || sp.ParentSpanID == "" {
				score += 1
			}
			if score > fallbackScore[svcKey] {
				fallbackScore[svcKey] = score
				fallbackBySvc[svcKey] = sp
			}
		}
	}

	// Pass 2: emit HTTP 5xx / error-span fallback when a service had error spans with no explicit exception event.
	for svcKey, sp := range fallbackBySvc {
		if svcHasExplicit[svcKey] {
			continue
		}
		projID, svcID, envID, depID, depCreatedAt, sha := resolveSpanMeta(tb, sp)
		if svcID == "" {
			continue
		}
		route := spanRoute(sp, tb)
		httpStatus := spanHTTPStatus(sp, tb, svcID == tb.ServiceID)
		errType := strings.TrimSpace(sp.Attributes["error.type"])
		if errType == "" && svcID == tb.ServiceID && strings.TrimSpace(tb.ErrorType) != "" {
			errType = strings.TrimSpace(tb.ErrorType)
		}
		if errType == "" && httpStatus >= 500 {
			errType = fmt.Sprintf("HTTP %d", httpStatus)
		}
		if errType == "" {
			errType = "Error"
		}
		msg := strings.TrimSpace(sp.StatusMessage)
		if msg == "" && svcID == tb.ServiceID && strings.TrimSpace(tb.ErrorMessage) != "" {
			msg = strings.TrimSpace(tb.ErrorMessage)
		}
		if msg == "" {
			if httpStatus >= 500 {
				label := route
				if label == "" {
					label = sp.Name
				}
				msg = fmt.Sprintf("%s (HTTP %d)", strings.TrimSpace(label), httpStatus)
			} else {
				msg = sp.Name
			}
		}
		out = append(out, extractedErrorEvent{
			orgID:               orgID,
			projectID:           projID,
			serviceID:           svcID,
			environmentID:       envID,
			deploymentID:        depID,
			deploymentCreatedAt: depCreatedAt,
			commitSHA:           sha,
			traceID:             tb.TraceID,
			spanID:              strings.ToLower(strings.TrimSpace(sp.SpanID)),
			eventTsMs:           clampErrorTimestampMS(0, sp.StartUnixNS, tb.StartedAtNS, now),
			errorType:           errType,
			message:             truncateUTF8(msg, maxSampleMessageBytes),
			stacktrace:          "",
			route:               truncateUTF8(route, maxSampleRouteBytes),
			spanName:            sp.Name,
			attrsJSON:           buildSampleAttrsJSON(sp.Attributes, nil),
		})
	}

	// Pass 3: summary-only error trace bundle (no spans attached).
	if len(tb.Spans) == 0 && summaryInserted && normalizeStatus(tb.Status) == "error" && tb.ServiceID != "" {
		errType := strings.TrimSpace(tb.ErrorType)
		if errType == "" && tb.HTTPStatus >= 500 {
			errType = fmt.Sprintf("HTTP %d", tb.HTTPStatus)
		}
		if errType == "" {
			errType = "Error"
		}
		msg := strings.TrimSpace(tb.ErrorMessage)
		if msg == "" {
			msg = tb.RootSpanName
		}
		route := tb.HTTPRoute
		if tb.HTTPMethod != "" && route != "" {
			route = strings.ToUpper(tb.HTTPMethod) + " " + route
		}
		out = append(out, extractedErrorEvent{
			orgID:               orgID,
			projectID:           tb.ProjectID,
			serviceID:           tb.ServiceID,
			environmentID:       tb.EnvironmentID,
			deploymentID:        tb.DeploymentID,
			deploymentCreatedAt: tb.DeploymentCreatedAtNS,
			commitSHA:           tb.CommitSHA,
			traceID:             tb.TraceID,
			spanID:              "",
			eventTsMs:           clampErrorTimestampMS(0, 0, tb.StartedAtNS, now),
			errorType:           errType,
			message:             truncateUTF8(msg, maxSampleMessageBytes),
			stacktrace:          "",
			route:               truncateUTF8(route, maxSampleRouteBytes),
			spanName:            tb.RootSpanName,
			attrsJSON:           "{}",
		})
	}

	return out
}

func isWireExceptionEvent(ev core.OTelSpanEvent) bool {
	if ev.Name == "exception" {
		return true
	}
	return ev.Attributes["exception.type"] != "" || ev.Attributes["exception.message"] != "" || ev.Attributes["exception.stacktrace"] != ""
}

func spanRoute(sp otelwire.SpanWire, tb otelwire.TraceBundle) string {
	method := firstNonEmpty(sp.Attributes["http.request.method"], sp.Attributes["http.method"])
	route := firstNonEmpty(sp.Attributes["http.route"], sp.Attributes["url.template"])
	if route == "" && (sp.ServiceID == "" || sp.ServiceID == tb.ServiceID) {
		route = tb.HTTPRoute
		if method == "" {
			method = tb.HTTPMethod
		}
	}
	if method != "" && route != "" {
		return strings.ToUpper(method) + " " + route
	}
	return route
}

func spanHTTPStatus(sp otelwire.SpanWire, tb otelwire.TraceBundle, sameSvc bool) int {
	for _, k := range []string{"http.response.status_code", "http.status_code"} {
		if raw := strings.TrimSpace(sp.Attributes[k]); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				return n
			}
		}
	}
	if sameSvc && tb.HTTPStatus > 0 {
		return tb.HTTPStatus
	}
	return 0
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func buildSampleAttrsJSON(spanAttrs, eventAttrs map[string]string) string {
	if len(spanAttrs) == 0 && len(eventAttrs) == 0 {
		return "{}"
	}
	merged := make(map[string]string, min(len(spanAttrs)+len(eventAttrs), 128))
	putAttr := func(k, v string) {
		if k == "" || v == "" {
			return
		}
		if k == "berth.breadcrumbs" {
			// Keep breadcrumbs only when valid JSON within budget; never slice mid-JSON.
			if len(v) <= maxBreadcrumbsAttrBytes && json.Valid([]byte(v)) {
				merged[k] = v
			}
			return
		}
		merged[k] = truncateUTF8(v, 256)
	}
	for k, v := range spanAttrs {
		putAttr(k, v)
	}
	for k, v := range eventAttrs {
		if k == "exception.stacktrace" || k == "exception.message" || k == "exception.type" {
			continue
		}
		putAttr(k, v)
	}
	if len(merged) == 0 {
		return "{}"
	}
	// Select entries within maxSampleAttrsBytes in O(N log N) with a single final json.Marshal:
	// priority keys (http./db./rpc./berth./service.) are retained ahead of arbitrary tags.
	var priority, other []string
	for k := range merged {
		if strings.HasPrefix(k, "http.") || strings.HasPrefix(k, "db.") || strings.HasPrefix(k, "rpc.") || strings.HasPrefix(k, "berth.") || strings.HasPrefix(k, "service.") {
			priority = append(priority, k)
		} else {
			other = append(other, k)
		}
	}
	sort.Strings(priority)
	sort.Strings(other)
	ordered := append(priority, other...)

	selected := make(map[string]string, min(len(ordered), 64))
	usedBytes := 2 // "{}"
	for _, k := range ordered {
		kb, err1 := json.Marshal(k)
		vb, err2 := json.Marshal(merged[k])
		if err1 != nil || err2 != nil {
			continue
		}
		entrySize := len(kb) + 1 + len(vb) // "k":"v"
		if len(selected) > 0 {
			entrySize++ // leading comma
		}
		if usedBytes+entrySize > maxSampleAttrsBytes {
			continue
		}
		selected[k] = merged[k]
		usedBytes += entrySize
	}
	if len(selected) == 0 {
		return "{}"
	}
	b, err := json.Marshal(selected)
	if err != nil || len(b) > maxSampleAttrsBytes {
		return "{}"
	}
	return string(b)
}

func upsertExtractedError(ctx context.Context, tx *sql.Tx, ev extractedErrorEvent, now time.Time) error {
	return upsertExtractedErrorsBatch(ctx, tx, []extractedErrorEvent{ev}, now)
}

type errIssueKey struct {
	orgID         string
	serviceID     string
	environmentID string
	fingerprint   string
}

type errRegCheck struct {
	tsMs                int64
	deploymentID        string
	deploymentCreatedAt int64
}

type aggregatedErrorGroup struct {
	key         errIssueKey
	fp          FingerprintResult
	projectID   string
	count       int64
	firstSeenAt int64
	firstDep    string
	firstSHA    string
	lastSeenAt  int64
	lastDep     string
	lastSHA     string
	sampleTrace string
	sampleSpan  string
	sampleMsg   string
	sampleStack string
	sampleRoute string
	sampleAttrs string
	regChecks   []errRegCheck
	buckets1h   map[int64]int64
	buckets1m   map[int64]int64
}

func checkRegressionTrigger(resolvedAt int64, resolvedDepID string, resolvedDepAt int64, rc errRegCheck) bool {
	if rc.deploymentID != "" {
		if rc.deploymentID != resolvedDepID && rc.tsMs >= resolvedAt-regressionDeploySkewMS {
			switch {
			case rc.deploymentCreatedAt > 0 && resolvedDepAt > 0:
				return rc.deploymentCreatedAt > resolvedDepAt
			case rc.deploymentCreatedAt > 0 && resolvedDepID == "":
				return rc.deploymentCreatedAt >= (resolvedAt-regressionDeploySkewMS)*1e6
			case resolvedDepID != "" && resolvedDepAt == 0:
				return rc.deploymentCreatedAt == 0 || rc.deploymentCreatedAt >= (resolvedAt-regressionDeploySkewMS)*1e6
			case resolvedDepID == "" && rc.tsMs > resolvedAt+regressionNoDeployGrace:
				return true
			}
		}
		return false
	}
	return rc.tsMs > resolvedAt+regressionNoDeployGrace
}

// upsertExtractedErrorsBatch pre-aggregates duplicate error fingerprints and hourly/minute
// bucket counts in memory before persisting them with prepared statements, eliminating
// per-event read/modify/write amplification during error spikes.
func upsertExtractedErrorsBatch(ctx context.Context, tx *sql.Tx, events []extractedErrorEvent, now time.Time) error {
	if len(events) == 0 {
		return nil
	}
	minMS := now.Add(-time.Duration(DefaultRetentionDays) * 24 * time.Hour).UnixMilli()
	maxMS := now.Add(clockSkewFuture).UnixMilli()
	nowMS := now.UTC().UnixMilli()

	groups := make(map[errIssueKey]*aggregatedErrorGroup, min(len(events), 64))
	order := make([]*aggregatedErrorGroup, 0, min(len(events), 64))

	for _, ev := range events {
		if ev.orgID == "" || ev.serviceID == "" {
			continue
		}
		tsMs := ev.eventTsMs
		if tsMs <= 0 || tsMs < minMS || tsMs > maxMS {
			tsMs = nowMS
		}
		fp := ComputeFingerprint(FingerprintInput{
			ErrorType:  ev.errorType,
			Message:    ev.message,
			Stacktrace: ev.stacktrace,
			Route:      ev.route,
			SpanName:   ev.spanName,
		})
		k := errIssueKey{
			orgID:         ev.orgID,
			serviceID:     ev.serviceID,
			environmentID: ev.environmentID,
			fingerprint:   fp.Fingerprint,
		}
		b1h := (tsMs / hourMS) * hourMS
		b1m := (tsMs / minuteMS) * minuteMS

		g := groups[k]
		if g == nil {
			g = &aggregatedErrorGroup{
				key:         k,
				fp:          fp,
				projectID:   ev.projectID,
				count:       1,
				firstSeenAt: tsMs,
				firstDep:    ev.deploymentID,
				firstSHA:    ev.commitSHA,
				lastSeenAt:  tsMs,
				lastDep:     ev.deploymentID,
				lastSHA:     ev.commitSHA,
				sampleTrace: ev.traceID,
				sampleSpan:  ev.spanID,
				sampleMsg:   ev.message,
				sampleStack: ev.stacktrace,
				sampleRoute: ev.route,
				sampleAttrs: ev.attrsJSON,
				regChecks:   []errRegCheck{{tsMs: tsMs, deploymentID: ev.deploymentID, deploymentCreatedAt: ev.deploymentCreatedAt}},
				buckets1h:   map[int64]int64{b1h: 1},
				buckets1m:   map[int64]int64{b1m: 1},
			}
			groups[k] = g
			order = append(order, g)
			continue
		}

		g.count++
		g.buckets1h[b1h]++
		g.buckets1m[b1m]++
		if g.projectID == "" && ev.projectID != "" {
			g.projectID = ev.projectID
		}
		if tsMs < g.firstSeenAt {
			g.firstSeenAt = tsMs
			if ev.deploymentID != "" {
				g.firstDep = ev.deploymentID
			}
			if ev.commitSHA != "" {
				g.firstSHA = ev.commitSHA
			}
		}
		if tsMs >= g.lastSeenAt {
			g.lastSeenAt = tsMs
			if ev.deploymentID != "" {
				g.lastDep = ev.deploymentID
			}
			if ev.commitSHA != "" {
				g.lastSHA = ev.commitSHA
			}
			if ev.traceID != "" {
				g.sampleTrace = ev.traceID
			}
			if ev.spanID != "" {
				g.sampleSpan = ev.spanID
			}
			if ev.message != "" {
				g.sampleMsg = ev.message
			}
			if ev.stacktrace != "" {
				g.sampleStack = ev.stacktrace
			}
			if ev.route != "" {
				g.sampleRoute = ev.route
			}
			if ev.attrsJSON != "" && ev.attrsJSON != "{}" {
				g.sampleAttrs = ev.attrsJSON
			}
		} else if g.sampleStack == "" && ev.stacktrace != "" {
			g.sampleStack = ev.stacktrace
		}
		g.regChecks = append(g.regChecks, errRegCheck{
			tsMs:                tsMs,
			deploymentID:        ev.deploymentID,
			deploymentCreatedAt: ev.deploymentCreatedAt,
		})
	}
	if len(order) == 0 {
		return nil
	}

	selStmt, err := tx.PrepareContext(ctx, `SELECT id, project_id, status, resolved_at, resolved_in_deployment_id, resolved_in_deployment_at, regressed_at,
		first_seen_at, first_deployment_id, first_commit_sha,
		last_seen_at, last_deployment_id, last_commit_sha,
		sample_trace_id, sample_span_id, sample_message, sample_stacktrace, sample_route, sample_attrs_json
		FROM error_issues
		WHERE org_id = ? AND service_id = ? AND environment_id = ? AND fingerprint = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = selStmt.Close() }()

	insIssueStmt, err := tx.PrepareContext(ctx, `INSERT INTO error_issues (
		id, org_id, project_id, service_id, environment_id, fingerprint,
		error_type, title, culprit, status,
		first_seen_at, first_deployment_id, first_commit_sha,
		last_seen_at, last_deployment_id, last_commit_sha,
		total_count, sample_trace_id, sample_span_id, sample_message,
		sample_stacktrace, sample_route, sample_attrs_json
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = insIssueStmt.Close() }()

	updIssueStmt, err := tx.PrepareContext(ctx, `UPDATE error_issues SET
		project_id = ?,
		status = ?,
		regressed_at = ?,
		first_seen_at = ?,
		first_deployment_id = ?,
		first_commit_sha = ?,
		last_seen_at = ?,
		last_deployment_id = ?,
		last_commit_sha = ?,
		total_count = total_count + ?,
		sample_trace_id = ?,
		sample_span_id = ?,
		sample_message = ?,
		sample_stacktrace = ?,
		sample_route = ?,
		sample_attrs_json = ?
		WHERE id = ? AND org_id = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = updIssueStmt.Close() }()

	ins1hStmt, err := tx.PrepareContext(ctx, `INSERT INTO error_buckets_1h(issue_id, org_id, bucket_ts, count)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(issue_id, bucket_ts) DO UPDATE SET count = count + excluded.count`)
	if err != nil {
		return err
	}
	defer func() { _ = ins1hStmt.Close() }()

	ins1mIssueStmt, err := tx.PrepareContext(ctx, `INSERT INTO error_issue_buckets_1m(issue_id, org_id, bucket_ts, count)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(issue_id, bucket_ts) DO UPDATE SET count = count + excluded.count`)
	if err != nil {
		return err
	}
	defer func() { _ = ins1mIssueStmt.Close() }()

	type svc1mKey struct {
		orgID, svcID, envID string
		bucketTS            int64
	}
	svc1mCounts := map[svc1mKey]int64{}

	type existingIssue struct {
		id                     string
		projectID              string
		status                 string
		resolvedAt             int64
		resolvedInDeploymentID string
		resolvedInDeploymentAt int64
		regressedAt            int64
		firstSeenAt            int64
		firstDeploymentID      string
		firstCommitSHA         string
		lastSeenAt             int64
		lastDeploymentID       string
		lastCommitSHA          string
		sampleTraceID          string
		sampleSpanID           string
		sampleMessage          string
		sampleStacktrace       string
		sampleRoute            string
		sampleAttrsJSON        string
	}

	for _, g := range order {
		var ex existingIssue
		err := selStmt.QueryRowContext(ctx, g.key.orgID, g.key.serviceID, g.key.environmentID, g.key.fingerprint).Scan(
			&ex.id, &ex.projectID, &ex.status, &ex.resolvedAt, &ex.resolvedInDeploymentID, &ex.resolvedInDeploymentAt, &ex.regressedAt,
			&ex.firstSeenAt, &ex.firstDeploymentID, &ex.firstCommitSHA,
			&ex.lastSeenAt, &ex.lastDeploymentID, &ex.lastCommitSHA,
			&ex.sampleTraceID, &ex.sampleSpanID, &ex.sampleMessage, &ex.sampleStacktrace, &ex.sampleRoute, &ex.sampleAttrsJSON,
		)

		var issueID string
		issueStatus := core.ErrorStatusOpen
		if errors.Is(err, sql.ErrNoRows) {
			issueID = ids.New(ids.ErrorIssue)
			if _, err := insIssueStmt.ExecContext(ctx,
				issueID, g.key.orgID, g.projectID, g.key.serviceID, g.key.environmentID, g.key.fingerprint,
				g.fp.ErrorType, g.fp.Title, g.fp.Culprit, core.ErrorStatusOpen,
				g.firstSeenAt, g.firstDep, g.firstSHA,
				g.lastSeenAt, g.lastDep, g.lastSHA,
				g.count, g.sampleTrace, g.sampleSpan, g.sampleMsg,
				g.sampleStack, g.sampleRoute, g.sampleAttrs,
			); err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else {
			issueID = ex.id
			newStatus := ex.status
			newRegressedAt := ex.regressedAt
			if ex.status == core.ErrorStatusResolved {
				for _, rc := range g.regChecks {
					if checkRegressionTrigger(ex.resolvedAt, ex.resolvedInDeploymentID, ex.resolvedInDeploymentAt, rc) {
						newStatus = core.ErrorStatusRegressed
						newRegressedAt = max(rc.tsMs, nowMS)
						break
					}
				}
			}
			issueStatus = newStatus

			projID := ex.projectID
			if projID == "" && g.projectID != "" {
				projID = g.projectID
			}
			firstSeen := ex.firstSeenAt
			firstDep := ex.firstDeploymentID
			firstSHA := ex.firstCommitSHA
			if g.firstSeenAt < firstSeen {
				firstSeen = g.firstSeenAt
				if g.firstDep != "" {
					firstDep = g.firstDep
				}
				if g.firstSHA != "" {
					firstSHA = g.firstSHA
				}
			}

			lastSeen := ex.lastSeenAt
			lastDep := ex.lastDeploymentID
			lastSHA := ex.lastCommitSHA
			sampleTrace := ex.sampleTraceID
			sampleSpan := ex.sampleSpanID
			sampleMsg := ex.sampleMessage
			sampleStack := ex.sampleStacktrace
			sampleRoute := ex.sampleRoute
			sampleAttrs := ex.sampleAttrsJSON

			if g.lastSeenAt >= lastSeen {
				lastSeen = g.lastSeenAt
				if g.lastDep != "" {
					lastDep = g.lastDep
				}
				if g.lastSHA != "" {
					lastSHA = g.lastSHA
				}
				if g.sampleTrace != "" {
					sampleTrace = g.sampleTrace
				}
				if g.sampleSpan != "" {
					sampleSpan = g.sampleSpan
				}
				if g.sampleMsg != "" {
					sampleMsg = g.sampleMsg
				}
				if g.sampleStack != "" {
					sampleStack = g.sampleStack
				}
				if g.sampleRoute != "" {
					sampleRoute = g.sampleRoute
				}
				if g.sampleAttrs != "" && g.sampleAttrs != "{}" {
					sampleAttrs = g.sampleAttrs
				}
			} else if sampleStack == "" && g.sampleStack != "" {
				sampleStack = g.sampleStack
			}

			if _, err := updIssueStmt.ExecContext(ctx,
				projID, newStatus, newRegressedAt,
				firstSeen, firstDep, firstSHA,
				lastSeen, lastDep, lastSHA,
				g.count,
				sampleTrace, sampleSpan, sampleMsg, sampleStack, sampleRoute, sampleAttrs,
				issueID, g.key.orgID,
			); err != nil {
				return err
			}
		}

		for b1h, cnt := range g.buckets1h {
			if _, err := ins1hStmt.ExecContext(ctx, issueID, g.key.orgID, b1h, cnt); err != nil {
				return err
			}
		}
		if issueStatus != core.ErrorStatusIgnored {
			for b1m, cnt := range g.buckets1m {
				if _, err := ins1mIssueStmt.ExecContext(ctx, issueID, g.key.orgID, b1m, cnt); err != nil {
					return err
				}
				svc1mCounts[svc1mKey{
					orgID:    g.key.orgID,
					svcID:    g.key.serviceID,
					envID:    g.key.environmentID,
					bucketTS: b1m,
				}] += cnt
			}
		}
	}

	if len(svc1mCounts) > 0 {
		ins1mSvcStmt, err := tx.PrepareContext(ctx, `INSERT INTO error_events_1m(org_id, service_id, environment_id, bucket_ts, count)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(org_id, service_id, environment_id, bucket_ts) DO UPDATE SET count = count + excluded.count`)
		if err != nil {
			return err
		}
		for k, cnt := range svc1mCounts {
			if _, err := ins1mSvcStmt.ExecContext(ctx, k.orgID, k.svcID, k.envID, k.bucketTS, cnt); err != nil {
				_ = ins1mSvcStmt.Close()
				return err
			}
		}
		_ = ins1mSvcStmt.Close()
	}
	return nil
}

type errorCursor struct {
	Sort string `json:"s"`
	V1   int64  `json:"v1"`
	V2   int64  `json:"v2,omitempty"`
	ID   string `json:"id"`
}

func encodeErrorCursor(c errorCursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeErrorCursor(raw, expectedSort string) (errorCursor, error) {
	var c errorCursor
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return c, fmt.Errorf("invalid cursor: %w", core.ErrInvalid)
	}
	if err := json.Unmarshal(b, &c); err != nil || c.ID == "" || c.Sort != expectedSort {
		return c, fmt.Errorf("invalid cursor: %w", core.ErrInvalid)
	}
	return c, nil
}

// QueryErrors lists grouped error issues for one organization with status counts,
// 24h hourly buckets, filtering, sorting, and keyset cursor pagination.
func (s *Store) QueryErrors(ctx context.Context, orgID, orgSlug string, f ErrorFilter) (*core.OTelErrorIssueList, error) {
	empty := &core.OTelErrorIssueList{
		Items: []core.OTelErrorIssue{},
	}
	sortMode := strings.ToLower(strings.TrimSpace(f.Sort))
	if sortMode == "" {
		sortMode = "last_seen"
	}
	switch sortMode {
	case "last_seen", "first_seen", "count":
	default:
		return nil, fmt.Errorf("invalid sort: %w", core.ErrInvalid)
	}
	statusFilter := strings.ToLower(strings.TrimSpace(f.Status))
	switch statusFilter {
	case "", "unresolved", "all",
		core.ErrorStatusOpen, core.ErrorStatusRegressed, core.ErrorStatusResolved, core.ErrorStatusIgnored:
	default:
		return nil, fmt.Errorf("invalid status: %w", core.ErrInvalid)
	}
	var cur *errorCursor
	if strings.TrimSpace(f.Cursor) != "" {
		c, err := decodeErrorCursor(f.Cursor, sortMode)
		if err != nil {
			return nil, err
		}
		cur = &c
	}

	h, release, err := s.acquireFor(ctx, orgID, orgSlug, false, dbTraces)
	if err != nil {
		return nil, err
	}
	if h == nil {
		return empty, nil
	}
	defer release()

	db, err := h.getTracesReadDB(ctx, s.now())
	if err != nil {
		return nil, err
	}
	if db == nil {
		return empty, nil
	}
	hasErr, err := h.hasErrorSchema(ctx, db)
	if err != nil {
		return nil, err
	}
	if !hasErr {
		return empty, nil
	}

	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	// Base scope predicates (shared by counts query and main listing query).
	baseWhere := []string{"org_id = ?"}
	baseArgs := []any{orgID}

	if f.ServiceID != "" {
		baseWhere = append(baseWhere, "service_id = ?")
		baseArgs = append(baseArgs, f.ServiceID)
	} else if len(f.ProjectServiceIDs) > 0 {
		ph := placeholders(len(f.ProjectServiceIDs))
		baseWhere = append(baseWhere, "service_id IN ("+ph+")")
		for _, sid := range f.ProjectServiceIDs {
			baseArgs = append(baseArgs, sid)
		}
	} else if f.ProjectID != "" {
		baseWhere = append(baseWhere, "project_id = ?")
		baseArgs = append(baseArgs, f.ProjectID)
	}
	if f.EnvironmentID != "" {
		baseWhere = append(baseWhere, "environment_id = ?")
		baseArgs = append(baseArgs, f.EnvironmentID)
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		like := "%" + escapeLike(strings.ToLower(q)) + "%"
		baseWhere = append(baseWhere, `(LOWER(error_type) LIKE ? ESCAPE '\' OR LOWER(title) LIKE ? ESCAPE '\' OR LOWER(culprit) LIKE ? ESCAPE '\')`)
		baseArgs = append(baseArgs, like, like, like)
	}
	if !f.From.IsZero() {
		baseWhere = append(baseWhere, "last_seen_at >= ?")
		baseArgs = append(baseArgs, f.From.UTC().UnixMilli())
	}
	if !f.To.IsZero() {
		baseWhere = append(baseWhere, "last_seen_at <= ?")
		baseArgs = append(baseArgs, f.To.UTC().UnixMilli())
	}

	// 1. Summary status counts over the active scope/search/range.
	var counts core.OTelErrorCounts
	countSQL := `SELECT status, COUNT(*) FROM error_issues WHERE ` + strings.Join(baseWhere, " AND ") + ` GROUP BY status`
	cRows, err := db.QueryContext(ctx, countSQL, baseArgs...)
	if err != nil {
		return nil, err
	}
	for cRows.Next() {
		var st string
		var n int64
		if err := cRows.Scan(&st, &n); err != nil {
			_ = cRows.Close()
			return nil, err
		}
		switch st {
		case core.ErrorStatusOpen:
			counts.Open = n
		case core.ErrorStatusRegressed:
			counts.Regressed = n
		case core.ErrorStatusResolved:
			counts.Resolved = n
		case core.ErrorStatusIgnored:
			counts.Ignored = n
		}
	}
	if err := cRows.Err(); err != nil {
		_ = cRows.Close()
		return nil, err
	}
	_ = cRows.Close()

	// 2. Main filtered, sorted, keyset-paginated listing.
	where := append([]string(nil), baseWhere...)
	args := append([]any(nil), baseArgs...)

	switch statusFilter {
	case "", "unresolved":
		where = append(where, "status IN ('open', 'regressed')")
	case "all":
	case core.ErrorStatusOpen, core.ErrorStatusRegressed, core.ErrorStatusResolved, core.ErrorStatusIgnored:
		where = append(where, "status = ?")
		args = append(args, statusFilter)
	}

	var orderBy string
	switch sortMode {
	case "first_seen":
		orderBy = "first_seen_at DESC, id DESC"
		if cur != nil {
			where = append(where, "(first_seen_at < ? OR (first_seen_at = ? AND id < ?))")
			args = append(args, cur.V1, cur.V1, cur.ID)
		}
	case "count":
		orderBy = "total_count DESC, last_seen_at DESC, id DESC"
		if cur != nil {
			where = append(where, "(total_count < ? OR (total_count = ? AND last_seen_at < ?) OR (total_count = ? AND last_seen_at = ? AND id < ?))")
			args = append(args, cur.V1, cur.V1, cur.V2, cur.V1, cur.V2, cur.ID)
		}
	default: // last_seen
		orderBy = "last_seen_at DESC, id DESC"
		if cur != nil {
			where = append(where, "(last_seen_at < ? OR (last_seen_at = ? AND id < ?))")
			args = append(args, cur.V1, cur.V1, cur.ID)
		}
	}

	qSQL := `SELECT id, org_id, project_id, service_id, environment_id, fingerprint,
		error_type, title, culprit, status, assigned_to,
		resolved_at, resolved_in_deployment_id, regressed_at,
		first_seen_at, first_deployment_id, first_commit_sha,
		last_seen_at, last_deployment_id, last_commit_sha,
		total_count, sample_trace_id, sample_span_id, sample_route
		FROM error_issues
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY ` + orderBy + ` LIMIT ?`
	args = append(args, limit+1)

	rows, err := db.QueryContext(ctx, qSQL, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := []core.OTelErrorIssue{}
	for rows.Next() {
		var (
			it          core.OTelErrorIssue
			resolvedMS  int64
			regressedMS int64
			firstSeenMS int64
			lastSeenMS  int64
		)
		if err := rows.Scan(
			&it.ID, &it.OrgID, &it.ProjectID, &it.ServiceID, &it.EnvironmentID, &it.Fingerprint,
			&it.ErrorType, &it.Title, &it.Culprit, &it.Status, &it.AssignedTo,
			&resolvedMS, &it.ResolvedInDeploymentID, &regressedMS,
			&firstSeenMS, &it.FirstDeploymentID, &it.FirstCommitSHA,
			&lastSeenMS, &it.LastDeploymentID, &it.LastCommitSHA,
			&it.TotalCount, &it.SampleTraceID, &it.SampleSpanID, &it.SampleRoute,
		); err != nil {
			return nil, err
		}
		it.FirstSeenAt = time.UnixMilli(firstSeenMS).UTC()
		it.LastSeenAt = time.UnixMilli(lastSeenMS).UTC()
		if resolvedMS > 0 {
			t := time.UnixMilli(resolvedMS).UTC()
			it.ResolvedAt = &t
		}
		if regressedMS > 0 {
			t := time.UnixMilli(regressedMS).UTC()
			it.RegressedAt = &t
		}
		it.Buckets = []core.OTelErrorBucket{}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	next := ""
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		switch sortMode {
		case "first_seen":
			next = encodeErrorCursor(errorCursor{Sort: sortMode, V1: last.FirstSeenAt.UnixMilli(), ID: last.ID})
		case "count":
			next = encodeErrorCursor(errorCursor{Sort: sortMode, V1: last.TotalCount, V2: last.LastSeenAt.UnixMilli(), ID: last.ID})
		default:
			next = encodeErrorCursor(errorCursor{Sort: sortMode, V1: last.LastSeenAt.UnixMilli(), ID: last.ID})
		}
	}

	// 3. Batch-load inline 24h hourly buckets for returned issues.
	if len(items) > 0 {
		now := s.now()
		sinceMS := (now.Add(-listBucketsWindow).UnixMilli() / hourMS) * hourMS
		bArgs := make([]any, 0, len(items)+2)
		bArgs = append(bArgs, orgID)
		idxByID := make(map[string]int, len(items))
		for i, it := range items {
			idxByID[it.ID] = i
			bArgs = append(bArgs, it.ID)
		}
		bArgs = append(bArgs, sinceMS)

		bRows, err := db.QueryContext(ctx, `SELECT issue_id, bucket_ts, count
			FROM error_buckets_1h
			WHERE org_id = ? AND issue_id IN (`+placeholders(len(items))+`) AND bucket_ts >= ?
			ORDER BY issue_id, bucket_ts ASC`, bArgs...)
		if err != nil {
			return nil, err
		}
		for bRows.Next() {
			var iid string
			var bts, cnt int64
			if err := bRows.Scan(&iid, &bts, &cnt); err != nil {
				_ = bRows.Close()
				return nil, err
			}
			if idx, ok := idxByID[iid]; ok {
				items[idx].Buckets = append(items[idx].Buckets, core.OTelErrorBucket{
					Bucket: time.UnixMilli(bts).UTC(),
					Count:  cnt,
				})
			}
		}
		if err := bRows.Err(); err != nil {
			_ = bRows.Close()
			return nil, err
		}
		_ = bRows.Close()
	}

	return &core.OTelErrorIssueList{
		Items:  items,
		Counts: counts,
		Next:   next,
	}, nil
}

// GetErrorIssue returns full detail (including stacktrace, attributes, and 14d hourly buckets)
// for one issue in orgID.
func (s *Store) GetErrorIssue(ctx context.Context, orgID, orgSlug, issueID string) (*core.OTelErrorIssueDetail, error) {
	issueID = strings.TrimSpace(issueID)
	if issueID == "" {
		return nil, core.ErrNotFound
	}
	h, release, err := s.acquireFor(ctx, orgID, orgSlug, false, dbTraces)
	if err != nil {
		return nil, err
	}
	if h == nil {
		return nil, core.ErrNotFound
	}
	defer release()

	db, err := h.getTracesReadDB(ctx, s.now())
	if err != nil {
		return nil, err
	}
	if db == nil {
		return nil, core.ErrNotFound
	}
	hasErr, err := h.hasErrorSchema(ctx, db)
	if err != nil {
		return nil, err
	}
	if !hasErr {
		return nil, core.ErrNotFound
	}
	now := s.now()
	detail, err := loadErrorIssueDetail(ctx, db, orgID, issueID, now)
	if err != nil {
		return nil, err
	}
	if b1d, berr := h.queryIssueBuckets1d(ctx, db, orgID, issueID, now); berr == nil && len(b1d) > 0 {
		detail.Buckets1d = b1d
	}
	return detail, nil
}

func loadErrorIssueDetail(ctx context.Context, db queryable, orgID, issueID string, now time.Time) (*core.OTelErrorIssueDetail, error) {
	var (
		d           core.OTelErrorIssueDetail
		resolvedMS  int64
		regressedMS int64
		firstSeenMS int64
		lastSeenMS  int64
		attrsJSON   string
	)
	err := db.QueryRowContext(ctx, `SELECT id, org_id, project_id, service_id, environment_id, fingerprint,
		error_type, title, culprit, status, assigned_to,
		resolved_at, resolved_in_deployment_id, regressed_at,
		first_seen_at, first_deployment_id, first_commit_sha,
		last_seen_at, last_deployment_id, last_commit_sha,
		total_count, sample_trace_id, sample_span_id, sample_message,
		sample_stacktrace, sample_route, sample_attrs_json
		FROM error_issues
		WHERE id = ? AND org_id = ?`, issueID, orgID).Scan(
		&d.ID, &d.OrgID, &d.ProjectID, &d.ServiceID, &d.EnvironmentID, &d.Fingerprint,
		&d.ErrorType, &d.Title, &d.Culprit, &d.Status, &d.AssignedTo,
		&resolvedMS, &d.ResolvedInDeploymentID, &regressedMS,
		&firstSeenMS, &d.FirstDeploymentID, &d.FirstCommitSHA,
		&lastSeenMS, &d.LastDeploymentID, &d.LastCommitSHA,
		&d.TotalCount, &d.SampleTraceID, &d.SampleSpanID, &d.SampleMessage,
		&d.SampleStacktrace, &d.SampleRoute, &attrsJSON,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	d.FirstSeenAt = time.UnixMilli(firstSeenMS).UTC()
	d.LastSeenAt = time.UnixMilli(lastSeenMS).UTC()
	if resolvedMS > 0 {
		t := time.UnixMilli(resolvedMS).UTC()
		d.ResolvedAt = &t
	}
	if regressedMS > 0 {
		t := time.UnixMilli(regressedMS).UTC()
		d.RegressedAt = &t
	}
	d.SampleAttrs = map[string]string{}
	if attrsJSON != "" && attrsJSON != "{}" {
		var m map[string]string
		if json.Unmarshal([]byte(attrsJSON), &m) == nil && m != nil {
			d.SampleAttrs = m
		}
	}

	since14d := (now.Add(-detailBucketsWindow).UnixMilli() / hourMS) * hourMS
	since24h := (now.Add(-listBucketsWindow).UnixMilli() / hourMS) * hourMS
	rows, err := db.QueryContext(ctx, `SELECT bucket_ts, count
		FROM error_buckets_1h
		WHERE issue_id = ? AND org_id = ? AND bucket_ts >= ?
		ORDER BY bucket_ts ASC`, issueID, orgID, since14d)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	d.Buckets = []core.OTelErrorBucket{}
	d.Buckets1h = []core.OTelErrorBucket{}
	for rows.Next() {
		var bts, cnt int64
		if err := rows.Scan(&bts, &cnt); err != nil {
			return nil, err
		}
		b := core.OTelErrorBucket{Bucket: time.UnixMilli(bts).UTC(), Count: cnt}
		d.Buckets1h = append(d.Buckets1h, b)
		if bts >= since24h {
			d.Buckets = append(d.Buckets, b)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &d, nil
}

type queryable interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// UpdateErrorIssue updates status and/or assigned_to on an issue in orgID.
func (s *Store) UpdateErrorIssue(ctx context.Context, orgID, orgSlug, issueID string, u ErrorUpdate) (*core.OTelErrorIssueDetail, error) {
	issueID = strings.TrimSpace(issueID)
	if issueID == "" {
		return nil, core.ErrNotFound
	}
	now := u.Now
	if now.IsZero() {
		now = s.now()
	} else {
		now = now.UTC()
	}
	h, release, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil {
		return nil, err
	}
	if h == nil {
		return nil, core.ErrNotFound
	}
	defer release()

	h.writeMu.Lock()
	defer h.writeMu.Unlock()

	db, err := h.getTracesDB(ctx, false, now)
	if err != nil {
		return nil, err
	}
	if db == nil {
		return nil, core.ErrNotFound
	}
	hasErr, err := h.hasErrorSchema(ctx, db)
	if err != nil {
		return nil, err
	}
	if !hasErr {
		return nil, core.ErrNotFound
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		status                 string
		assignedTo             string
		resolvedAt             int64
		resolvedInDeploymentID string
		resolvedInDeploymentAt int64
		regressedAt            int64
	)
	err = tx.QueryRowContext(ctx, `SELECT status, assigned_to, resolved_at, resolved_in_deployment_id, resolved_in_deployment_at, regressed_at
		FROM error_issues WHERE id = ? AND org_id = ?`, issueID, orgID).Scan(
		&status, &assignedTo, &resolvedAt, &resolvedInDeploymentID, &resolvedInDeploymentAt, &regressedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	if u.Status != nil {
		next := strings.ToLower(strings.TrimSpace(*u.Status))
		switch next {
		case core.ErrorStatusOpen:
			status = core.ErrorStatusOpen
			resolvedAt = 0
			resolvedInDeploymentID = ""
			resolvedInDeploymentAt = 0
			regressedAt = 0
		case core.ErrorStatusResolved:
			status = core.ErrorStatusResolved
			resolvedAt = now.UnixMilli()
			resolvedInDeploymentID = strings.TrimSpace(u.ResolvedInDeploymentID)
			resolvedInDeploymentAt = u.ResolvedInDeploymentAt
		case core.ErrorStatusIgnored:
			status = core.ErrorStatusIgnored
		default:
			return nil, fmt.Errorf("status must be open, resolved, or ignored: %w", core.ErrInvalid)
		}
	}
	if u.AssignedTo != nil {
		assignedTo = strings.TrimSpace(*u.AssignedTo)
	}

	if _, err := tx.ExecContext(ctx, `UPDATE error_issues SET
		status = ?, assigned_to = ?, resolved_at = ?, resolved_in_deployment_id = ?, resolved_in_deployment_at = ?, regressed_at = ?
		WHERE id = ? AND org_id = ?`,
		status, assignedTo, resolvedAt, resolvedInDeploymentID, resolvedInDeploymentAt, regressedAt, issueID, orgID); err != nil {
		return nil, err
	}

	detail, err := loadErrorIssueDetail(ctx, tx, orgID, issueID, now)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return detail, nil
}

// DeleteErrorIssue removes an error issue and its hourly buckets from orgID's traces.db.
func (s *Store) DeleteErrorIssue(ctx context.Context, orgID, orgSlug, issueID string) (string, error) {
	issueID = strings.TrimSpace(issueID)
	if issueID == "" {
		return "", core.ErrNotFound
	}
	h, release, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil {
		return "", err
	}
	if h == nil {
		return "", core.ErrNotFound
	}
	defer release()

	h.writeMu.Lock()
	defer h.writeMu.Unlock()

	db, err := h.getTracesDB(ctx, false, s.now())
	if err != nil {
		return "", err
	}
	if db == nil {
		return "", core.ErrNotFound
	}
	hasErr, err := h.hasErrorSchema(ctx, db)
	if err != nil {
		return "", err
	}
	if !hasErr {
		return "", core.ErrNotFound
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	var serviceID string
	err = tx.QueryRowContext(ctx, `SELECT service_id FROM error_issues WHERE id = ? AND org_id = ?`, issueID, orgID).Scan(&serviceID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", core.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM error_buckets_1h WHERE issue_id = ? AND org_id = ?`, issueID, orgID); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM error_issues WHERE id = ? AND org_id = ?`, issueID, orgID); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	h.deleteIssueWarmBucketsLocked(ctx, issueID, s.now())
	return serviceID, nil
}

// QueryRecentNewErrors returns newly seen open issues or recently regressed issues for one
// (service, environment) within [since, now], used by the error_new alert rule evaluator.
func (s *Store) QueryRecentNewErrors(ctx context.Context, orgID, orgSlug, serviceID, envID string, since time.Time) ([]RecentErrorIssue, error) {
	h, release, err := s.acquireFor(ctx, orgID, orgSlug, false, dbTraces)
	if err != nil {
		return nil, err
	}
	if h == nil {
		return []RecentErrorIssue{}, nil
	}
	defer release()

	db, err := h.getTracesReadDB(ctx, s.now())
	if err != nil {
		return nil, err
	}
	if db == nil {
		return []RecentErrorIssue{}, nil
	}
	hasErr, err := h.hasErrorSchema(ctx, db)
	if err != nil {
		return nil, err
	}
	if !hasErr {
		return []RecentErrorIssue{}, nil
	}

	sinceMS := since.UTC().UnixMilli()
	const pageSize = 100
	out := []RecentErrorIssue{}
	var afterTS int64 = -1
	var afterID string
	for {
		rows, err := db.QueryContext(ctx, `SELECT id, service_id, environment_id, error_type, title, culprit, status,
			total_count, last_deployment_id, last_commit_sha, sample_trace_id,
			first_seen_at, regressed_at, last_seen_at,
			CASE WHEN status = 'regressed' THEN regressed_at ELSE first_seen_at END AS event_ts
			FROM error_issues
			WHERE org_id = ? AND service_id = ? AND environment_id = ?
			  AND ((status = 'open' AND first_seen_at >= ?) OR (status = 'regressed' AND regressed_at >= ?))
			  AND (
			    (CASE WHEN status = 'regressed' THEN regressed_at ELSE first_seen_at END) > ?
			    OR ((CASE WHEN status = 'regressed' THEN regressed_at ELSE first_seen_at END) = ? AND id > ?)
			  )
			ORDER BY event_ts ASC, id ASC
			LIMIT ?`,
			orgID, serviceID, envID, sinceMS, sinceMS, afterTS, afterTS, afterID, pageSize)
		if err != nil {
			return nil, err
		}
		pageCount := 0
		for rows.Next() {
			var (
				it          RecentErrorIssue
				firstSeenMS int64
				regressedMS int64
				lastSeenMS  int64
				eventTS     int64
			)
			if err := rows.Scan(
				&it.ID, &it.ServiceID, &it.EnvironmentID, &it.ErrorType, &it.Title, &it.Culprit, &it.Status,
				&it.TotalCount, &it.LastDeploymentID, &it.LastCommitSHA, &it.SampleTraceID,
				&firstSeenMS, &regressedMS, &lastSeenMS, &eventTS,
			); err != nil {
				_ = rows.Close()
				return nil, err
			}
			it.FirstSeenAt = time.UnixMilli(firstSeenMS).UTC()
			if regressedMS > 0 {
				it.RegressedAt = time.UnixMilli(regressedMS).UTC()
			}
			it.LastSeenAt = time.UnixMilli(lastSeenMS).UTC()
			out = append(out, it)
			afterTS = eventTS
			afterID = it.ID
			pageCount++
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
		if pageCount < pageSize {
			break
		}
	}
	return out, nil
}

// QueryErrorIssuesByIDs returns current status and metadata for the given issue IDs in orgID,
// used by the alert engine to track open error_new incidents across resolution and window expiry.
func (s *Store) QueryErrorIssuesByIDs(ctx context.Context, orgID, orgSlug string, issueIDs []string) (map[string]RecentErrorIssue, error) {
	out := make(map[string]RecentErrorIssue, len(issueIDs))
	if len(issueIDs) == 0 {
		return out, nil
	}
	h, release, err := s.acquireFor(ctx, orgID, orgSlug, false, dbTraces)
	if err != nil {
		return nil, err
	}
	if h == nil {
		return out, nil
	}
	defer release()

	db, err := h.getTracesReadDB(ctx, s.now())
	if err != nil {
		return nil, err
	}
	if db == nil {
		return out, nil
	}
	hasErr, err := h.hasErrorSchema(ctx, db)
	if err != nil {
		return nil, err
	}
	if !hasErr {
		return out, nil
	}

	const batchMax = 200
	for start := 0; start < len(issueIDs); start += batchMax {
		end := min(start+batchMax, len(issueIDs))
		chunk := issueIDs[start:end]
		args := make([]any, 0, len(chunk)+1)
		args = append(args, orgID)
		for _, id := range chunk {
			args = append(args, id)
		}
		rows, err := db.QueryContext(ctx, `SELECT id, service_id, environment_id, error_type, title, culprit, status,
			total_count, last_deployment_id, last_commit_sha, sample_trace_id,
			first_seen_at, regressed_at, last_seen_at
			FROM error_issues
			WHERE org_id = ? AND id IN (`+placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var (
				it          RecentErrorIssue
				firstSeenMS int64
				regressedMS int64
				lastSeenMS  int64
			)
			if err := rows.Scan(
				&it.ID, &it.ServiceID, &it.EnvironmentID, &it.ErrorType, &it.Title, &it.Culprit, &it.Status,
				&it.TotalCount, &it.LastDeploymentID, &it.LastCommitSHA, &it.SampleTraceID,
				&firstSeenMS, &regressedMS, &lastSeenMS,
			); err != nil {
				_ = rows.Close()
				return nil, err
			}
			it.FirstSeenAt = time.UnixMilli(firstSeenMS).UTC()
			if regressedMS > 0 {
				it.RegressedAt = time.UnixMilli(regressedMS).UTC()
			}
			it.LastSeenAt = time.UnixMilli(lastSeenMS).UTC()
			out[it.ID] = it
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

// QueryErrorSpike returns total non-ignored exception event occurrences for (service, environment)
// in [since, until] plus the highest-volume active non-ignored issue over the window for alert context.
func (s *Store) QueryErrorSpike(ctx context.Context, orgID, orgSlug, serviceID, envID string, since, until time.Time) (ErrorSpikeSummary, error) {
	var out ErrorSpikeSummary
	h, release, err := s.acquireFor(ctx, orgID, orgSlug, false, dbTraces)
	if err != nil {
		return out, err
	}
	if h == nil {
		return out, nil
	}
	defer release()

	db, err := h.getTracesReadDB(ctx, s.now())
	if err != nil {
		return out, err
	}
	if db == nil {
		return out, nil
	}
	hasErr, err := h.hasErrorSchema(ctx, db)
	if err != nil {
		return out, err
	}
	if !hasErr {
		return out, nil
	}

	sinceMS := (since.UTC().UnixMilli() / minuteMS) * minuteMS
	untilMS := until.UTC().UnixMilli()
	var total sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(count), 0)
		FROM error_events_1m
		WHERE org_id = ? AND service_id = ? AND environment_id = ? AND bucket_ts >= ? AND bucket_ts <= ?`,
		orgID, serviceID, envID, sinceMS, untilMS).Scan(&total); err != nil {
		return out, err
	}
	out.Count = total.Int64
	if out.Count <= 0 {
		return out, nil
	}

	_ = db.QueryRowContext(ctx, `SELECT i.id, i.error_type, i.title, i.culprit, i.last_commit_sha, i.sample_trace_id
		FROM error_issues i
		JOIN error_issue_buckets_1m b
			ON b.issue_id = i.id AND b.org_id = i.org_id AND b.bucket_ts >= ? AND b.bucket_ts <= ?
		WHERE i.org_id = ? AND i.service_id = ? AND i.environment_id = ? AND i.status != 'ignored'
		GROUP BY i.id
		ORDER BY SUM(b.count) DESC, i.last_seen_at DESC
		LIMIT 1`,
		sinceMS, untilMS, orgID, serviceID, envID,
	).Scan(&out.TopIssueID, &out.TopErrorType, &out.TopTitle, &out.TopCulprit, &out.TopCommitSHA, &out.SampleTraceID)

	return out, nil
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
