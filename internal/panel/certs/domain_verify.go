package certs

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
)

// Recheck timing of custom domain DNS (ARCHITECTURE §6 "Custom domain DNS").
const (
	dnsRecheckMin     = 10 * time.Second // first retry after a failing check
	dnsRecheckMax     = time.Hour        // failing checks back off up to this
	dnsRecheckPassing = time.Hour        // a passing domain is rechecked this often
	dnsCheckWorkers   = 8
	// dnsRefreshMinInterval: a "Refresh" within this of the last check returns that result.
	dnsRefreshMinInterval = 5 * time.Second
	// A persisted passing result this fresh lets an order start right after a panel restart,
	// before the verifier has run.
	dnsPersistedFresh = 2 * time.Hour
)

// ErrDNSUnavailable: this manager runs without DNS verification (tests, custom issuers).
var ErrDNSUnavailable = errors.New("domain DNS checks unavailable")

// ErrDNSNotApplicable: platform-assigned names are not verified.
var ErrDNSNotApplicable = errors.New("platform hostnames need no DNS verification")

// domainDNSWriter persists a domain's DNS state. *sqlite.orgStore implements it; stores that
// do not (in-memory test stores) keep the state in the verifier only.
type domainDNSWriter interface {
	UpdateDomainDNS(ctx context.Context, id string, st *core.DomainDNS) error
}

type hostDNS struct {
	fails   int
	next    time.Time
	last    *core.DomainDNS
	running bool
	done    chan struct{} // closed when the running check ends (Refresh waits on it)
	refresh bool          // the running check restarts the backoff (a Refresh started or joined it)
	checked bool          // last comes from a check of this process (not the persisted row)
}

// start marks st running; the caller holds v.mu.
func (st *hostDNS) start(refresh bool) {
	st.running, st.refresh, st.done = true, refresh, make(chan struct{})
}

// finish ends the running mark; the caller holds v.mu.
func (st *hostDNS) finish() {
	st.running = false
	if st.done != nil {
		close(st.done)
		st.done = nil
	}
}

// domainVerifier checks custom hostnames' DNS outside the serialized certificate sync, with
// per-host backoff and bounded concurrency. The sync only reads its results.
type domainVerifier struct {
	m     *Manager
	check func(context.Context, string) core.DomainDNS
	sem   chan struct{}
	kick  chan struct{}

	mu     sync.Mutex
	hosts  map[string]*hostDNS
	exempt map[string]bool // hostnames whose certificate uses DNS-01
	// ready: a sync has set exempt. Until then a DNS-01 name is indistinguishable from an
	// HTTP-01 one, and checking it would probe it and audit a bogus status at every start.
	ready bool
	// warned remembers the renewal warning per host and certificate expiry, so a failing
	// renewal does not write an audit entry on every sync.
	warned map[string]time.Time
}

func newDomainVerifier(m *Manager, check func(context.Context, string) core.DomainDNS) *domainVerifier {
	return &domainVerifier{m: m, check: check, sem: make(chan struct{}, dnsCheckWorkers), kick: make(chan struct{}, 1),
		hosts: map[string]*hostDNS{}, exempt: map[string]bool{}, warned: map[string]time.Time{}}
}

func dnsBackoff(fails int) time.Duration {
	if fails <= 0 {
		return dnsRecheckMin
	}
	d := dnsRecheckMin << min(fails-1, 20)
	if d > dnsRecheckMax || d <= 0 {
		return dnsRecheckMax
	}
	return d
}

// needsDNS reports domains the verifier owns: custom names with an HTTP-01 certificate.
func needsDNS(d core.Domain) bool {
	return !d.UsesPlatformCertificate()
}

func (v *domainVerifier) run(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		if _, err := v.dispatch(ctx); err != nil && ctx.Err() == nil {
			v.m.log.Warn("domain DNS checks", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-v.kick:
		}
	}
}

func (v *domainVerifier) wake() {
	select {
	case v.kick <- struct{}{}:
	default:
	}
}

