package ingress

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/errorpage"
	"github.com/evumi/berth/internal/panel/dnscheck"
	"github.com/evumi/berth/internal/panel/ids"
)

// Record is one DNS record the operator may add for this node. State is the DNS check result
// (CheckDNS), Backend the backend verification: core.IngressServed, IngressPartial,
// IngressUnserved or IngressUnchecked. A wildcard's Backend is derived from the hostnames it
// covers (Blocking names the ones that keep it out of the switchable list); panel and
// bucket hostnames are served by the relay and the panel, so they are always "served".
type Record struct {
	Host              string                `json:"host"`
	Kind              string                `json:"kind"`
	Type              string                `json:"type"`
	Value             string                `json:"value"`
	State             string                `json:"state"`
	Addresses         []string              `json:"addresses"`
	CheckCommand      string                `json:"check_command"`
	CloudflareCommand string                `json:"cloudflare_command"`
	Backend           string                `json:"backend"`
	CheckedAt         *time.Time            `json:"checked_at,omitempty"`
	Instances         []core.IngressBackend `json:"instances"`
	Blocking          []string              `json:"blocking,omitempty"`
	// Placement is how this node relates to where the hostname's service runs
	// (dnscheck.Relation): "local" (on this node), "region" (in its region), "remote" (only
	// elsewhere: pointing the hostname here works over the mesh and crosses regions on every
	// request), "" for hostnames without a service or one that is not running. RunsOn names
	// the nodes it runs on, with their region.
	Placement string   `json:"placement"`
	RunsOn    []string `json:"runs_on"`
}

// Summary counts the hostnames of a ready ingress: Switchable (served, or partial with a
// warning) and Blocked (unserved or unchecked).
type Summary struct {
	Switchable int `json:"switchable"`
	Blocked    int `json:"blocked"`
}

// DNS states of a Record beside dnscheck's (which compare answers that were received).
const (
	// DNSUnchecked: no lookup ran for the record (no check yet, or the check ran out of time
	// before reaching it).
	DNSUnchecked = "unchecked"
	// DNSLookupFailed: the lookup failed (timeout, SERVFAIL, refused), which says nothing about
	// what the hostname points to. A name that does not exist is dnscheck.StateMissing.
	DNSLookupFailed = "lookup_failed"
)

// Overall DNS states (DNSSummary.State), from every record of the view.
const (
	// DNSOverallUnchecked: no record has been looked up.
	DNSOverallUnchecked = "unchecked"
	// DNSOverallIncomplete: some lookups failed or did not run, so there is no conclusion.
	DNSOverallIncomplete = "incomplete"
	// DNSOverallMismatch: every lookup answered, and some hostnames have no record or point
	// elsewhere.
	DNSOverallMismatch = "mismatch"
	// DNSOverallProxied: every hostname points to this node or to a recognized proxy, whose
	// origin a lookup cannot see.
	DNSOverallProxied = "proxied"
	// DNSOverallPointing: every hostname points to this node.
	DNSOverallPointing = "pointing"
)

// DNSSummary is the DNS check over every record of the view (Records and Blocked). The counts
// add up to Total; State is derived from them, never from a subset.
type DNSSummary struct {
	State        string `json:"state"`
	Total        int    `json:"total"`
	PointsToNode int    `json:"points_to_node"`
	Proxy        int    `json:"proxy"`
	OtherTarget  int    `json:"other_target"`
	Missing      int    `json:"missing"`
	LookupFailed int    `json:"lookup_failed"`
	Unchecked    int    `json:"unchecked"`
}

func summarizeDNS(lists ...[]Record) DNSSummary {
	var s DNSSummary
	for _, records := range lists {
		for _, r := range records {
			s.Total++
			switch r.State {
			case dnscheck.StatePointsToNode:
				s.PointsToNode++
			case dnscheck.StateProxy:
				s.Proxy++
			case dnscheck.StateOtherTarget:
				s.OtherTarget++
			case dnscheck.StateMissing:
				s.Missing++
			case DNSLookupFailed:
				s.LookupFailed++
			default:
				s.Unchecked++
			}
		}
	}
	switch {
	case s.Unchecked == s.Total:
		s.State = DNSOverallUnchecked
	case s.Unchecked > 0 || s.LookupFailed > 0:
		s.State = DNSOverallIncomplete
	case s.Missing > 0 || s.OtherTarget > 0:
		s.State = DNSOverallMismatch
	case s.Proxy > 0:
		s.State = DNSOverallProxied
	default:
		s.State = DNSOverallPointing
	}
	return s
}

