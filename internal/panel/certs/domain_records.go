package certs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/store"
)

// Automatic DNS records for custom domains (ARCHITECTURE "Automatic DNS records for custom
// domains"). When one of the organization's own DNS providers manages a custom domain's zone,
// the records the DNS check expects are written through it. Only records Berth created
// (store.OwnedDNSRecord) are ever changed or deleted; a name that already has other records
// is left alone and reported. Platform providers shared into an organization are not used:
// their credentials belong to the platform's zones.

const (
	customDNSInterval = time.Minute
	// customDNSVerify: records in place are read back from the provider this often.
	customDNSVerify = 10 * time.Minute
	// customDNSHold: a refused domain (no permission, conflict) is retried this often; a
	// member's Retry runs it at once.
	customDNSHold = 10 * time.Minute
	// customDNSRetry: a failed call is retried after this.
	customDNSRetry = 2 * time.Minute
	// customDNSWrites bounds provider writes (creates and deletes) per pass.
	customDNSWrites = 25
	customDNSCall   = 10 * time.Second
	// customDNSPassTime: a pass starts no further domain after this, so a member's action,
	// which waits for the turn up to customDNSWait, does not time out behind a long pass.
	customDNSPassTime = 15 * time.Second
	customDNSWait     = 60 * time.Second
)

// errCustomDNSBudget: this pass may write no more; the rest follows on the next one.
var errCustomDNSBudget = errors.New("write budget of this pass used up")

// ErrCustomDNSBusy: another pass of the automatic records is running; try again shortly.
var ErrCustomDNSBusy = errors.New("automatic DNS records are being updated; try again")

// customDNSEnabled reports whether this manager writes custom domain records: it needs the
// DNS checker (the expected records) and a record client.
func (m *Manager) customDNSEnabled() bool {
	return m.checker != nil && m.customRecords != nil
}