// dispatch starts the checks that are due and returns a wait for them (tests wait; the loop
// does not, so one slow host never holds the others).
func (v *domainVerifier) dispatch(ctx context.Context) (func(), error) {
	v.mu.Lock()
	ready := v.ready
	v.mu.Unlock()
	if !ready {
		return func() {}, nil
	}
	domains, err := v.m.st.System().AllDomains(ctx)
	if err != nil {
		return func() {}, err
	}
	now := v.m.cfg.Now()
	byHost := map[string][]core.Domain{}
	for _, d := range domains {
		if needsDNS(d) {
			h := strings.ToLower(d.Hostname)
			byHost[h] = append(byHost[h], d)
		}
	}
	for _, th := range v.m.tenantExtraHosts(ctx) {
		h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(th.Hostname), "."))
		if th.OrgID != "" && hostRE.MatchString(h) {
			if _, ok := byHost[h]; !ok {
				byHost[h] = []core.Domain{}
			}
		}
	}
	var wg sync.WaitGroup
	v.mu.Lock()
	for h := range v.hosts {
		if byHost[h] == nil {
			v.hosts[h].finish() // a Refresh waiting on a check of a deleted domain returns
			delete(v.hosts, h)
		}
	}
	for h, ds := range byHost {
		if v.exempt[h] {
			// DNS-01 now: an earlier HTTP check result must not shadow the exempt row.
			if st := v.hosts[h]; st != nil {
				st.finish()
			}
			delete(v.hosts, h)
			v.mu.Unlock()
			v.markExempt(ctx, ds)
			v.mu.Lock()
			continue
		}
		st := v.hosts[h]
		if st == nil {
			// Migration and restarts: the first pass checks every domain right away.
			var persisted *core.DomainDNS
			if len(ds) > 0 {
				persisted = ds[0].DNS
			}
			st = &hostDNS{last: persisted}
			v.hosts[h] = st
		}
		if st.running || now.Before(st.next) {
			continue
		}
		st.start(false)
		wg.Add(1)
		go func(h string, ds []core.Domain) {
			defer wg.Done()
			v.runCheck(ctx, h, ds, false)
		}(h, ds)
	}
	v.mu.Unlock()
	return wg.Wait, nil
}

func (v *domainVerifier) markExempt(ctx context.Context, ds []core.Domain) {
	for _, d := range ds {
		if d.DNS != nil && d.DNS.Status == core.DomainDNSExempt {
			continue
		}
		st := &core.DomainDNS{Status: core.DomainDNSExempt, Verification: "dns01", Expected: []core.DomainDNSRecord{}, Found: []core.DomainDNSRecord{},
			Message: "The certificate is issued through DNS-01, so HTTP checks are skipped. Point the hostname at Berth's ingress to receive traffic.", CheckedAt: v.m.cfg.Now()}
		v.persist(ctx, d, st)
	}
}

// runCheck checks one hostname, waiting for a worker slot. refresh: the user asked; the
// backoff starts over.
func (v *domainVerifier) runCheck(ctx context.Context, host string, ds []core.Domain, refresh bool) *core.DomainDNS {
	select {
	case v.sem <- struct{}{}:
	case <-ctx.Done():
		v.mu.Lock()
		if st := v.hosts[host]; st != nil {
			st.finish()
		}
		v.mu.Unlock()
		return nil
	}
	res := v.check(ctx, host)
	<-v.sem
	now := v.m.cfg.Now()
	res.CheckedAt = now

	v.mu.Lock()
	st := v.hosts[host]
	if st == nil {
		st = &hostDNS{}
		v.hosts[host] = st
	}
	prev := st.last
	refresh = refresh || st.refresh
	switch {
	case res.Passing():
		st.fails = 0
	case refresh || (prev != nil && !sameFound(prev, &res)):
		// The user changed something, or DNS did: look again soon.
		st.fails = 1
	default:
		st.fails++
	}
	wait := dnsRecheckPassing
	if !res.Passing() {
		wait = dnsBackoff(st.fails)
	}
	st.next = now.Add(wait)
	res.NextCheckAt = st.next
	st.last = &res
	st.finish()
	st.checked = true
	v.mu.Unlock()

	for _, d := range ds {
		v.persist(ctx, d, &res)
		if prev == nil || prev.Status != res.Status || prev.Reason != res.Reason {
			from := ""
			if prev != nil {
				from = prev.Status
			}
			v.m.log.Info("domain DNS status", "domain", d.ID, "hostname", d.Hostname, "from", from, "to", res.Status, "reason", res.Reason)
			v.event(ctx, d, "domain.dns_status", map[string]any{"hostname": d.Hostname, "from": from, "to": res.Status, "reason": res.Reason})
		}
	}
	if res.Passing() && (prev == nil || !prev.Passing()) {
		v.m.DomainsChanged()
	}
	return &res
}