// View is GET /nodes/{node}/ingress. Records are the hostnames that can be switched to this
// node now; Blocked the ones that cannot yet, with the instance results that say why. DNS is
// the DNS check over both lists: "unchecked" until CheckDNS ran.
type View struct {
	Node      core.Node  `json:"node"`
	Supported bool       `json:"supported"`
	Records   []Record   `json:"records"`
	Blocked   []Record   `json:"blocked"`
	Summary   Summary    `json:"summary"`
	DNS       DNSSummary `json:"dns"`
}
type Resolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

func targetIP(n core.Node) (netip.Addr, error) {
	host := n.PublicAddress
	if _, err := netip.ParseAddr(host); host == "" || (err != nil && validHost(host)) {
		host = n.PublicIP
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || (netguard.Policy{}).Check(ip) != nil {
		return netip.Addr{}, fmt.Errorf("this node needs a detected or explicitly configured public IPv4 or IPv6 address: %w", core.ErrInvalid)
	}
	return ip.Unmap(), nil
}
func validHost(host string) bool {
	if len(host) > 253 || !strings.Contains(host, ".") {
		return false
	}
	// An IP literal (e.g. a bare public address) is syntactically a dotted label list too, but
	// it is not a DNS name: it never gets a certificate from the panel's ACME hostnames, so
	// probing it as if it were one would open the public listener before TLS verification
	// could ever fail.
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	for _, part := range strings.Split(host, ".") {
		if len(part) == 0 || len(part) > 63 || part[0] == '-' || part[len(part)-1] == '-' {
			return false
		}
		for _, c := range part {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// wildcardProbeName turns a wildcard host ("*.example.com") into a random, concrete name to
// resolve instead. ids.New("") has a leading "_" (an empty prefix); strip it so the label stays
// a plain, valid DNS label instead of one that happens to start with an underscore.
func wildcardProbeName(host string) string {
	return "berth-check-" + strings.TrimPrefix(ids.New(""), "_") + host[1:]
}

// lookupName returns the exact host View already picked for a record's displayed
// CheckCommand (the single-quoted dig argument), falling back to the record's own host if that
// cannot be found. wildcardProbeName draws a fresh random name every time it runs, so
// CheckDNS's actual query must reuse the name already baked into CheckCommand rather than draw
// a second, different one: otherwise an operator running the exact command shown would be
// checking a different name than the automated check just did.
func lookupName(checkCommand, fallback string) string {
	if _, rest, ok := strings.Cut(checkCommand, "'"); ok {
		if name, _, ok := strings.Cut(rest, "'"); ok {
			return name
		}
	}
	return fallback
}

func (m *Manager) View(ctx context.Context, id string) (*View, error) {
	n, err := m.c.Store.System().Node(ctx, id)
	if err != nil {
		return nil, err
	}
	v := &View{Node: *n, Supported: m.c.Agents.Capabilities(id).IngressUpgrade, Records: []Record{}, Blocked: []Record{}, DNS: DNSSummary{State: DNSOverallUnchecked}}
	// DNS changes become actionable only after preparation and public verification.
	if !n.Ingress || n.IngressPhase != "ready" {
		return v, nil
	}
	ip, err := targetIP(*n)
	if err != nil {
		return nil, err
	}
	entries, err := m.hostnames(ctx)
	if err != nil {
		return nil, err
	}
	results := map[string]core.IngressHostname{}
	for _, h := range n.IngressBackends {
		results[h.Host] = h
	}
	typ := "A"
	if ip.Is6() {
		typ = "AAAA"
	}
	records := make([]Record, 0, len(entries))
	byHost := map[string]int{}
	// Where each service runs, against this node: a service deployed to one region is served
	// across regions when its hostname points to an ingress elsewhere.
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	self := dnscheck.Ingress{NodeID: n.ID, Name: n.Name, Region: n.Region}
	// This node among the ingress nodes: "remote" is said only when another is nearer.
	ingresses := append(dnscheck.Ingresses(nodes), self)
	nodeLabel := map[string]string{}
	for _, x := range nodes {
		nodeLabel[x.ID] = x.Name
		if x.Region != "" {
			nodeLabel[x.ID] += " (" + x.Region + ")"
		}
	}
	placements := map[string]dnscheck.Placement{}
	placementOf := func(e hostEntry) (dnscheck.Placement, error) {
		key := e.orgID + "|" + e.serviceID + "|" + e.envID
		if p, ok := placements[key]; ok {
			return p, nil
		}
		instances, err := m.c.Store.Org(e.orgID).ServiceInstances(ctx, e.serviceID, e.envID)
		if err != nil {
			return dnscheck.Placement{}, err
		}
		placements[key] = dnscheck.PlacementOf(instances, nodes)
		return placements[key], nil
	}
	for _, e := range entries {
		lookup := e.host
		if strings.HasPrefix(e.host, "*.") {
			lookup = wildcardProbeName(e.host)
		}
		record := Record{Host: e.host, Kind: e.kind, Type: typ, Value: ip.String(), State: DNSUnchecked, Addresses: []string{}, Backend: core.IngressServed, Instances: []core.IngressBackend{}, RunsOn: []string{}}
		if e.kind == "service" && !e.bucket && e.serviceID != "" {
			where, err := placementOf(e)
			if err != nil {
				return nil, err
			}
			record.Placement = dnscheck.Advice(self, ingresses, where)
			for _, id := range where.Nodes {
				record.RunsOn = append(record.RunsOn, nodeLabel[id])
			}
		}
		record.CheckCommand = "dig +short '" + lookup + "' A\ndig +short '" + lookup + "' AAAA"
		payload, _ := json.Marshal(map[string]any{"type": typ, "name": e.host, "content": ip.String(), "ttl": 1, "proxied": false})
		// Literal, validated host/IP only; credentials are supplied by the operator's shell.
		record.CloudflareCommand = "curl --fail-with-body -X POST \"https://api.cloudflare.com/client/v4/zones/$CF_ZONE_ID/dns_records\" \\\n  -H \"Authorization: Bearer $CF_API_TOKEN\" -H 'Content-Type: application/json' \\\n  --data '" + string(payload) + "'"
		if e.kind == "service" && !e.bucket {
			if r, ok := results[e.host]; ok {
				at := r.CheckedAt
				record.Backend, record.CheckedAt = r.State, &at
				if r.Instances != nil {
					record.Instances = r.Instances
				}
			} else {
				record.Backend = core.IngressUnchecked
			}
		}
		byHost[e.host] = len(records)
		records = append(records, record)
	}
	// A wildcard is offered only when every hostname it covers can be switched; otherwise the
	// members that block it are named. The members are the direct children (one more label),
	// the same grouping the console shows.
	for i := range records {
		r := &records[i]
		if !strings.HasPrefix(r.Host, "*.") {
			continue
		}
		suffix := r.Host[1:]
		partial := false
		for j := range records {
			c := &records[j]
			if strings.HasPrefix(c.Host, "*.") || !strings.HasSuffix(c.Host, suffix) || strings.Contains(strings.TrimSuffix(c.Host, suffix), ".") {
				continue
			}
			switch c.Backend {
			case core.IngressServed:
			case core.IngressPartial:
				partial = true
			default:
				r.Blocking = append(r.Blocking, c.Host)
			}
		}
		switch {
		case len(r.Blocking) > 0:
			r.Backend = core.IngressUnserved
		case partial:
			r.Backend = core.IngressPartial
		default:
			r.Backend = core.IngressServed
		}
	}
	for _, r := range records {
		if r.Backend == core.IngressServed || r.Backend == core.IngressPartial {
			v.Records = append(v.Records, r)
		} else {
			v.Blocked = append(v.Blocked, r)
		}
	}
	v.Summary = Summary{Switchable: len(v.Records), Blocked: len(v.Blocked)}
	v.DNS = summarizeDNS(v.Records, v.Blocked)
	return v, nil
}

func (m *Manager) CheckDNS(ctx context.Context, id string, resolver Resolver) (*View, error) {
	select {
	case m.dnsCheck <- struct{}{}:
		defer func() { <-m.dnsCheck }()
	default:
		return nil, core.ErrConflict
	}
	v, err := m.View(ctx, id)
	if err != nil {
		return nil, err
	}
	if !v.Node.Ingress || v.Node.IngressPhase != "ready" {
		return nil, core.ErrConflict
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	all := make([]*Record, 0, len(v.Records)+len(v.Blocked))
	for i := range v.Records {
		all = append(all, &v.Records[i])
	}
	for i := range v.Blocked {
		all = append(all, &v.Blocked[i])
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for i := range jobs {
				r := all[i]
				// Out of time before this record: it stays unchecked, not "missing".
				if ctx.Err() != nil {
					continue
				}
				host := lookupName(r.CheckCommand, r.Host)
				ips, e := resolver.LookupNetIP(ctx, "ip", host)
				var dnsErr *net.DNSError
				switch {
				case e == nil:
					r.State, r.Addresses = dnscheck.Classify(ips, r.Value, m.c.WAF.CloudflareAddress)
				case errors.As(e, &dnsErr) && dnsErr.IsNotFound:
					// The resolver answered: the name has no address record.
					r.State = dnscheck.StateMissing
				default:
					r.State = DNSLookupFailed
				}
			}
		})
	}
	for i := range all {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	v.DNS = summarizeDNS(v.Records, v.Blocked)
	return v, nil
}

func (m *Manager) probe(ctx context.Context, n core.Node) error {
	ip, err := targetIP(n)
	if err != nil {
		return err
	}
	host := m.c.ProbeHost()
	if !validHost(host) {
		return errors.New("a valid panel HTTPS hostname is required")
	}
	tr := &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}, DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ip.String(), "443"))
	}}
	defer tr.CloseIdleConnections()
	cli := &http.Client{Transport: tr, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return verifyIngress(ctx, cli, host, n.ID)
}

