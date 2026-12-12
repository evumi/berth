package api

import (
	"context"
	"errors"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/telemetry"
)

// PendingEdgeTrafficSource exposes unflushed edge traffic deltas buffered in agentsrv.Registry.
// Nil in tests without a running agent registry: API queries read persisted buckets only.
type PendingEdgeTrafficSource interface {
	PendingEdgeTrafficBatch(ctx context.Context, orgID string, targets map[string]string, from, to time.Time) []core.EdgeTrafficBucket
	PendingEdgeTraffic(orgID, serviceID, environmentID string, from, to time.Time) []core.EdgeTrafficBucket
}

func (s *server) serviceEdgeTraffic(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, env, err := s.serviceEnv(ctx, r, os)
	if err != nil {
		s.writeError(w, r, err)
		return
	}

	rng := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("range")))
	if rng == "" {
		rng = "today"
	}
	tzOffsetMin := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("tz_offset")); raw != "" {
		n, perr := strconv.Atoi(raw)
		if perr != nil || n < -720 || n > 840 {
			s.writeError(w, r, invalid("tz_offset", "tz_offset must be an integer between -720 and 840 minutes"))
			return
		}
		tzOffsetMin = n
	}

	now := s.now().UTC()
	var (
		from, to  time.Time
		bucketDur time.Duration
		useDaily  bool
		ok        bool
	)
	rawFrom := strings.TrimSpace(r.URL.Query().Get("from"))
	rawTo := strings.TrimSpace(r.URL.Query().Get("to"))
	if rawFrom != "" || rawTo != "" {
		from, to, bucketDur, useDaily, ok = resolveCustomEdgeTrafficWindow(now, rawFrom, rawTo)
		if !ok {
			s.writeError(w, r, invalid("from", "from and to must be valid RFC3339 timestamps spanning at most 1095 days"))
			return
		}
		rng = "custom"
	} else {
		from, to, bucketDur, useDaily, ok = resolveEdgeTrafficWindow(now, rng, tzOffsetMin)
		if !ok {
			s.writeError(w, r, invalid("range", "range must be one of today, 24h, 7d, 30d, 90d, 180d, 1y, 3y"))
			return
		}
	}

	var stored []core.EdgeTrafficBucket
	var ts *telemetry.Store
	edgeHotDays := core.TelemetryDefaultEdgeHotDays
	if s.d.Telemetry != nil {
		ts = s.d.Telemetry.TelemetryStore()
		if cfg, cerr := s.d.Telemetry.Settings(ctx); cerr == nil && cfg.EdgeHotDays > 0 {
			edgeHotDays = cfg.EdgeHotDays
		}
	}
	// Route to warm daily rollups whenever the window begins before configured hot hourly retention
	// (covering both reduced edge_hot_days and custom historical ranges).
	if ts != nil && !useDaily && from.Before(now.Add(-time.Duration(edgeHotDays)*24*time.Hour)) {
		useDaily = true
		if bucketDur < 24*time.Hour {
			bucketDur = 24 * time.Hour
		}
		from = from.UTC().Truncate(24 * time.Hour)
		if tr := to.UTC().Truncate(24 * time.Hour); tr.Before(to.UTC()) {
			to = tr.Add(24 * time.Hour)
		} else {
			to = tr
		}
	}
	var legacyBuckets []core.EdgeTrafficBucket
	if ts != nil {
		org, oerr := os.Get(ctx)
		if oerr != nil {
			s.writeError(w, r, oerr)
			return
		}
		if telemetry.ValidateOrgSlug(org.Slug) == nil {
			if useDaily {
				stored, err = ts.EdgeTrafficDaily(ctx, os.OrgID(), org.Slug, svc.ID, env.ID, from, to)
			} else {
				stored, err = ts.EdgeTrafficHourly(ctx, os.OrgID(), org.Slug, svc.ID, env.ID, from, to)
			}
			if err != nil {
				s.writeError(w, r, err)
				return
			}
		}
		// Dual-read legacy table while initial startup backfill is still running (deduped below).
		if !s.d.Telemetry.IsMigrated() {
			if legacy, lerr := os.EdgeTraffic(ctx, svc.ID, env.ID, from, to); lerr == nil && len(legacy) > 0 {
				legacyBuckets = legacy
			}
		}
	} else {
		stored, err = os.EdgeTraffic(ctx, svc.ID, env.ID, from, to)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	redirects, err := os.EdgeRedirects(ctx, svc.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	domains, err := os.Domains(ctx, svc.ID, "")
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var selfHosts map[string]struct{}
	if len(domains) > 0 {
		selfHosts = make(map[string]struct{}, len(domains))
		for _, d := range domains {
			if canon := core.CanonicalTrafficHost(d.Hostname); canon != "" {
				selfHosts[canon] = struct{}{}
			}
		}
	}

	// Merge persisted buckets with any unflushed in-memory deltas for near-real-time reads.
	// Fold self-referrers and www. variants before merging so historical duplicates cannot
	// crowd out external referrers under MergeEdgeTrafficBucket's 30-entry per-hour cap.
	byHour := map[int64]core.EdgeTrafficBucket{}
	storedDays := map[int64]bool{}
	for _, b := range stored {
		b = foldBucketReferrers(b, selfHosts)
		h := b.Hour.UTC().Truncate(time.Hour).Unix()
		storedDays[(h/86400)*86400] = true
		if cur, exists := byHour[h]; exists {
			byHour[h] = core.MergeEdgeTrafficBucket(cur, b)
		} else {
			byHour[h] = b
		}
	}
	// Prefer telemetry.Store over legacy rows per hour (or per day in daily mode) to prevent double-counting.
	for _, b := range legacyBuckets {
		h := b.Hour.UTC().Truncate(time.Hour).Unix()
		if useDaily {
			if storedDays[(h/86400)*86400] {
				continue
			}
		} else if _, exists := byHour[h]; exists {
			continue
		}
		b = foldBucketReferrers(b, selfHosts)
		if cur, exists := byHour[h]; exists {
			byHour[h] = core.MergeEdgeTrafficBucket(cur, b)
		} else {
			byHour[h] = b
		}
	}
	if s.d.EdgeTraffic != nil {
		for _, p := range s.d.EdgeTraffic.PendingEdgeTraffic(os.OrgID(), svc.ID, env.ID, from, to) {
			p = foldBucketReferrers(p, selfHosts)
			h := p.Hour.UTC().Truncate(time.Hour).Unix()
			if cur, exists := byHour[h]; exists {
				byHour[h] = core.MergeEdgeTrafficBucket(cur, p)
			} else {
				byHour[h] = p
			}
		}
	}

	report := buildEdgeTrafficReport(rng, from, to, bucketDur, byHour, redirects, selfHosts)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, report)
}