// runCustomDNS runs passes until ctx ends: every customDNSInterval and on CustomDNSChanged.
func (m *Manager) runCustomDNS(ctx context.Context) {
	t := time.NewTicker(customDNSInterval)
	defer t.Stop()
	for {
		if err := m.SyncCustomDNS(ctx); err != nil && ctx.Err() == nil && !errors.Is(err, ErrCustomDNSBusy) {
			m.log.Warn("custom domain DNS records", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-m.customKick:
		}
	}
}

// customDNSChanged schedules a pass (a domain was added or removed, a provider saved).
func (m *Manager) customDNSChanged() {
	select {
	case m.customKick <- struct{}{}:
	default:
	}
}

// lockCustomDNS takes the one turn passes and member actions share, waiting at most until ctx
// ends.
func (m *Manager) lockCustomDNS(ctx context.Context) (func(), error) {
	select {
	case m.customSem <- struct{}{}:
		return func() { <-m.customSem }, nil
	case <-ctx.Done():
		return nil, ErrCustomDNSBusy
	}
}

// SyncCustomDNS runs one pass over every organization's custom domains.
func (m *Manager) SyncCustomDNS(ctx context.Context) error {
	if !m.customDNSEnabled() {
		return nil
	}
	unlock, err := m.lockCustomDNS(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	all, err := m.st.System().AllDomains(ctx)
	if err != nil {
		return err
	}
	byOrg := map[string][]core.Domain{}
	for _, d := range all {
		if customDNSDomain(d) {
			byOrg[d.OrgID] = append(byOrg[d.OrgID], d)
		}
	}
	orgs, err := m.st.System().HTTPSOrgs(ctx)
	if err != nil {
		return err
	}
	// Organizations with records but no custom domain left still need their cleanup.
	for o := range byOrg {
		if !slices.Contains(orgs, o) {
			orgs = append(orgs, o)
		}
	}
	sort.Strings(orgs)
	pass := &dnsPass{budget: customDNSWrites, until: time.Now().Add(customDNSPassTime), expected: m.passExpected(ctx)}
	changed := false
	for _, org := range orgs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c, err := m.syncOrgDNS(ctx, org, byOrg[org], pass)
		changed = changed || c
		if err != nil {
			m.log.Warn("custom domain DNS records", "org", org, "err", err)
		}
	}
	if changed && m.verifier != nil {
		m.verifier.wake()
	}
	return nil
}

// customDNSDomain: a tenant's own hostname (not generated, not on a platform certificate).
func customDNSDomain(d core.Domain) bool {
	return d.OrgID != "" && !d.Generated && needsDNS(d)
}

// dnsPass is what one pass shares across organizations: its write budget, the time after
// which it starts nothing new, and the expected records of a host.
type dnsPass struct {
	budget   int
	until    time.Time
	expected func(host string) ([]core.DomainDNSRecord, error)
}

// more reports whether the pass may start another domain or deletion.
func (p *dnsPass) more() bool { return p.budget > 0 && time.Now().Before(p.until) }

// passExpected lists the ingress addresses once and returns the expected records of a host
// over that listing (node addresses that are names are resolved through public resolvers).
func (m *Manager) passExpected(ctx context.Context) func(host string) ([]core.DomainDNSRecord, error) {
	targets, err := m.checker.Targets(ctx)
	return func(host string) ([]core.DomainDNSRecord, error) {
		if err != nil {
			return nil, err
		}
		out, _ := m.checker.expectedFrom(host, targets)
		return out, nil
	}
}

// syncOrgDNS reconciles one organization. changed reports provider writes.
func (m *Manager) syncOrgDNS(ctx context.Context, org string, domains []core.Domain, pass *dnsPass) (changed bool, err error) {
	os := m.st.Org(org)
	owned, err := os.OwnedDNSRecords(ctx)
	if err != nil {
		return false, err
	}
	if len(domains) == 0 && len(owned) == 0 {
		return false, nil
	}
	cfg, err := m.httpsConfig(ctx, org)
	if errors.Is(err, core.ErrNotFound) {
		cfg = &store.HTTPSConfig{OrgID: org}
	} else if err != nil {
		return false, err
	}
	keep, gone := map[ownedKey]bool{}, map[ownedKey]bool{}
	for _, d := range domains {
		if !pass.more() {
			// Out of writes or time: what is not looked at this pass keeps its records.
			for _, r := range owned {
				if r.Hostname == d.Hostname {
					keep[keyOf(r)] = true
				}
			}
			continue
		}
		res := m.reconcileDomain(ctx, os, cfg, d, owned, false, pass)
		changed = changed || res.wrote
		for k := range res.keep {
			keep[k] = true
		}
		for k := range res.gone {
			gone[k] = true
		}
	}
	for _, r := range owned {
		if keep[keyOf(r)] || gone[keyOf(r)] || !pass.more() {
			continue
		}
		if m.releaseRecord(ctx, os, cfg, r, &pass.budget) == released {
			changed = true
		}
	}
	return changed, nil
}

type ownedKey struct{ provider, record string }

func keyOf(r store.OwnedDNSRecord) ownedKey { return ownedKey{r.ProviderID, r.RecordID} }

// domainPass is what one domain's reconcile did.
type domainPass struct {
	state *core.DomainDNSAuto
	keep  map[ownedKey]bool // owned records to leave in place
	gone  map[ownedKey]bool // owned records this pass already deleted or forgot
	wrote bool
}

// reconcileDomain brings one domain's records to what the DNS check expects and stores the
// outcome. force skips the hold times (a member's Retry).
func (m *Manager) reconcileDomain(ctx context.Context, os store.OrgStore, cfg *store.HTTPSConfig, d core.Domain, owned []store.OwnedDNSRecord, force bool, pass *dnsPass) domainPass {
	budget := &pass.budget
	host := strings.ToLower(d.Hostname)
	now := m.cfg.Now()
	prev := d.DNSAuto
	res := domainPass{keep: map[ownedKey]bool{}, gone: map[ownedKey]bool{}}
	var mine []store.OwnedDNSRecord
	for _, r := range owned {
		if r.Hostname == host {
			mine = append(mine, r)
		}
	}
	keepMine := func(providerID string) {
		for _, r := range mine {
			if r.ProviderID == providerID {
				res.keep[keyOf(r)] = true
			}
		}
	}
	finish := func(st *core.DomainDNSAuto) domainPass {
		if prev != nil {
			st.Off = prev.Off
		}
		// A refused or failed attempt is stored every time: its time starts the hold.
		retried := st.Status == core.DNSAutoNoPermission || st.Status == core.DNSAutoConflict || st.Status == core.DNSAutoFailed
		if prev == nil || retried || !sameDNSAuto(prev, st) {
			st.UpdatedAt = now
			if err := os.UpdateDomainDNSAuto(ctx, d.ID, st); err != nil && !errors.Is(err, core.ErrNotFound) && ctx.Err() == nil {
				m.log.Warn("store automatic DNS state", "domain", d.ID, "err", err)
			}
		} else {
			st.UpdatedAt = prev.UpdatedAt
		}
		res.state = st
		return res
	}

	if prev != nil && prev.Off {
		return finish(&core.DomainDNSAuto{Status: core.DNSAutoOff})
	}
	p, zone, status := ownProviderFor(cfg, host)
	if p == nil {
		return finish(&core.DomainDNSAuto{Status: status})
	}
	base := core.DomainDNSAuto{ProviderID: p.ID, ProviderName: p.Name, ProviderKind: p.Kind, Zone: zone}
	expected, err := pass.expected(host)
	desired := desiredRecords(expected)
	// Hold times: nothing changed that a provider call would find out.
	if !force && prev != nil && prev.ProviderID == p.ID {
		age := now.Sub(prev.UpdatedAt)
		switch prev.Status {
		case core.DNSAutoCreated:
			if len(desired) > 0 && sameRecordSet(prev.Records, desired) && now.Sub(prev.VerifiedAt) < customDNSVerify {
				keepMine(p.ID)
				res.state = prev
				return res
			}
		case core.DNSAutoExisting:
			if now.Sub(prev.VerifiedAt) < customDNSVerify {
				keepMine(p.ID)
				res.state = prev
				return res
			}
		case core.DNSAutoNoPermission, core.DNSAutoConflict:
			if age < customDNSHold {
				keepMine(p.ID)
				res.state = prev
				return res
			}
		case core.DNSAutoFailed:
			if age < customDNSRetry {
				keepMine(p.ID)
				res.state = prev
				return res
			}
		}
	}
	if err != nil || len(desired) == 0 {
		keepMine(p.ID)
		st := base
		st.Status, st.Message = core.DNSAutoFailed, "There is no ingress address to point the domain at yet."
		return finish(&st)
	}

	callCtx, cancel := context.WithTimeout(ctx, customDNSCall)
	defer cancel()
	fail := func(err error) domainPass {
		keepMine(p.ID)
		st := base
		var denied ErrDNSDenied
		if errors.As(err, &denied) {
			st.Status, st.Reason = core.DNSAutoNoPermission, "edit"
			st.Message = "The provider's credentials may not change records in " + zone + "."
			if denied.Zone {
				st.Reason = "zone"
				st.Message = "The provider's credentials cannot access " + zone + "."
			}
		} else {
			st.Status, st.Message = core.DNSAutoFailed, "Could not write the DNS records through "+p.Name+"; retried automatically."
			if callCtx.Err() != nil && ctx.Err() == nil {
				st.Message = "The DNS provider did not answer in time; retried automatically."
			}
			m.log.Warn("automatic DNS records", "domain", d.ID, "provider", p.ID, "err", err)
		}
		return finish(&st)
	}
	creds, err := m.providerCredentials(callCtx, cfg.OrgID, p.ID)
	if err != nil {
		return fail(err)
	}
	api, err := m.customRecords(creds)
	if err != nil {
		return fail(err)
	}
	present, err := api.recordsAt(callCtx, zone, host)
	if err != nil {
		return fail(err)
	}
	ours := map[string]store.OwnedDNSRecord{}
	for _, r := range mine {
		if r.ProviderID == p.ID {
			ours[r.RecordID] = r
		}
	}
	var live, foreign []typedRecord
	for _, r := range present {
		if _, ok := ours[r.id]; ok {
			live = append(live, r)
		} else {
			foreign = append(foreign, r)
		}
	}
	// Records of ours someone deleted by hand: forget them.
	for id, r := range ours {
		if !slices.ContainsFunc(present, func(x typedRecord) bool { return x.id == id }) {
			res.gone[keyOf(r)] = true
			if err := os.DeleteOwnedDNSRecord(ctx, r.ProviderID, r.RecordID); err != nil {
				m.log.Warn("forget a deleted DNS record", "domain", d.ID, "err", err)
			}
		}
	}
	if len(foreign) > 0 {
		for _, r := range live {
			res.keep[ownedKey{p.ID, r.id}] = true
		}
		st := base
		st.VerifiedAt = now
		// Records someone else made that the DNS check accepts (any expected form: the
		// CNAME or any ingress address) are fine as they are.
		if len(live) == 0 && withinRecords(asDNSRecords(foreign), expected) {
			st.Status, st.Records = core.DNSAutoExisting, asDNSRecords(foreign)
			return finish(&st)
		}
		st.Status, st.Conflicts = core.DNSAutoConflict, asDNSRecords(foreign)
		st.Message = "Other records already exist at this name; Berth does not overwrite them."
		return finish(&st)
	}

	// Add before removing, so the name never resolves to nothing while it changes; a switch
	// between CNAME and addresses removes first (a CNAME cannot share its name).
	var create []core.DomainDNSRecord
	for _, w := range desired {
		if !slices.ContainsFunc(live, func(r typedRecord) bool { return sameRecord(r.typ, r.value, w) }) {
			create = append(create, w)
		}
	}
	var stale []typedRecord
	for _, r := range live {
		if slices.ContainsFunc(desired, func(w core.DomainDNSRecord) bool { return sameRecord(r.typ, r.value, w) }) {
			res.keep[ownedKey{p.ID, r.id}] = true
		} else {
			stale = append(stale, r)
		}
	}
	cnameSwitch := slices.ContainsFunc(desired, func(w core.DomainDNSRecord) bool { return w.Type == "CNAME" }) !=
		slices.ContainsFunc(live, func(r typedRecord) bool { return r.typ == "CNAME" })
	created, deleted := 0, 0
	remove := func() error {
		for _, r := range stale {
			if *budget <= 0 {
				res.keep[ownedKey{p.ID, r.id}] = true
				continue
			}
			*budget--
			if err := api.deleteRecord(callCtx, zone, r.id); err != nil {
				res.keep[ownedKey{p.ID, r.id}] = true
				return err
			}
			deleted++
			res.gone[ownedKey{p.ID, r.id}] = true
			if err := os.DeleteOwnedDNSRecord(ctx, p.ID, r.id); err != nil {
				m.log.Warn("forget a DNS record", "domain", d.ID, "err", err)
			}
		}
		return nil
	}
	add := func() error {
		for _, w := range create {
			if *budget <= 0 {
				return errCustomDNSBudget
			}
			*budget--
			id, err := api.createRecord(callCtx, zone, host, w.Type, w.Value)
			if err != nil {
				return err
			}
			created++
			rec := &store.OwnedDNSRecord{Hostname: host, ProviderID: p.ID, Zone: zone, Type: w.Type, Value: w.Value, RecordID: id, CreatedAt: now}
			if err := os.AddOwnedDNSRecord(ctx, rec); err != nil {
				// The record exists but is not remembered: say so loudly, it is not cleaned up.
				m.log.Error("remember a created DNS record", "domain", d.ID, "provider", p.ID, "err", err)
			}
			res.keep[ownedKey{p.ID, id}] = true
		}
		return nil
	}
	steps := []func() error{add, remove}
	if cnameSwitch {
		steps = []func() error{remove, add}
	}
	var stepErr error
	for _, step := range steps {
		if stepErr = step(); stepErr != nil {
			break
		}
	}
	if created+deleted > 0 {
		res.wrote = true
		m.recordDNSEvent(ctx, os, d, p.ID, created, deleted)
	}
	if stepErr != nil {
		if errors.Is(stepErr, errCustomDNSBudget) {
			st := base
			st.Status = core.DNSAutoPending
			return finish(&st)
		}
		return fail(stepErr)
	}
	st := base
	st.Status, st.Records, st.VerifiedAt = core.DNSAutoCreated, desired, now
	return finish(&st)
}

// releaseOutcome is what releaseRecord did with one record.
type releaseOutcome int

const (
	released releaseOutcome = iota // deleted from the provider, row forgotten
	retained                       // a transient failure: the row stays, retried next pass
	left                           // cannot be deleted: the row is forgotten, the record stays in DNS
)

// releaseRecord deletes one record Berth created whose domain no longer wants it (the domain
// was deleted, turned off, or moved to another provider). A provider that is gone, whose
// credentials no longer open, or that refuses the delete cannot delete it: the row is
// forgotten and the record stays in DNS (logged once), rather than being retried forever.
func (m *Manager) releaseRecord(ctx context.Context, os store.OrgStore, cfg *store.HTTPSConfig, r store.OwnedDNSRecord, budget *int) releaseOutcome {
	forget := func() {
		if err := os.DeleteOwnedDNSRecord(ctx, r.ProviderID, r.RecordID); err != nil {
			m.log.Warn("forget a DNS record", "hostname", r.Hostname, "err", err)
		}
	}
	leave := func(why string) releaseOutcome {
		m.log.Warn("a DNS record Berth created stays in DNS: "+why, "hostname", r.Hostname, "type", r.Type, "provider", r.ProviderID)
		forget()
		return left
	}
	if !slices.ContainsFunc(cfg.Providers, func(p store.DNSProvider) bool { return p.ID == r.ProviderID }) {
		return leave("its provider was deleted")
	}
	callCtx, cancel := context.WithTimeout(ctx, customDNSCall)
	defer cancel()
	creds, err := m.providerCredentials(callCtx, cfg.OrgID, r.ProviderID)
	if err != nil {
		if ctx.Err() != nil {
			return retained
		}
		return leave("the provider's credentials cannot be opened")
	}
	api, err := m.customRecords(creds)
	if err != nil {
		return leave("the provider has no record API")
	}
	*budget--
	if err := api.deleteRecord(callCtx, r.Zone, r.RecordID); err != nil {
		var denied ErrDNSDenied
		if errors.As(err, &denied) {
			return leave("the provider refused to delete it")
		}
		m.log.Warn("delete a DNS record", "hostname", r.Hostname, "err", err)
		return retained
	}
	forget()
	if err := audit.Record(ctx, os, "", "domain.dns_records", "", map[string]any{"hostname": r.Hostname, "provider_id": r.ProviderID, "deleted": 1}); err != nil && ctx.Err() == nil {
		m.log.Warn("audit DNS record delete", "err", err)
	}
	return released
}

// SetDomainDNSAuto turns automatic records on or off for one custom domain and runs it at
// once (on: a member's Retry; off: Berth's records at the name are deleted). d must have been
// loaded through the organization's store. ErrCustomDNSBusy when a pass does not end in time.
func (m *Manager) SetDomainDNSAuto(ctx context.Context, d core.Domain, enabled bool) (*core.DomainDNSAuto, error) {
	if !m.customDNSEnabled() {
		return nil, ErrDNSUnavailable
	}
	if !customDNSDomain(d) {
		return nil, ErrDNSNotApplicable
	}
	waitCtx, cancel := context.WithTimeout(ctx, customDNSWait)
	unlock, err := m.lockCustomDNS(waitCtx)
	cancel()
	if err != nil {
		return nil, err
	}
	defer unlock()
	os := m.st.Org(d.OrgID)
	// Reread under the turn: a pass may just have written the state.
	if fresh, err := m.domainByID(ctx, os, d); err == nil {
		d = fresh
	} else {
		return nil, err
	}
	cfg, err := m.httpsConfig(ctx, d.OrgID)
	if errors.Is(err, core.ErrNotFound) {
		cfg = &store.HTTPSConfig{OrgID: d.OrgID}
	} else if err != nil {
		return nil, err
	}
	owned, err := os.OwnedDNSRecords(ctx)
	if err != nil {
		return nil, err
	}
	host := strings.ToLower(d.Hostname)
	pass := &dnsPass{budget: customDNSWrites, until: time.Now().Add(customDNSWait), expected: m.passExpected(ctx)}
	if !enabled {
		st := &core.DomainDNSAuto{Off: true, Status: core.DNSAutoOff, UpdatedAt: m.cfg.Now()}
		stays, retry := 0, 0
		for _, r := range owned {
			if r.Hostname != host {
				continue
			}
			switch m.releaseRecord(ctx, os, cfg, r, &pass.budget) {
			case left:
				stays++
			case retained:
				retry++ // the next pass deletes it: the domain no longer keeps it
			}
		}
		switch {
		case stays > 0:
			st.Message = fmt.Sprintf("%d DNS record(s) Berth added could not be deleted; remove them at the DNS provider.", stays)
		case retry > 0:
			st.Message = "The DNS records Berth added are deleted shortly."
		}
		if err := os.UpdateDomainDNSAuto(ctx, d.ID, st); err != nil {
			return nil, err
		}
		return st, nil
	}
	if d.DNSAuto != nil {
		on := *d.DNSAuto
		on.Off = false
		d.DNSAuto = &on
	}
	res := m.reconcileDomain(ctx, os, cfg, d, owned, true, pass)
	// Records of another provider this domain no longer uses (it was moved) go now too.
	for _, r := range owned {
		if r.Hostname == host && !res.keep[keyOf(r)] && !res.gone[keyOf(r)] && (res.state == nil || r.ProviderID != res.state.ProviderID) && pass.budget > 0 {
			m.releaseRecord(ctx, os, cfg, r, &pass.budget)
		}
	}
	if m.verifier != nil {
		m.verifier.wake()
	}
	return res.state, nil
}

// domainByID rereads d from its organization's store.
func (m *Manager) domainByID(ctx context.Context, os store.OrgStore, d core.Domain) (core.Domain, error) {
	ds, err := os.Domains(ctx, d.ServiceID, "")
	if err != nil {
		return d, err
	}
	for _, x := range ds {
		if x.ID == d.ID {
			return x, nil
		}
	}
	return d, core.ErrNotFound
}

func (m *Manager) recordDNSEvent(ctx context.Context, os store.OrgStore, d core.Domain, providerID string, created, deleted int) {
	meta := map[string]any{"hostname": d.Hostname, "provider_id": providerID, "created": created, "deleted": deleted}
	if err := audit.Record(ctx, os, "", "domain.dns_records", "domain:"+d.ID, meta); err != nil && ctx.Err() == nil {
		m.log.Warn("audit DNS records", "domain", d.ID, "err", err)
	}
}

// ownProviderFor picks the organization's own provider managing host by longest zone. A nil
// provider comes with the status to report (no_provider or ambiguous).
func ownProviderFor(cfg *store.HTTPSConfig, host string) (*store.DNSProvider, string, string) {
	refs := make([]providerRef, 0, len(cfg.Providers))
	for _, p := range cfg.Providers {
		refs = append(refs, providerRef{id: p.ID, zones: p.Zones})
	}
	id, err := matchProvider(host, refs)
	if err != nil {
		var amb ErrAmbiguousProvider
		if errors.As(err, &amb) {
			return nil, "", core.DNSAutoAmbiguous
		}
		return nil, "", core.DNSAutoNoProvider
	}
	for i := range cfg.Providers {
		if cfg.Providers[i].ID == id {
			zone, err := bestZone(host, cfg.Providers[i].Zones)
			if err != nil {
				return nil, "", core.DNSAutoNoProvider
			}
			return &cfg.Providers[i], zone, ""
		}
	}
	return nil, "", core.DNSAutoNoProvider
}

// desiredRecords is what Berth writes from the DNS check's expected records: the CNAME alone
// when there is one (a subdomain with a CNAME target), else every A and AAAA target.
func desiredRecords(expected []core.DomainDNSRecord) []core.DomainDNSRecord {
	out := []core.DomainDNSRecord{}
	for _, r := range expected {
		if r.Type == "CNAME" {
			return []core.DomainDNSRecord{{Type: "CNAME", Value: normRecordValue("CNAME", r.Value)}}
		}
	}
	for _, r := range expected {
		if r.Type == "A" || r.Type == "AAAA" {
			out = append(out, core.DomainDNSRecord{Type: r.Type, Value: normRecordValue(r.Type, r.Value)})
		}
	}
	return out
}

func normRecordValue(typ, v string) string {
	v = strings.TrimSpace(v)
	if typ == "CNAME" {
		return strings.ToLower(strings.TrimSuffix(v, "."))
	}
	return v
}

func sameRecord(typ, value string, w core.DomainDNSRecord) bool {
	return typ == w.Type && normRecordValue(typ, value) == normRecordValue(w.Type, w.Value)
}

func asDNSRecords(rs []typedRecord) []core.DomainDNSRecord {
	out := make([]core.DomainDNSRecord, 0, len(rs))
	for _, r := range rs {
		out = append(out, core.DomainDNSRecord{Type: r.typ, Value: normRecordValue(r.typ, r.value)})
	}
	return out
}

// withinRecords reports whether every record of have is one of accepted (by type and value).
func withinRecords(have, accepted []core.DomainDNSRecord) bool {
	for _, h := range have {
		if !slices.ContainsFunc(accepted, func(a core.DomainDNSRecord) bool { return sameRecord(h.Type, h.Value, a) }) {
			return false
		}
	}
	return len(have) > 0
}

// sameRecordSet compares records by type and value, ignoring order and duplicates.
func sameRecordSet(a, b []core.DomainDNSRecord) bool {
	set := func(rs []core.DomainDNSRecord) map[string]bool {
		out := map[string]bool{}
		for _, r := range rs {
			out[r.Type+" "+normRecordValue(r.Type, r.Value)] = true
		}
		return out
	}
	x, y := set(a), set(b)
	if len(x) != len(y) {
		return false
	}
	for k := range x {
		if !y[k] {
			return false
		}
	}
	return true
}

// sameDNSAuto reports states that need no write (times aside, except a newer verification).
func sameDNSAuto(a, b *core.DomainDNSAuto) bool {
	return a.Off == b.Off && a.Status == b.Status && a.Reason == b.Reason && a.ProviderID == b.ProviderID &&
		a.ProviderName == b.ProviderName && a.ProviderKind == b.ProviderKind && a.Zone == b.Zone && a.Message == b.Message &&
		sameRecordSet(a.Records, b.Records) && sameRecordSet(a.Conflicts, b.Conflicts) && !b.VerifiedAt.After(a.VerifiedAt)
}