// verifyIngress does the actual public-verification HTTP calls against an already-configured
// client (dial target, TLS and SNI are the caller's job: Manager.probe dials the candidate IP
// directly; a test can point a plain client at an httptest server instead). The catch-all page
// must name this node, and the panel relay health endpoint must answer 200.
func verifyIngress(ctx context.Context, cli *http.Client, host, nodeID string) error {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
	// The catch-all returns a platform error page with this ingress's identity. TLS
	// still verifies the real panel hostname; business apps and WAF need not allow probes.
	req.Host = "ingress-check.invalid"
	res, err := cli.Do(req)
	if err != nil {
		return errors.New("public HTTPS probe failed; check port 443, the node address and panel certificate, then retry")
	}
	defer res.Body.Close()
	if !strings.HasPrefix(res.Header.Get("X-Berth-Id"), errorpage.NodeTag(nodeID)+"::") {
		return fmt.Errorf("public HTTPS reached an unexpected route or node (HTTP %d); check the node's public IP and Traefik routes", res.StatusCode)
	}
	if res.StatusCode != http.StatusNotFound {
		return fmt.Errorf("public HTTPS reached this node, but its panel relay returned HTTP %d; check that panel HTTP listens on the control node's mesh IP and is reachable from this node", res.StatusCode)
	}
	req, _ = http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/api/v1/healthz", nil)
	health, err := cli.Do(req)
	if err != nil {
		return errors.New("new ingress cannot reach the panel health endpoint")
	}
	health.Body.Close()
	if health.StatusCode != http.StatusOK {
		return errors.New("panel relay health check failed on the new ingress")
	}
	return nil
}