func resolveCustomEdgeTrafficWindow(now time.Time, rawFrom, rawTo string) (from, to time.Time, bucket time.Duration, useDaily, ok bool) {
	to = now.UTC().Truncate(time.Hour).Add(time.Hour)
	if rawTo != "" {
		t, err := time.Parse(time.RFC3339Nano, rawTo)
		if err != nil {
			return time.Time{}, time.Time{}, 0, false, false
		}
		to = ceilHourUTC(t)
	}
	if rawFrom == "" {
		return time.Time{}, time.Time{}, 0, false, false
	}
	f, err := time.Parse(time.RFC3339Nano, rawFrom)
	if err != nil {
		return time.Time{}, time.Time{}, 0, false, false
	}
	from = f.UTC().Truncate(time.Hour)
	span := to.Sub(from)
	if span <= 0 || span > time.Duration(core.TelemetryMaxRetentionDays+1)*24*time.Hour {
		return time.Time{}, time.Time{}, 0, false, false
	}
	switch {
	case span <= 48*time.Hour:
		return from, to, time.Hour, false, true
	case span <= 14*24*time.Hour:
		return from, to, 6 * time.Hour, false, true
	case span <= 31*24*time.Hour:
		return from, to, 24 * time.Hour, false, true
	case span <= 180*24*time.Hour:
		return from.UTC().Truncate(24 * time.Hour), ceilDayUTC(to), 24 * time.Hour, true, true
	default:
		return from.UTC().Truncate(24 * time.Hour), ceilDayUTC(to), 7 * 24 * time.Hour, true, true
	}
}

