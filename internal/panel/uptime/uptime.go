// Package uptime runs the org's HTTP(S) uptime monitors from the panel and serves their
// configuration and history (ARCHITECTURE "Alerts and uptime monitors"). Probes go only to
// public addresses: every dial is checked after DNS by outbound.PublicGuard, so neither a
// redirect nor DNS rebinding reaches the panel's network. Failing monitors feed the
// "uptime" alert rule (internal/panel/alerts).
package uptime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/outbound"
	"github.com/evumi/berth/internal/panel/store"
)

// Limits.
const (
	MaxMonitors    = 50
	maxURL         = 2048
	maxName        = 100
	maxKeyword     = 256
	defaultTimeout = 10
)

// Intervals a monitor can use, in seconds.
var Intervals = []int{30, 60, 300}

// InputError is a validation problem safe to show (API 422).
type InputError struct{ Field, Message string }

func (e *InputError) Error() string { return e.Message }
func (e *InputError) Unwrap() error { return core.ErrInvalid }

// Config wires the manager.
type Config struct {
	Store store.Store
	// AllowPrivate lets monitors reach loopback and private addresses (development and tests).
	AllowPrivate bool
	// Guard decides which addresses a probe may connect to (zero value: public addresses,
	// and the panel host's own addresses on 80/443 only).
	Guard outbound.PublicGuard
	// Lookup resolves a host when a monitor is saved (nil: the system resolver).
	Lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	// Tick is how often due monitors are looked for (default 5 s); Concurrency bounds probes
	// in flight (default 16).
	Tick        time.Duration
	Concurrency int
	Now         func() time.Time
	Log         *slog.Logger

	// control replaces the dial guard in tests (a loopback server stands in for a public one).
	control func(network, address string, c syscall.RawConn) error
}

// Manager serves monitors and runs their probes.
type Manager struct {
	cfg   Config
	probe *prober
}

