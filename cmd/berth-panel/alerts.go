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
	"github.com/evumi/berth/internal/panel/notify"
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

func newAlerts(f alertFlags, db store.Store, send func(notify.Event), health func() map[string]time.Time, hb heartbeats, storage func(context.Context, string) ([]alerts.StorageHealth, bool), publicIP string, log *slog.Logger) (*alerts.Manager, *uptime.Manager) {
	a := alerts.New(alerts.Config{Store: db, Notify: send, Health: health, NodeDisk: nodeDisk(hb), Storage: storage, Log: log.With("component", "alerts")})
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