func resolveEdgeTrafficWindow(now time.Time, rng string, tzOffsetMin int) (from, to time.Time, bucket time.Duration, useDaily, ok bool) {
	curHour := now.UTC().Truncate(time.Hour)
	to = curHour.Add(time.Hour)
	switch rng {
	case "today":
		loc := time.FixedZone("client", tzOffsetMin*60)
		localNow := now.In(loc)
		localMidnight := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc)
		from = localMidnight.UTC().Truncate(time.Hour)
		if to.Sub(from) > 24*time.Hour {
			from = to.Add(-24 * time.Hour)
		}
		if !from.Before(to) {
			from = curHour
		}
		return from, to, time.Hour, false, true
	case "24h":
		return to.Add(-24 * time.Hour), to, time.Hour, false, true
	case "7d":
		end := curHour.Add(time.Hour)
		return end.Add(-7 * 24 * time.Hour), end, 6 * time.Hour, false, true
	case "30d":
		loc := time.FixedZone("client", tzOffsetMin*60)
		localNow := now.In(loc)
		localNextMidnight := time.Date(localNow.Year(), localNow.Month(), localNow.Day()+1, 0, 0, 0, 0, loc)
		to = ceilHourUTC(localNextMidnight)
		from = to.Add(-30 * 24 * time.Hour)
		return from, to, 24 * time.Hour, false, true
	case "90d":
		to = ceilDayUTC(now)
		from = to.Add(-90 * 24 * time.Hour)
		return from, to, 24 * time.Hour, true, true
	case "180d":
		to = ceilDayUTC(now)
		from = to.Add(-180 * 24 * time.Hour)
		return from, to, 24 * time.Hour, true, true
	case "1y":
		to = ceilDayUTC(now)
		from = to.Add(-365 * 24 * time.Hour)
		return from, to, 7 * 24 * time.Hour, true, true
	case "3y":
		to = ceilDayUTC(now)
		from = to.Add(-time.Duration(core.TelemetryMaxRetentionDays) * 24 * time.Hour)
		return from, to, 7 * 24 * time.Hour, true, true
	default:
		return time.Time{}, time.Time{}, 0, false, false
	}
}

func canonicalReferrerKey(raw string, selfHosts map[string]struct{}) string {
	if raw == "(direct)" {
		return raw
	}
	canon := core.CanonicalTrafficHost(raw)
	if canon == "" {
		return "(direct)"
	}
	if _, self := selfHosts[canon]; self {
		return "(direct)"
	}
	return canon
}

func foldBucketReferrers(b core.EdgeTrafficBucket, selfHosts map[string]struct{}) core.EdgeTrafficBucket {
	if len(b.TopReferrers) == 0 {
		return b
	}
	totals := make(map[string]int64, len(b.TopReferrers))
	order := make([]string, 0, len(b.TopReferrers))
	for _, it := range b.TopReferrers {
		if it.Key == "" || it.Count <= 0 {
			continue
		}
		k := canonicalReferrerKey(it.Key, selfHosts)
		if _, seen := totals[k]; !seen {
			order = append(order, k)
		}
		totals[k] = core.SatAddInt64(totals[k], it.Count)
	}
	folded := make([]core.EdgeTrafficCount, 0, len(order))
	for _, k := range order {
		folded = append(folded, core.EdgeTrafficCount{Key: k, Count: totals[k]})
	}
	b.TopReferrers = folded
	return b
}

