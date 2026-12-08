package api

import (
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

// PendingEdgeTrafficSource exposes unflushed edge traffic deltas buffered in agentsrv.Registry.
// Nil in tests without a running agent registry: API queries read persisted buckets only.
type PendingEdgeTrafficSource interface {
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
	from, to, bucketDur, ok := resolveEdgeTrafficWindow(now, rng, tzOffsetMin)
	if !ok {
		s.writeError(w, r, invalid("range", "range must be one of today, 24h, 7d, 30d"))
		return
	}

	stored, err := os.EdgeTraffic(ctx, svc.ID, env.ID, from, to)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	redirects, err := os.EdgeRedirects(ctx, svc.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}

	// Merge persisted hourly buckets with any unflushed in-memory deltas for near-real-time reads.
	byHour := map[int64]core.EdgeTrafficBucket{}
	for _, b := range stored {
		h := b.Hour.UTC().Truncate(time.Hour).Unix()
		byHour[h] = b
	}
	if s.d.EdgeTraffic != nil {
		for _, p := range s.d.EdgeTraffic.PendingEdgeTraffic(os.OrgID(), svc.ID, env.ID, from, to) {
			h := p.Hour.UTC().Truncate(time.Hour).Unix()
			if cur, exists := byHour[h]; exists {
				byHour[h] = core.MergeEdgeTrafficBucket(cur, p)
			} else {
				byHour[h] = p
			}
		}
	}

	report := buildEdgeTrafficReport(rng, from, to, bucketDur, tzOffsetMin, byHour, redirects)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, report)
}

func resolveEdgeTrafficWindow(now time.Time, rng string, tzOffsetMin int) (from, to time.Time, bucket time.Duration, ok bool) {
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
		return from, to, time.Hour, true
	case "24h":
		return to.Add(-24 * time.Hour), to, time.Hour, true
	case "7d":
		// Align to 6-hour buckets across the last 7 days (28 points).
		end := curHour.Add(time.Hour)
		return end.Add(-7 * 24 * time.Hour), end, 6 * time.Hour, true
	case "30d":
		// 30 daily buckets aligned to client local midnight.
		loc := time.FixedZone("client", tzOffsetMin*60)
		localNow := now.In(loc)
		localNextMidnight := time.Date(localNow.Year(), localNow.Month(), localNow.Day()+1, 0, 0, 0, 0, loc)
		from = localNextMidnight.AddDate(0, 0, -30).UTC().Truncate(time.Hour)
		to = localNextMidnight.UTC().Truncate(time.Hour)
		return from, to, 24 * time.Hour, true
	default:
		return time.Time{}, time.Time{}, 0, false
	}
}

func buildEdgeTrafficReport(
	rng string,
	from, to time.Time,
	bucketDur time.Duration,
	tzOffsetMin int,
	byHour map[int64]core.EdgeTrafficBucket,
	redirects []core.EdgeRedirect,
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
	var topPages, brokenRaw, topReferrers, statusCodes, topProbes []core.EdgeTrafficCount
	var topPagesOther, brokenOther, topReferrersOther, statusCodesOther, topProbesOther int64
	var topAssets []core.EdgeTrafficAsset
	var topAssetsOtherReqs, topAssetsOtherBytes int64
	var ingressNodes []string
	dayHLL := map[string][]byte{}

	for _, b := range byHour {
		h := b.Hour.UTC()
		if h.Before(from) || !h.Before(to) {
			continue
		}
		summary.Requests += b.Requests
		summary.Pages += b.Pages
		summary.Errors += b.Errors
		summary.Bytes += b.Bytes
		summary.Status2xx += b.Status2xx
		summary.Status3xx += b.Status3xx
		summary.Status4xx += b.Status4xx
		summary.Status5xx += b.Status5xx
		summary.APIRequests += b.APIRequests
		summary.BotRequests += b.BotRequests
		summary.MonitorRequests += b.MonitorRequests
		summary.PrefetchRequests += b.PrefetchRequests
		summary.AssetRequests += b.AssetRequests
		summary.AssetBytes += b.AssetBytes
		summary.ProbeRequests += b.ProbeRequests

		if len(b.VisitorHLL) > 0 {
			dayKey := h.Format("2006-01-02")
			dayHLL[dayKey] = core.MergeHLL(dayHLL[dayKey], b.VisitorHLL)
		}
		topPages, topPagesOther = core.MergeEdgeTrafficCountsWithOther(topPages, b.TopPages, topPagesOther, b.TopPagesOther, core.EdgeTrafficMaxPages)
		brokenRaw, brokenOther = core.MergeEdgeTrafficCountsWithOther(brokenRaw, b.BrokenLinks, brokenOther, b.BrokenLinksOther, core.EdgeTrafficMaxBroken)
		topReferrers, topReferrersOther = core.MergeEdgeTrafficCountsWithOther(topReferrers, b.TopReferrers, topReferrersOther, b.TopReferrersOther, core.EdgeTrafficMaxReferrers)
		statusCodes, statusCodesOther = core.MergeEdgeTrafficCountsWithOther(statusCodes, b.StatusCodes, statusCodesOther, b.StatusCodesOther, core.EdgeTrafficMaxCodes)
		topProbes, topProbesOther = core.MergeEdgeTrafficCountsWithOther(topProbes, b.TopProbes, topProbesOther, b.TopProbesOther, core.EdgeTrafficMaxProbes)
		topAssets, topAssetsOtherReqs, topAssetsOtherBytes = core.MergeEdgeTrafficAssetsWithOther(
			topAssets, b.TopAssets,
			topAssetsOtherReqs, topAssetsOtherBytes,
			b.TopAssetsOtherRequests, b.TopAssetsOtherBytes,
			core.EdgeTrafficMaxAssets,
		)
		ingressNodes = core.MergeIngressNodes(ingressNodes, b.IngressNodes, core.EdgeTrafficMaxNodes)

		idx := int((h.Unix() - from.Unix()) / bucketSec)
		if idx >= 0 && idx < len(series) {
			pt := &series[idx]
			pt.Requests += b.Requests
			pt.Pages += b.Pages
			pt.Errors += b.Errors
			pt.Bytes += b.Bytes
			pt.Status2xx += b.Status2xx
			pt.Status3xx += b.Status3xx
			pt.Status4xx += b.Status4xx
			pt.Status5xx += b.Status5xx
		}
	}

	var visitors int64
	for _, hll := range dayHLL {
		visitors += core.EstimateHLL(hll)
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
	_ = tzOffsetMin

	return core.EdgeTrafficReport{
		Range:                  rng,
		BucketSeconds:          int(bucketDur.Seconds()),
		From:                   from,
		To:                     to,
		IngressNodes:           len(ingressNodes),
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
		s.writeError(w, r, invalid("redirect", err.Error()))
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