// New builds a manager. Probing starts with Run.
func New(cfg Config) *Manager {
	if cfg.Guard.LocalPorts == nil {
		cfg.Guard.LocalPorts = []int{80, 443}
	}
	if cfg.Lookup == nil {
		cfg.Lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	if cfg.Tick <= 0 {
		cfg.Tick = 5 * time.Second
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 16
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Manager{cfg: cfg, probe: newProber(cfg)}
}

func (m *Manager) now() time.Time { return m.cfg.Now().UTC() }

// Input creates a monitor (unset fields take defaults) or changes one (nil keeps the value).
type Input struct {
	Name                *string `json:"name"`
	URL                 *string `json:"url"`
	Method              *string `json:"method"`
	IntervalSeconds     *int    `json:"interval_seconds"`
	TimeoutSeconds      *int    `json:"timeout_seconds"`
	StatusMin           *int    `json:"status_min"`
	StatusMax           *int    `json:"status_max"`
	Keyword             *string `json:"keyword"`
	FailuresBeforeAlert *int    `json:"failures_before_alert"`
	Enabled             *bool   `json:"enabled"`
	ServiceID           *string `json:"service_id"`
	EnvironmentID       *string `json:"environment_id"`
}

// apply validates in onto mon.
func (m *Manager) apply(ctx context.Context, mon *store.UptimeMonitor, in Input) error {
	if in.URL != nil {
		u, err := m.checkURL(ctx, strings.TrimSpace(*in.URL))
		if err != nil {
			return err
		}
		mon.URL = u
	}
	if in.Name != nil {
		mon.Name = strings.TrimSpace(*in.Name)
	}
	if mon.Name == "" {
		if u, err := url.Parse(mon.URL); err == nil {
			mon.Name = u.Host
		}
	}
	if utf8.RuneCountInString(mon.Name) > maxName || strings.ContainsAny(mon.Name, "\r\n\t") {
		return &InputError{"name", fmt.Sprintf("name must be at most %d characters on one line", maxName)}
	}
	if in.Method != nil {
		mon.Method = strings.ToUpper(strings.TrimSpace(*in.Method))
	}
	if mon.Method != "GET" && mon.Method != "HEAD" {
		return &InputError{"method", "method must be GET or HEAD"}
	}
	if in.IntervalSeconds != nil {
		mon.IntervalSeconds = *in.IntervalSeconds
	}
	valid := false
	for _, v := range Intervals {
		valid = valid || v == mon.IntervalSeconds
	}
	if !valid {
		return &InputError{"interval_seconds", "interval_seconds must be 30, 60 or 300"}
	}
	if in.TimeoutSeconds != nil {
		mon.TimeoutSeconds = *in.TimeoutSeconds
	}
	if mon.TimeoutSeconds < 1 || mon.TimeoutSeconds > 30 || mon.TimeoutSeconds >= mon.IntervalSeconds {
		return &InputError{"timeout_seconds", "timeout_seconds must be from 1 to 30 and shorter than the interval"}
	}
	if in.StatusMin != nil {
		mon.StatusMin = *in.StatusMin
	}
	if in.StatusMax != nil {
		mon.StatusMax = *in.StatusMax
	}
	if mon.StatusMin < 100 || mon.StatusMax > 599 || mon.StatusMin > mon.StatusMax {
		return &InputError{"status_min", "the expected status range must lie within 100-599, lowest first"}
	}
	if in.Keyword != nil {
		mon.Keyword = *in.Keyword
	}
	if len(mon.Keyword) > maxKeyword || strings.ContainsAny(mon.Keyword, "\r\n") {
		return &InputError{"keyword", fmt.Sprintf("keyword must be at most %d bytes on one line", maxKeyword)}
	}
	if mon.Keyword != "" && mon.Method == "HEAD" {
		return &InputError{"keyword", "a HEAD request has no body to search; use GET"}
	}
	if in.FailuresBeforeAlert != nil {
		mon.FailuresBeforeAlert = *in.FailuresBeforeAlert
	}
	if mon.FailuresBeforeAlert < 1 || mon.FailuresBeforeAlert > 10 {
		return &InputError{"failures_before_alert", "failures_before_alert must be from 1 to 10"}
	}
	if in.Enabled != nil {
		mon.Enabled = *in.Enabled
	}
	if in.ServiceID != nil {
		mon.ServiceID = *in.ServiceID
	}
	if in.EnvironmentID != nil {
		mon.EnvironmentID = *in.EnvironmentID
	}
	if (mon.ServiceID == "") != (mon.EnvironmentID == "") {
		return &InputError{"environment_id", "a monitor links a service and one of its environments together"}
	}
	return nil
}

// checkURL validates a monitor URL. A host that resolves now to an address a probe may not
// reach is refused here for a clear message; the dial guard still decides on every probe.
func (m *Manager) checkURL(ctx context.Context, raw string) (string, error) {
	bad := &InputError{"url", "url must be an absolute http or https URL without credentials, at most 2048 characters"}
	if raw == "" || len(raw) > maxURL || strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return "", bad
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Hostname() == "" || u.Opaque != "" {
		return "", bad
	}
	port := 80
	if u.Scheme == "https" {
		port = 443
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", bad
		}
		port = n
	}
	u.Fragment, u.RawFragment = "", ""
	if m.cfg.AllowPrivate {
		return u.String(), nil
	}
	refused := &InputError{"url", "url must point to a public address; private, local, mesh and metadata addresses are refused"}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		if !m.cfg.Guard.Allowed(ip, port) {
			return "", refused
		}
		return u.String(), nil
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") ||
		strings.HasSuffix(strings.ToLower(host), ".internal") {
		return "", refused
	}
	lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := m.cfg.Lookup(lctx, host)
	if err != nil {
		// Not resolvable yet (DNS still being set up): the probe reports dns failures.
		return u.String(), nil
	}
	for _, a := range addrs {
		if !m.cfg.Guard.Allowed(a, port) {
			return "", refused
		}
	}
	return u.String(), nil
}

// Create adds a monitor.
func (m *Manager) Create(ctx context.Context, orgID string, in Input, by string) (*Monitor, error) {
	os := m.cfg.Store.Org(orgID)
	list, err := os.UptimeMonitors(ctx)
	if err != nil {
		return nil, err
	}
	if len(list) >= MaxMonitors {
		return nil, &InputError{"url", fmt.Sprintf("an organization has at most %d uptime monitors", MaxMonitors)}
	}
	if in.URL == nil {
		return nil, &InputError{"url", "url is required"}
	}
	mon := &store.UptimeMonitor{Method: "GET", IntervalSeconds: 60, TimeoutSeconds: defaultTimeout, StatusMin: 200, StatusMax: 399,
		FailuresBeforeAlert: 3, Enabled: true, CreatedBy: by}
	if err := m.apply(ctx, mon, in); err != nil {
		return nil, err
	}
	mon.CreatedAt = m.now()
	if err := os.CreateUptimeMonitor(ctx, mon); err != nil {
		if errors.Is(err, core.ErrConflict) {
			return nil, &InputError{"url", "a monitor for this URL already exists"}
		}
		return nil, err
	}
	return m.view(ctx, os, *mon)
}

// Update changes a monitor's configuration.
func (m *Manager) Update(ctx context.Context, orgID, id string, in Input) (*Monitor, error) {
	os := m.cfg.Store.Org(orgID)
	mon, err := os.UptimeMonitor(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := m.apply(ctx, mon, in); err != nil {
		return nil, err
	}
	mon.UpdatedAt = m.now()
	if err := os.UpdateUptimeMonitor(ctx, mon); err != nil {
		if errors.Is(err, core.ErrConflict) {
			return nil, &InputError{"url", "a monitor for this URL already exists"}
		}
		return nil, err
	}
	return m.view(ctx, os, *mon)
}

// Delete removes a monitor with its history; it returns the deleted monitor.
func (m *Manager) Delete(ctx context.Context, orgID, id string) (*store.UptimeMonitor, error) {
	os := m.cfg.Store.Org(orgID)
	mon, err := os.UptimeMonitor(ctx, id)
	if err != nil {
		return nil, err
	}
	return mon, os.DeleteUptimeMonitor(ctx, id)
}

// MonitorDomain creates the one-click monitor of one of a service's production domains:
// https://<hostname>/ linked to the service.
func (m *Manager) MonitorDomain(ctx context.Context, orgID, serviceID, domainID, by string) (*Monitor, error) {
	os := m.cfg.Store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	domains, err := os.Domains(ctx, svc.ID, "")
	if err != nil {
		return nil, err
	}
	for _, d := range domains {
		if d.ID != domainID {
			continue
		}
		env, err := os.Environment(ctx, d.EnvironmentID)
		if err != nil {
			return nil, err
		}
		if env.Kind != core.EnvProduction {
			return nil, &InputError{"domain_id", "only production domains can be monitored this way; add a monitor with its URL instead"}
		}
		raw := "https://" + d.Hostname + "/"
		name := svc.Name + " · " + d.Hostname
		if utf8.RuneCountInString(name) > maxName {
			name = d.Hostname
		}
		return m.Create(ctx, orgID, Input{URL: &raw, Name: &name, ServiceID: &svc.ID, EnvironmentID: &env.ID}, by)
	}
	return nil, fmt.Errorf("domain %s: %w", domainID, core.ErrNotFound)
}
