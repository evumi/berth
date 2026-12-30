package main

// ---- alerts and uptime monitors (internal/panel/alerts, internal/panel/uptime) ----

import (
	"context"
	"flag"
	"github.com/evumi/berth/internal/panel/outbound"
	"log/slog"
	"net/netip"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/alerts"
	"github.com/evumi/berth/internal/panel/autoscale"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/otel"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/telemetry"
	"github.com/evumi/berth/internal/panel/uptime"
)

type alertFlags struct {
	uptimeAllowPrivate bool
}

func (f *alertFlags) register() {
	flag.BoolVar(&f.uptimeAllowPrivate, "uptime-allow-private", false,
		"let uptime monitors probe loopback/private/mesh addresses (development only)")
}

type heartbeats interface {
	LastHeartbeat(nodeID string) (*agentpb.Heartbeat, bool)
}

// nodeDisk is the used share of a node's data disk from its last heartbeat, as df counts it.
func nodeDisk(hb heartbeats) func(string) (float64, bool) {
	return func(id string) (float64, bool) {
		h, ok := hb.LastHeartbeat(id)
		if !ok || h.GetDiskTotalMb() <= 0 {
			return 0, false // no heartbeat yet, or an agent that does not report its disk size
		}
		total, free := float64(h.GetDiskTotalMb()), float64(h.GetDiskFreeMb())
		return min(max((total-free)*100/total, 0), 100), true
	}
}

type otelAlertAdapter struct{ m *otel.Manager }

func (a otelAlertAdapter) QueryRED(ctx context.Context, orgID, serviceID, envID string, window time.Duration) (alerts.OTelREDObservation, bool) {
	s, ok := a.m.QueryAlertRED(ctx, orgID, serviceID, envID, window)
	if !ok {
		return alerts.OTelREDObservation{}, false
	}
	return alerts.OTelREDObservation{
		Requests:           s.Requests,
		Errors:             s.Errors,
		ErrorRate:          s.ErrorRate,
		P95MS:              s.P95MS,
		TopOperation:       s.TopOperation,
		SampleTraceID:      s.SampleTraceID,
		SampleErrorType:    s.SampleErrorType,
		SampleErrorMessage: s.SampleErrorMessage,
	}, true
}

func (a otelAlertAdapter) QueryDropped(ctx context.Context, orgID, serviceID, envID string) (map[string]uint64, bool) {
	return a.m.QueryAlertDropped(ctx, orgID, serviceID, envID)
}

func (a otelAlertAdapter) QueryNewErrors(ctx context.Context, orgID, serviceID, envID string, window time.Duration) ([]alerts.OTelErrorIssueObservation, bool) {
	items, ok := a.m.QueryAlertNewErrors(ctx, orgID, serviceID, envID, window)
	if !ok {
		return nil, false
	}
	out := make([]alerts.OTelErrorIssueObservation, 0, len(items))
	for _, it := range items {
		out = append(out, alerts.OTelErrorIssueObservation{
			IssueID:          it.ID,
			ErrorType:        it.ErrorType,
			Title:            it.Title,
			Culprit:          it.Culprit,
			Status:           it.Status,
			TotalCount:       it.TotalCount,
			LastDeploymentID: it.LastDeploymentID,
			LastCommitSHA:    it.LastCommitSHA,
			SampleTraceID:    it.SampleTraceID,
			FirstSeenAt:      it.FirstSeenAt,
			RegressedAt:      it.RegressedAt,
		})
	}
	return out, true
}

func (a otelAlertAdapter) QueryErrorIssues(ctx context.Context, orgID string, issueIDs []string) (map[string]alerts.OTelErrorIssueObservation, bool) {
	items, ok := a.m.QueryAlertErrorIssues(ctx, orgID, issueIDs)
	if !ok {
		return nil, false
	}
	out := make(map[string]alerts.OTelErrorIssueObservation, len(items))
	for id, it := range items {
		out[id] = alerts.OTelErrorIssueObservation{
			IssueID:          it.ID,
			ErrorType:        it.ErrorType,
			Title:            it.Title,
			Culprit:          it.Culprit,
			Status:           it.Status,
			TotalCount:       it.TotalCount,
			LastDeploymentID: it.LastDeploymentID,
			LastCommitSHA:    it.LastCommitSHA,
			SampleTraceID:    it.SampleTraceID,
			FirstSeenAt:      it.FirstSeenAt,
			RegressedAt:      it.RegressedAt,
		}
	}
	return out, true
}

func (a otelAlertAdapter) QueryErrorSpike(ctx context.Context, orgID, serviceID, envID string, window time.Duration) (alerts.OTelErrorSpikeObservation, bool) {
	s, ok := a.m.QueryAlertErrorSpike(ctx, orgID, serviceID, envID, window)
	if !ok {
		return alerts.OTelErrorSpikeObservation{}, false
	}
	return alerts.OTelErrorSpikeObservation{
		Count:         s.Count,
		TopIssueID:    s.TopIssueID,
		TopErrorType:  s.TopErrorType,
		TopTitle:      s.TopTitle,
		TopCulprit:    s.TopCulprit,
		TopCommitSHA:  s.TopCommitSHA,
		SampleTraceID: s.SampleTraceID,
	}, true
}

func autoscaleAtMax(c *autoscale.Controller) func() map[string]alerts.AutoscaleAtMaxState {
	if c == nil {
		return nil
	}
	return func() map[string]alerts.AutoscaleAtMaxState {
		in := c.AtMaxStatus()
		out := make(map[string]alerts.AutoscaleAtMaxState, len(in))
		for k, v := range in {
			out[k] = alerts.AutoscaleAtMaxState{Since: v.Since, Max: v.Max, Demand: v.Demand}
		}
		return out
	}
}