func ceilDayUTC(t time.Time) time.Time {
	u := t.UTC()
	day := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
	return day.Add(24 * time.Hour)
}

func ceilHourUTC(t time.Time) time.Time {
	u := t.UTC()
	tr := u.Truncate(time.Hour)
	if tr.Before(u) {
		return tr.Add(time.Hour)
	}
	return tr
}

func buildEdgeTrafficReport(
	rng string,
	from, to time.Time,
	bucketDur time.Duration,
	byHour map[int64]core.EdgeTrafficBucket,
	redirects []core.EdgeRedirect,
	selfHosts map[string]struct{},
) core.EdgeTrafficReport {
	if redirects == nil {
		redirects = []core.EdgeRedirect{}
	}
	redirBySource := make(map[string]*core.EdgeRedirect, len(redirects))
	for i := range redirects {
		r := redirects[i]
		redirBySource[core.NormalizeEdgeRedirectPath(r.SourcePath)] = &r
	}

	// Build zero-filled series slots covering [from, to).
	var series []core.EdgeTrafficPoint
	for t := from; t.Before(to); t = t.Add(bucketDur) {
		series = append(series, core.EdgeTrafficPoint{At: t})
	}
	if len(series) == 0 {
		series = []core.EdgeTrafficPoint{{At: from}}
	}
	bucketSec := int64(bucketDur.Seconds())

	var summary core.EdgeTrafficSummary
	pagesTotals := map[string]int64{}
	brokenTotals := map[string]int64{}
	refTotals := map[string]int64{}
	codeTotals := map[string]int64{}
	probeTotals := map[string]int64{}
	assetTotals := map[string]core.EdgeTrafficAsset{}
	var topPagesOther, brokenOther, topReferrersOther, statusCodesOther, topProbesOther int64
	var topAssetsOtherReqs, topAssetsOtherBytes int64
	ingressNodeSet := map[string]struct{}{}
	dayHLL := map[string][]byte{}

	addCounts := func(dst map[string]int64, src []core.EdgeTrafficCount) {
		for _, it := range src {
			if it.Key == "" || it.Count <= 0 {
				continue
			}
			dst[it.Key] = core.SatAddInt64(dst[it.Key], it.Count)
		}
	}

	for _, b := range byHour {
		h := b.Hour.UTC()
		if h.Before(from) || !h.Before(to) {
			continue
		}
		summary.Requests = core.SatAddInt64(summary.Requests, b.Requests)
		summary.Pages = core.SatAddInt64(summary.Pages, b.Pages)
		summary.Errors = core.SatAddInt64(summary.Errors, b.Errors)
		summary.Bytes = core.SatAddInt64(summary.Bytes, b.Bytes)
		summary.Status2xx = core.SatAddInt64(summary.Status2xx, b.Status2xx)
		summary.Status3xx = core.SatAddInt64(summary.Status3xx, b.Status3xx)
		summary.Status4xx = core.SatAddInt64(summary.Status4xx, b.Status4xx)
		summary.Status5xx = core.SatAddInt64(summary.Status5xx, b.Status5xx)
		summary.APIRequests = core.SatAddInt64(summary.APIRequests, b.APIRequests)
		summary.BotRequests = core.SatAddInt64(summary.BotRequests, b.BotRequests)
		summary.MonitorRequests = core.SatAddInt64(summary.MonitorRequests, b.MonitorRequests)
		summary.PrefetchRequests = core.SatAddInt64(summary.PrefetchRequests, b.PrefetchRequests)
		summary.AssetRequests = core.SatAddInt64(summary.AssetRequests, b.AssetRequests)
		summary.AssetBytes = core.SatAddInt64(summary.AssetBytes, b.AssetBytes)
		summary.ProbeRequests = core.SatAddInt64(summary.ProbeRequests, b.ProbeRequests)

		if len(b.VisitorHLL) > 0 {
			dayKey := h.Format("2006-01-02")
			dayHLL[dayKey] = core.MergeHLL(dayHLL[dayKey], b.VisitorHLL)
		}
		addCounts(pagesTotals, b.TopPages)
		topPagesOther = core.SatAddInt64(topPagesOther, max(int64(0), b.TopPagesOther))
		addCounts(brokenTotals, b.BrokenLinks)
		brokenOther = core.SatAddInt64(brokenOther, max(int64(0), b.BrokenLinksOther))
		for _, it := range b.TopReferrers {
			if it.Key == "" || it.Count <= 0 {
				continue
			}
			key := canonicalReferrerKey(it.Key, selfHosts)
			refTotals[key] = core.SatAddInt64(refTotals[key], it.Count)
		}
		topReferrersOther = core.SatAddInt64(topReferrersOther, max(int64(0), b.TopReferrersOther))
		addCounts(codeTotals, b.StatusCodes)
		statusCodesOther = core.SatAddInt64(statusCodesOther, max(int64(0), b.StatusCodesOther))
		addCounts(probeTotals, b.TopProbes)
		topProbesOther = core.SatAddInt64(topProbesOther, max(int64(0), b.TopProbesOther))
		for _, a := range b.TopAssets {
			if a.Path == "" || (a.Requests <= 0 && a.Bytes <= 0) {
				continue
			}
			cur := assetTotals[a.Path]
			cur.Path = a.Path
			cur.Requests = core.SatAddInt64(cur.Requests, a.Requests)
			cur.Bytes = core.SatAddInt64(cur.Bytes, a.Bytes)
			assetTotals[a.Path] = cur
		}
		topAssetsOtherReqs = core.SatAddInt64(topAssetsOtherReqs, max(int64(0), b.TopAssetsOtherRequests))
		topAssetsOtherBytes = core.SatAddInt64(topAssetsOtherBytes, max(int64(0), b.TopAssetsOtherBytes))
		for _, id := range b.IngressNodes {
			if id != "" {
				ingressNodeSet[id] = struct{}{}
			}
		}

		idx := int((h.Unix() - from.Unix()) / bucketSec)
		if idx >= 0 && idx < len(series) {
			pt := &series[idx]
			pt.Requests = core.SatAddInt64(pt.Requests, b.Requests)
			pt.Pages = core.SatAddInt64(pt.Pages, b.Pages)
			pt.Errors = core.SatAddInt64(pt.Errors, b.Errors)
			pt.Bytes = core.SatAddInt64(pt.Bytes, b.Bytes)
			pt.Status2xx = core.SatAddInt64(pt.Status2xx, b.Status2xx)
			pt.Status3xx = core.SatAddInt64(pt.Status3xx, b.Status3xx)
			pt.Status4xx = core.SatAddInt64(pt.Status4xx, b.Status4xx)
			pt.Status5xx = core.SatAddInt64(pt.Status5xx, b.Status5xx)
		}
	}

	topPages, topPagesOther := core.TopEdgeTrafficCounts(pagesTotals, topPagesOther, core.EdgeTrafficMaxPages)
	brokenRaw, brokenOther := core.TopEdgeTrafficCounts(brokenTotals, brokenOther, core.EdgeTrafficMaxBroken)
	topReferrers, topReferrersOther := core.TopEdgeTrafficCounts(refTotals, topReferrersOther, core.EdgeTrafficMaxReferrers)
	statusCodes, statusCodesOther := core.TopEdgeTrafficCounts(codeTotals, statusCodesOther, core.EdgeTrafficMaxCodes)
	topProbes, topProbesOther := core.TopEdgeTrafficCounts(probeTotals, topProbesOther, core.EdgeTrafficMaxProbes)
	topAssets, topAssetsOtherReqs, topAssetsOtherBytes := core.TopEdgeTrafficAssets(assetTotals, topAssetsOtherReqs, topAssetsOtherBytes, core.EdgeTrafficMaxAssets)
	ingressNodeCount := min(len(ingressNodeSet), core.EdgeTrafficMaxNodes)

	var visitors int64
	for _, hll := range dayHLL {
		visitors = core.SatAddInt64(visitors, core.EstimateHLL(hll))
	}
	summary.Visitors = visitors
	if summary.Requests > 0 {
		summary.ErrorRate = math.Round((float64(summary.Errors)/float64(summary.Requests))*10000) / 100
	}

	broken := make([]core.EdgeTrafficBrokenLink, 0, len(brokenRaw))
	for _, it := range brokenRaw {
		bl := core.EdgeTrafficBrokenLink{Path: it.Key, Count: it.Count}
		if r, ok := redirBySource[core.NormalizeEdgeRedirectPath(it.Key)]; ok {
			cp := *r
			bl.Redirect = &cp
		}
		broken = append(broken, bl)
	}

	if topPages == nil {
		topPages = []core.EdgeTrafficCount{}
	}
	if topReferrers == nil {
		topReferrers = []core.EdgeTrafficCount{}
	}
	if statusCodes == nil {
		statusCodes = []core.EdgeTrafficCount{}
	} else {
		// Sort status codes by count desc, then numeric code asc.
		sort.Slice(statusCodes, func(i, j int) bool {
			if statusCodes[i].Count != statusCodes[j].Count {
				return statusCodes[i].Count > statusCodes[j].Count
			}
			return statusCodes[i].Key < statusCodes[j].Key
		})
	}
	if topAssets == nil {
		topAssets = []core.EdgeTrafficAsset{}
	}
	if topProbes == nil {
		topProbes = []core.EdgeTrafficCount{}
	}

	return core.EdgeTrafficReport{
		Range:                  rng,
		BucketSeconds:          int(bucketDur.Seconds()),
		From:                   from,
		To:                     to,
		IngressNodes:           ingressNodeCount,
		Summary:                summary,
		Series:                 series,
		TopPages:               topPages,
		TopPagesOther:          topPagesOther,
		BrokenLinks:            broken,
		BrokenLinksOther:       brokenOther,
		TopReferrers:           topReferrers,
		TopReferrersOther:      topReferrersOther,
		StatusCodes:            statusCodes,
		StatusCodesOther:       statusCodesOther,
		TopAssets:              topAssets,
		TopAssetsOtherRequests: topAssetsOtherReqs,
		TopAssetsOtherBytes:    topAssetsOtherBytes,
		TopProbes:              topProbes,
		TopProbesOther:         topProbesOther,
		Redirects:              redirects,
	}
}