func sameFound(a, b *core.DomainDNS) bool {
	return slices.Equal(a.Found, b.Found)
}

func (v *domainVerifier) persist(ctx context.Context, d core.Domain, st *core.DomainDNS) {
	w, ok := v.m.st.Org(d.OrgID).(domainDNSWriter)
	if !ok {
		return
	}
	if err := w.UpdateDomainDNS(ctx, d.ID, st); err != nil && !errors.Is(err, core.ErrNotFound) && ctx.Err() == nil {
		v.m.log.Warn("store domain DNS status", "domain", d.ID, "err", err)
	}
}

// event writes an org audit entry (actor "": the system). Only hostnames and status codes.
func (v *domainVerifier) event(ctx context.Context, d core.Domain, action string, meta map[string]any) {
	if err := audit.Record(ctx, v.m.st.Org(d.OrgID), "", action, "domain:"+d.ID, meta); err != nil && ctx.Err() == nil {
		v.m.log.Warn("audit domain DNS event", "domain", d.ID, "err", err)
	}
}

// state is the freshest DNS state of a host: the verifier's, else a recent persisted one.
func (v *domainVerifier) state(host string, ds []core.Domain) *core.DomainDNS {
	v.mu.Lock()
	h := strings.ToLower(host)
	st := v.hosts[h]
	var last *core.DomainDNS
	if st != nil && st.checked && !v.exempt[h] {
		last = st.last
	}
	v.mu.Unlock()
	if last != nil {
		return last
	}
	for _, d := range ds {
		if d.DNS != nil && v.m.cfg.Now().Sub(d.DNS.CheckedAt) < dnsPersistedFresh {
			return d.DNS
		}
	}
	return nil
}

func (v *domainVerifier) setExempt(hosts map[string]bool) {
	v.mu.Lock()
	first := !v.ready
	v.exempt, v.ready = hosts, true
	v.mu.Unlock()
	if first {
		v.wake() // the startup pass was skipped; run it now
	}
}

// renewalWarning records, once per certificate, that a renewal is attempted while DNS does not
// reach Berth (the renewal still runs; the CA decides).
func (v *domainVerifier) renewalWarning(ctx context.Context, p plan, notAfter time.Time, st *core.DomainDNS) {
	key := strings.ToLower(p.name)
	v.mu.Lock()
	if v.warned[key].Equal(notAfter) {
		v.mu.Unlock()
		return
	}
	v.warned[key] = notAfter
	v.mu.Unlock()
	status, reason := "", ""
	if st != nil {
		status, reason = st.Status, st.Reason
	}
	v.m.log.Warn("renewing certificate while DNS does not reach Berth", "name", p.name, "dns_status", status, "reason", reason, "not_after", notAfter)
	for _, d := range p.domains {
		v.event(ctx, d, "domain.certificate_renewal_dns_warning", map[string]any{"hostname": d.Hostname, "dns_status": status, "reason": reason, "not_after": notAfter.UTC().Format(time.RFC3339)})
	}
}

