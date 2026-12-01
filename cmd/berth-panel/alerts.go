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
	"github.com/evumi/berth/internal/panel/alerts"
	"github.com/evumi/berth/internal/panel/autoscale"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/otel"
	"github.com/evumi/berth/internal/panel/store"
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

func newAlerts(f alertFlags, db store.Store, send func(notify.Event), health func() map[string]time.Time, hb heartbeats, storage func(context.Context, string) ([]alerts.StorageHealth, bool), atMax func() map[string]alerts.AutoscaleAtMaxState, otelMgr *otel.Manager, moeExec alerts.MoeExecutor, publicIP string, log *slog.Logger) (*alerts.Manager, *uptime.Manager) {
	var otelSrc alerts.OTelSource
	if otelMgr != nil {
		otelSrc = otelAlertAdapter{m: otelMgr}
	}
	a := alerts.New(alerts.Config{Store: db, Notify: send, Health: health, NodeDisk: nodeDisk(hb), Storage: storage, AutoscaleAtMax: atMax, OTel: otelSrc, Moe: moeExec, Log: log.With("component", "alerts")})
	u := uptime.New(uptime.Config{Store: db, AllowPrivate: f.uptimeAllowPrivate, Guard: outbound.PublicGuard{LocalAddrs: hostAddrsWith(publicIP)},
		Log: log.With("component", "uptime")})
	return a, u
}

// hostAddrsWith adds the configured public IP to the interface addresses: behind cloud NAT the
// public address is on no interface, and probes must still treat it as the panel's own.
func hostAddrsWith(publicIP string) func() []netip.Addr {
	extra, err := netip.ParseAddr(publicIP)
	return func() []netip.Addr {
		addrs := outbound.HostAddrs()
		if err == nil {
			addrs = append(addrs, extra.Unmap())
		}
		return addrs
	}
}

// ---- end alerts and uptime monitors ----