func (s *server) listServiceRedirects(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	svcID := chi.URLParam(r, "service")
	list, err := os.EdgeRedirects(r.Context(), svcID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if list == nil {
		list = []core.EdgeRedirect{}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"redirects": list})
}

func (s *server) upsertServiceRedirect(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	svcID := chi.URLParam(r, "service")
	if _, err := os.Service(r.Context(), svcID); err != nil {
		s.writeError(w, r, err)
		return
	}
	var body struct {
		SourcePath string `json:"source_path"`
		TargetURL  string `json:"target_url"`
		StatusCode int    `json:"status_code"`
	}
	if err := decode(w, r, &body, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	src, dst, code, err := core.NormalizeEdgeRedirect(body.SourcePath, body.TargetURL, body.StatusCode)
	if err != nil {
		s.writeError(w, r, invalid("redirect", cleanEdgeRedirectInvalidMsg(err)))
		return
	}
	now := s.now().UTC()
	red := &core.EdgeRedirect{
		ID:         ids.New("red"),
		ServiceID:  svcID,
		SourcePath: src,
		TargetURL:  dst,
		StatusCode: code,
		CreatedBy:  s.user(r).ID,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := os.UpsertEdgeRedirect(r.Context(), red); err != nil {
		if errors.Is(err, core.ErrInvalid) {
			s.writeError(w, r, invalid("redirect", cleanEdgeRedirectInvalidMsg(err)))
			return
		}
		s.writeError(w, r, err)
		return
	}
	if s.d.Routes != nil {
		if rerr := s.d.Routes.RefreshRoutes(r.Context()); rerr != nil {
			s.log.Warn("refresh routes after edge redirect upsert", "service", svcID, "err", rerr)
		}
	}
	s.auditTarget(r, "service.redirect.upsert", "service:"+svcID, map[string]any{
		"redirect_id": red.ID,
		"source_path": red.SourcePath,
		"target_url":  red.TargetURL,
		"status_code": red.StatusCode,
	})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, red)
}

func (s *server) deleteServiceRedirect(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	svcID := chi.URLParam(r, "service")
	redID := chi.URLParam(r, "redirect")
	if err := os.DeleteEdgeRedirect(r.Context(), svcID, redID); err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Routes != nil {
		if rerr := s.d.Routes.RefreshRoutes(r.Context()); rerr != nil {
			s.log.Warn("refresh routes after edge redirect delete", "service", svcID, "err", rerr)
		}
	}
	s.auditTarget(r, "service.redirect.delete", "service:"+svcID, map[string]any{
		"redirect_id": redID,
	})
	w.WriteHeader(http.StatusNoContent)
}

func cleanEdgeRedirectInvalidMsg(err error) string {
	msg := strings.TrimSpace(err.Error())
	msg = strings.TrimSuffix(msg, ": "+core.ErrInvalid.Error())
	if msg == "" {
		return "invalid redirect"
	}
	return msg
}

// artifactTraffic uses the same time boundaries as the service report. The
// chart always shows seven UTC days, even when the requested total is 24h.
func (s *server) artifactTraffic(ctx context.Context, os store.OrgStore, targets map[string]string, rng string) (map[string]telemetry.EdgeSummary, error) {
	out := make(map[string]telemetry.EdgeSummary, len(targets))
	if len(targets) == 0 {
		return out, nil
	}
	now := s.now()
	from, to, _, _, _ := resolveEdgeTrafficWindow(now, rng, 0)
	trendFrom := now.Truncate(24*time.Hour).AddDate(0, 0, -6)
	legacy := true
	if s.d.Telemetry != nil && s.d.Telemetry.TelemetryStore() != nil {
		org, err := os.Get(ctx)
		if err != nil {
			return nil, err
		}
		if telemetry.ValidateOrgSlug(org.Slug) == nil {
			hotDays := core.TelemetryDefaultEdgeHotDays
			if cfg, err := s.d.Telemetry.Settings(ctx); err == nil && cfg.EdgeHotDays > 0 {
				hotDays = cfg.EdgeHotDays
			}
			if from.Before(now.AddDate(0, 0, -hotDays)) {
				from = from.Truncate(24 * time.Hour)
				if !to.Equal(to.Truncate(24 * time.Hour)) {
					to = ceilDayUTC(to)
				}
			}
			out, err = s.d.Telemetry.TelemetryStore().EdgeTrafficSummaries(ctx, os.OrgID(), org.Slug, targets, from, to, trendFrom)
			if err != nil {
				return nil, err
			}
			legacy = !s.d.Telemetry.IsMigrated()
		}
	}
	start := from
	if trendFrom.Before(start) {
		start = trendFrom
	}
	if legacy {
		buckets, err := os.EdgeTrafficBatch(ctx, targets, start, to)
		if err != nil {
			return nil, err
		}
		for _, b := range buckets {
			v := out[b.ServiceID]
			if !v.Covers(b.Hour) {
				out[b.ServiceID] = v.Add(b, from, to, trendFrom)
			}
		}
	}
	if s.d.EdgeTraffic != nil {
		for _, b := range s.d.EdgeTraffic.PendingEdgeTrafficBatch(ctx, os.OrgID(), targets, start, to) {
			if b.OrgID == os.OrgID() && targets[b.ServiceID] == b.EnvironmentID {
				out[b.ServiceID] = out[b.ServiceID].Add(b, from, to, trendFrom)
			}
		}
	}
	return out, nil
}
