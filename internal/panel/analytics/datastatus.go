package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/evumi/berth/internal/core"
)

const (
	dataStatusReceiving = "receiving"
	dataStatusStale     = "stale"
	dataStatusEmpty     = "empty"

	dataStatusTTL     = 10 * time.Minute
	dataStatusRetry   = 30 * time.Second
	dataStatusTimeout = 5 * time.Second
)

type dataStatusEntry struct {
	status string
	until  time.Time
}

// dataStatus is what Evumi reports for a site: receiving with a visit in the last 7 days, stale
// with older visits only, empty with none. A site that cannot be read is "" (unknown), never an
// error. A known answer is cached for dataStatusTTL; an unknown one only for dataStatusRetry, so
// an Evumi outage does not hide a receiving site for long.
func (s *Service) dataStatus(ctx context.Context, orgID string, conn *core.AnalyticsConnection, prov *core.AnalyticsProvider, siteID string) string {
	key := conn.ID + "|" + siteID
	now := s.now()
	s.statusMu.Lock()
	cached, ok := s.statuses[key]
	s.statusMu.Unlock()
	if ok && now.Before(cached.until) {
		return cached.status
	}
	status := s.probeDataStatus(ctx, orgID, conn, prov, siteID, now)
	s.statusMu.Lock()
	ttl := dataStatusTTL
	if status == "" {
		ttl = dataStatusRetry
	}
	s.statuses[key] = dataStatusEntry{status: status, until: now.Add(ttl)}
	s.statusMu.Unlock()
	return status
}

func (s *Service) probeDataStatus(ctx context.Context, orgID string, conn *core.AnalyticsConnection, prov *core.AnalyticsProvider, siteID string, now time.Time) string {
	meta, err := providerMetaOf(prov)
	if err != nil {
		return ""
	}
	token, err := s.token(ctx, orgID, conn.ID, false)
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, dataStatusTimeout)
	defer cancel()
	u := meta.SDKBase + "/sites/" + url.PathEscape(siteID) + "/reports/overview"
	week, err := s.visitorsIn(ctx, prov, u, token, now.AddDate(0, 0, -7), now)
	if err != nil {
		return ""
	}
	if week > 0 {
		return dataStatusReceiving
	}
	year, err := s.visitorsIn(ctx, prov, u, token, now.AddDate(0, 0, -366), now)
	if err != nil {
		return ""
	}
	if year > 0 {
		return dataStatusStale
	}
	return dataStatusEmpty
}

// visitorsIn reads the visitor count of one overview window, the report range being UTC
// milliseconds with the end exclusive.
func (s *Service) visitorsIn(ctx context.Context, prov *core.AnalyticsProvider, u, token string, start, end time.Time) (float64, error) {
	body, err := json.Marshal(map[string]int64{"start": start.UnixMilli(), "end": end.UnixMilli()})
	if err != nil {
		return 0, fmt.Errorf("analytics data status: %w", err)
	}
	resp, err := s.reportCall(ctx, prov, http.MethodPost, u, body, token)
	if err != nil {
		return 0, err
	}
	if resp.Status != http.StatusOK {
		return 0, fmt.Errorf("evumi overview: status %d", resp.Status)
	}
	var out struct {
		Visitors *float64 `json:"visitors"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil || out.Visitors == nil {
		return 0, errors.New("evumi overview has no visitor count")
	}
	return *out.Visitors, nil
}