// RefreshDomainDNS checks d now (the user's "Refresh"), restarts its backoff and wakes the
// certificate queue when it passes. It never places an ACME order and never resets the ACME
// failure backoff: a DNS answer does not prove the CA will now succeed.
func (m *Manager) RefreshDomainDNS(ctx context.Context, d core.Domain) (*core.DomainDNS, error) {
	if m.verifier == nil {
		return nil, ErrDNSUnavailable
	}
	if !needsDNS(d) {
		return nil, ErrDNSNotApplicable
	}
	host := strings.ToLower(d.Hostname)
	m.verifier.mu.Lock()
	if m.verifier.exempt[host] {
		m.verifier.mu.Unlock()
		st := &core.DomainDNS{Status: core.DomainDNSExempt, Verification: "dns01", Expected: []core.DomainDNSRecord{}, Found: []core.DomainDNSRecord{}, CheckedAt: m.cfg.Now(),
			Message: "The certificate is issued through DNS-01, so HTTP checks are skipped."}
		return st, nil
	}
	st := m.verifier.hosts[host]
	if st == nil {
		st = &hostDNS{last: d.DNS}
		m.verifier.hosts[host] = st
	}
	if st.last != nil && m.cfg.Now().Sub(st.last.CheckedAt) < dnsRefreshMinInterval && !st.last.CheckedAt.IsZero() {
		// Repeated clicks get the result of the check that just ran instead of new probes.
		last := *st.last
		m.verifier.mu.Unlock()
		return &last, nil
	}
	if st.running && st.done != nil {
		// A check of this host is already running (another click, or the background pass):
		// wait for its result instead of taking another worker slot for the same answer.
		st.refresh = true
		done := st.done
		m.verifier.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		m.verifier.mu.Lock()
		var last *core.DomainDNS
		if cur := m.verifier.hosts[host]; cur != nil && cur.last != nil {
			c := *cur.last
			last = &c
		}
		m.verifier.mu.Unlock()
		if last == nil {
			return nil, ErrDNSUnavailable
		}
		return last, nil
	}
	st.start(true)
	m.verifier.mu.Unlock()
	ds := []core.Domain{d}
	if all, err := m.st.System().AllDomains(ctx); err == nil {
		ds = ds[:0]
		for _, x := range all {
			if strings.EqualFold(x.Hostname, host) {
				ds = append(ds, x)
			}
		}
	}
	res := m.verifier.runCheck(ctx, host, ds, true)
	if res == nil {
		return nil, ctx.Err()
	}
	return res, nil
}

// DomainDNSState is the freshest DNS state known for d (API: list views).
func (m *Manager) DomainDNSState(d core.Domain) *core.DomainDNS {
	if m.verifier == nil {
		return d.DNS
	}
	if st := m.verifier.state(d.Hostname, nil); st != nil {
		return st
	}
	if d.DNS != nil && d.DNS.Status != core.DomainDNSExempt {
		// Moved to DNS-01 since the persisted HTTP check: until the next pass stores the
		// exempt row, the stored failure must not show.
		m.verifier.mu.Lock()
		exempt := m.verifier.exempt[strings.ToLower(d.Hostname)]
		m.verifier.mu.Unlock()
		if exempt {
			return &core.DomainDNS{Status: core.DomainDNSExempt, Verification: "dns01", Expected: []core.DomainDNSRecord{}, Found: []core.DomainDNSRecord{},
				Message: "The certificate is issued through DNS-01, so HTTP checks are skipped.", CheckedAt: m.cfg.Now()}
		}
	}
	return d.DNS
}

// DomainRetryAt exposes backoff/quotas without exposing keys or other domains.
func (m *Manager) DomainRetryAt(d core.Domain) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := CertID(strings.ToLower(d.Hostname))
	next := m.backoff[id].next
	if at := m.quotaWait[id]; at.After(next) {
		next = at
	}
	if !next.After(m.cfg.Now()) {
		return time.Time{}
	}
	return next
}

// DomainDNSExpected lists the records a user should create for host.
func (m *Manager) DomainDNSExpected(ctx context.Context, host string) ([]core.DomainDNSRecord, bool, error) {
	if m.checker == nil {
		if m.verifier == nil {
			return nil, false, ErrDNSUnavailable
		}
		// An injected checker (tests): records come with its first result.
		_, apex := recordName(host)
		return []core.DomainDNSRecord{}, apex, nil
	}
	return m.checker.Expected(ctx, host)
}

// DomainDNSTargets lists the ingress addresses (and the CNAME target) any custom domain may use.
func (m *Manager) DomainDNSTargets(ctx context.Context) ([]core.DomainDNSRecord, error) {
	if m.checker == nil {
		return nil, ErrDNSUnavailable
	}
	out, err := m.checker.Targets(ctx)
	if err != nil {
		return nil, err
	}
	if t := m.checker.cnameTarget(); t != "" {
		out = append([]core.DomainDNSRecord{{Type: "CNAME", Value: t}}, out...)
	}
	return out, nil
}