// alertMetrics reads minute metrics where agentsrv writes them: the telemetry store. The main
// store's http_metrics and metrics tables stop receiving rows once a telemetry store is set, so
// rules evaluated against them see an idle service forever. Until the legacy rows are backfilled
// (IsMigrated), a target the telemetry store has nothing for is read from the main store.
type alertMetrics struct {
	main     store.Store
	tel      *telemetry.Store
	migrated func() bool
}

func (a alertMetrics) slug(ctx context.Context, orgID string) (string, bool, error) {
	org, err := a.main.Org(orgID).Get(ctx)
	if err != nil {
		return "", false, err
	}
	return org.Slug, telemetry.ValidateOrgSlug(org.Slug) == nil, nil
}

func (a alertMetrics) HTTPMetrics(ctx context.Context, orgID, serviceID, envID string, since time.Time) ([]store.HTTPMetric, error) {
	slug, ok, err := a.slug(ctx, orgID)
	if err != nil {
		return nil, err
	}
	var pts []store.HTTPMetric
	if ok {
		if pts, err = a.tel.HTTPMetrics1m(ctx, orgID, slug, serviceID, envID, since, time.Minute); err != nil {
			return nil, err
		}
	}
	if len(pts) == 0 && !a.migrated() {
		return a.main.Org(orgID).HTTPMetrics(ctx, serviceID, envID, since, time.Minute)
	}
	return pts, nil
}

func (a alertMetrics) InstanceMetrics(ctx context.Context, orgID string, instanceIDs []string, since time.Time) ([]store.MetricPoint, error) {
	slug, ok, err := a.slug(ctx, orgID)
	if err != nil {
		return nil, err
	}
	var pts []store.MetricPoint
	if ok {
		if pts, err = a.tel.ServiceMetrics1m(ctx, orgID, slug, instanceIDs, since); err != nil {
			return nil, err
		}
	}
	if len(pts) == 0 && !a.migrated() {
		return a.main.Org(orgID).Metrics(ctx, instanceIDs, since)
	}
	return pts, nil
}

// newAlertMetrics is nil without a telemetry store: the evaluator then reads the main store,
// which is where agentsrv writes in that case.
func newAlertMetrics(db store.Store, tel *telemetry.Store, migrated func() bool) alerts.MetricsSource {
	if tel == nil {
		return nil
	}
	if migrated == nil {
		migrated = func() bool { return true }
	}
	return alertMetrics{main: db, tel: tel, migrated: migrated}
}

// edgeOutages hands the edge_no_backend rule what the connected ingress nodes report, with the
// nodes' names for the notice.
func edgeOutages(src interface {
	EdgeBackendOutages() []agentsrv.EdgeBackendOutage
}, nodes func(context.Context) ([]core.Node, error)) func() []alerts.EdgeOutage {
	return func() []alerts.EdgeOutage {
		reported := src.EdgeBackendOutages()
		if len(reported) == 0 {
			return []alerts.EdgeOutage{}
		}
		names := map[string]string{}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if ns, err := nodes(ctx); err == nil {
			for _, n := range ns {
				names[n.ID] = n.Name
			}
		}
		out := make([]alerts.EdgeOutage, 0, len(reported))
		for _, o := range reported {
			out = append(out, alerts.EdgeOutage{NodeID: o.NodeID, NodeName: names[o.NodeID], ServiceID: o.ServiceID,
				EnvironmentID: o.EnvironmentID, Host: o.Host, Since: o.Since, Until: o.Until, Responses: o.Responses, Reason: o.Reason})
		}
		return out
	}
}

func newAlerts(f alertFlags, db store.Store, send func(notify.Event), health func() map[string]time.Time, hb heartbeats, storage func(context.Context, string) ([]alerts.StorageHealth, bool), atMax func() map[string]alerts.AutoscaleAtMaxState, otelMgr *otel.Manager, moeExec alerts.MoeExecutor, metrics alerts.MetricsSource, edge func() []alerts.EdgeOutage, edgeReporting func() map[string]bool, meshes func() []alerts.MeshCondition, publicIP string, log *slog.Logger) (*alerts.Manager, *uptime.Manager) {
	var otelSrc alerts.OTelSource
	if otelMgr != nil {
		otelSrc = otelAlertAdapter{m: otelMgr}
	}
	a := alerts.New(alerts.Config{Store: db, Notify: send, Health: health, NodeDisk: nodeDisk(hb), Storage: storage, AutoscaleAtMax: atMax, OTel: otelSrc, Moe: moeExec, Metrics: metrics, EdgeOutages: edge, EdgeReporting: edgeReporting, Mesh: meshes, Log: log.With("component", "alerts")})
	u := uptime.New(uptime.Config{Store: db, AllowPrivate: f.uptimeAllowPrivate, Guard: outbound.PublicGuard{LocalAddrs: hostAddrsWith(publicIP)},
		Log: log.With("component", "uptime")})
	return a, u
}

// hostAddrsWith adds the configured public IP to the interface addresses: behind cloud NAT the
// public address is on no interface, and probes must still treat it as the panel's own.
func hostAddrsWith(publicIP string) func() []netip.Addr {
	extra, err := netip.ParseAddr(publicIP)
	if err != nil {
		return outbound.HostAddrs
	}
	extra = extra.Unmap().WithZone("")
	return func() []netip.Addr {
		base := outbound.HostAddrs()
		out := make([]netip.Addr, len(base)+1)
		copy(out, base)
		out[len(base)] = extra
		return out
	}
}

// ---- end alerts and uptime monitors ----
