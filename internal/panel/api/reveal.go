package api

// Revealing a database's credentials: the one narrow exception to write-only variables
// (AGENTS.md rule 3, ARCHITECTURE §5 and §14). Members and owners only, database services only,
// decrypted inside internal/panel/secrets, rate limited per user, audited without the values.

import (
	"context"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/store"
)

// CredentialRevealer decrypts a database service's own credential variables
// (*secrets.Box.RevealDatabaseCredentials). Nothing else in the API decrypts.
type CredentialRevealer interface {
	RevealDatabaseCredentials(ctx context.Context, os store.OrgStore, envID, serviceID string) (map[string]string, error)
}

// Reveal rate limit: per user, across services. The page keeps revealed values while it is
// open, so a person needs one call per database and environment they look at.
const (
	revealLimit   = 20
	revealWindow  = 5 * time.Minute
	revealMaxKeys = 10000
)

type revealLimiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
	// limit, window, and maxKeys override revealLimit, revealWindow, and revealMaxKeys when set.
	limit     int
	window    time.Duration
	maxKeys   int
	lastSweep time.Time
}

func (l *revealLimiter) params() (limit int, window time.Duration, maxKeys int) {
	limit, window, maxKeys = revealLimit, revealWindow, revealMaxKeys
	if l.limit > 0 {
		limit, window = l.limit, l.window
	}
	if l.maxKeys > 0 {
		maxKeys = l.maxKeys
	}
	return limit, window, maxKeys
}

// maybeSweep removes idle keys at most once per quarter-window so bursts of distinct keys cannot
// force O(N) scans on every request under l.mu. Callers hold l.mu.
func (l *revealLimiter) maybeSweep(now time.Time, window time.Duration) {
	interval := max(window/4, time.Second)
	if !l.lastSweep.IsZero() && now.Sub(l.lastSweep) < interval {
		return
	}
	l.lastSweep = now
	cut := now.Add(-window)
	for k, t := range l.hits {
		if len(t) == 0 || !t[len(t)-1].After(cut) {
			delete(l.hits, k)
		}
	}
}

// allowAll records a hit for every key only when each one has room, so a refusal by one key
// never spends another key's budget. It returns the longest wait.
func (l *revealLimiter) allowAll(now time.Time, keys ...string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, window, maxKeys := l.params()
	newKeys := 0
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if ok, w := l.check(k, now); !ok {
			return false, w
		}
		if _, dup := seen[k]; !dup {
			seen[k] = struct{}{}
			if _, exists := l.hits[k]; !exists {
				newKeys++
			}
		}
	}
	if newKeys > 0 && len(l.hits)+newKeys > maxKeys {
		l.maybeSweep(now, window)
		if len(l.hits)+newKeys > maxKeys {
			return false, window
		}
	}
	for _, k := range keys {
		l.record(k, now)
	}
	return true, 0
}

// check reports whether key has room at now without recording a hit. Callers hold l.mu.
func (l *revealLimiter) check(key string, now time.Time) (bool, time.Duration) {
	limit, window, _ := l.params()
	cut := now.Add(-window)
	h := l.hits[key]
	for len(h) > 0 && !h[0].After(cut) {
		h = h[1:]
	}
	if len(h) >= limit {
		return false, max(h[0].Sub(cut), time.Nanosecond)
	}
	return true, 0
}

// record adds a hit for key, which check has just admitted. Callers hold l.mu.
func (l *revealLimiter) record(key string, now time.Time) {
	if l.hits == nil {
		l.hits = map[string][]time.Time{}
	}
	_, window, maxKeys := l.params()
	cut := now.Add(-window)
	h := l.hits[key]
	for len(h) > 0 && !h[0].After(cut) {
		h = h[1:]
	}
	l.hits[key] = append(h, now)
	if len(l.hits) > maxKeys {
		l.maybeSweep(now, window)
	}
}

// allow records a reveal by user at now, or returns how long to wait.
func (l *revealLimiter) allow(user string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.hits == nil {
		l.hits = map[string][]time.Time{}
	}
	limit, window, maxKeys := l.params()
	cut := now.Add(-window)
	h, exists := l.hits[user]
	if !exists && len(l.hits) >= maxKeys {
		l.maybeSweep(now, window)
		if len(l.hits) >= maxKeys {
			return false, window
		}
	}
	i := 0
	for i < len(h) && !h[i].After(cut) {
		i++
	}
	h = h[i:]
	if len(h) >= limit {
		l.hits[user] = h
		return false, max(h[0].Sub(cut), time.Nanosecond)
	}
	l.hits[user] = append(h, now)
	return true, 0
}

// refund takes back the latest hit of key: an attempt that was charged up front (so parallel
// requests cannot all pass a check before any is counted) turned out not to be a failed guess.
func (l *revealLimiter) refund(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if h := l.hits[key]; len(h) > 0 {
		l.hits[key] = h[:len(h)-1]
	}
}

type revealView struct {
	EnvironmentID string `json:"environment_id"`
	User          string `json:"user"`
	Password      string `json:"password"`
	Database      string `json:"database"`
	InternalURL   string `json:"internal_url"`
	// ExternalURL is empty unless external access is on and the public host is known.
	ExternalURL string `json:"external_url"`
}

func (s *server) revealCredentials(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	svc, err := s.databaseService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !svc.CreatedAsDatabase() {
		// Defense in depth: PATCH refuses to turn a service into a database, and only a service
		// created as this database reveals anything.
		s.writeError(w, r, invalid("", "credentials can only be revealed for a service created as a database"))
		return
	}
	os := s.org(r)
	var env *core.Environment
	if id := r.URL.Query().Get("environment"); id != "" {
		env, err = s.envForService(ctx, os, svc, id)
	} else {
		env, err = productionEnv(ctx, os, svc.ProjectID)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkEnvReveal(r, env); err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Credentials == nil {
		s.writeError(w, r, unavailable("revealing credentials"))
		return
	}
	if ok, wait := s.reveals.allow(s.user(r).ID, s.now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many credential reveals; try again in a few minutes"})
		return
	}
	vals, err := s.d.Credentials.RevealDatabaseCredentials(ctx, os, env.ID, svc.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	kind := svc.Source.DatabaseKind
	c, ok := databases.CredentialsFromEnv(kind, vals)
	clear(vals)
	if !ok {
		s.writeError(w, r, conflict("the database has no credentials in this environment yet: deploy it there first"))
		return
	}
	conn, err := s.connection(ctx, os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	v := revealView{EnvironmentID: env.ID, User: c.User, Password: c.Password, Database: c.Database,
		InternalURL: databases.InternalURL(kind, conn.Internal.Host, conn.Internal.Port, c)}
	// A legacy MongoDB container (not yet migrated to a replica set) rejects a URL naming it.
	if rs, err := databases.RunsAsReplicaSet(ctx, os, svc, env.ID); err != nil {
		s.writeError(w, r, err)
		return
	} else if !rs {
		v.InternalURL = databases.URLAt(kind, conn.Internal.Host, conn.Internal.Port, c)
	}
	if e := conn.External; e.Enabled && e.Host != "" && e.Port > 0 {
		v.ExternalURL = databases.URLAt(kind, e.Host, e.Port, c)
		if e.TLS {
			if e.TLSIssuer == tlsIssuerPlatform {
				v.ExternalURL = platformTLSURL(kind, v.ExternalURL)
			} else {
				v.ExternalURL = dbexternal.TLSURL(kind, v.ExternalURL)
			}
		}
	}
	// Who saw which database's credentials, never the values.
	s.audit(r, os, "database.credentials_revealed", "service:"+svc.ID, map[string]any{"environment_id": env.ID, "environment": env.Name})
	writeJSON(w, http.StatusOK, v)
}

// ---- node public address (platform admins) ----

// externalHost is the public host users connect to: the admin's address for the node, else
// what the node's agent reported (its --public-ip, a public interface address or the cloud
// metadata IP), else the panel's --public-ip unless that is a loopback or unspecified address
// (the built-in default 127.0.0.1 would make a broken URL). ("", "") when unknown.
func (s *server) externalHost(n *core.Node) (host, source string) {
	if n != nil && n.PublicAddress != "" {
		return n.PublicAddress, "admin"
	}
	if n != nil && n.PublicIP != "" {
		return n.PublicIP, "node"
	}
	p := s.d.PublicIP
	if ip, err := netip.ParseAddr(p); err == nil {
		if ip.IsLoopback() || ip.IsUnspecified() {
			return "", ""
		}
		return ip.String(), "panel"
	}
	if p != "" {
		return p, "panel"
	}
	return "", ""
}

type patchNodeReq struct {
	Region        *string `json:"region"`
	PublicAddress *string `json:"public_address"`
	Worker        *bool   `json:"worker"`
	Builder       *bool   `json:"builder"`
	Cordoned      *bool   `json:"cordoned"`
	// DatabaseIngress authorizes the node to host database external ingress listeners.
	DatabaseIngress *bool `json:"database_ingress"`
	// Runner, DedicatedCI and CostTier configure GitHub Actions runner & cost-first scheduling.
	Runner      *bool `json:"runner"`
	DedicatedCI *bool `json:"dedicated_ci"`
	CostTier    *int  `json:"cost_tier"`
}

// validPublicAddress accepts "" (clear), an IP address without a zone, or a DNS name.
func validPublicAddress(a string) (string, bool) {
	a = strings.ToLower(strings.TrimSpace(a))
	if a == "" {
		return "", true
	}
	if ip, err := netip.ParseAddr(a); err == nil {
		if ip.Zone() != "" || ip.IsUnspecified() {
			return "", false
		}
		return ip.Unmap().String(), true
	}
	a = strings.TrimSuffix(a, ".")
	return a, validHostname(a)
}

// auditNode records a node action in the platform org's log.
func (s *server) auditNode(r *http.Request, action, nodeID string, meta map[string]any) {
	s.auditTarget(r, action, "node:"+nodeID, meta)
}

func (s *server) patchNode(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "node")
	before, err := s.d.Store.System().Node(ctx, id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req patchNodeReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Region == nil && req.PublicAddress == nil && req.Worker == nil && req.Builder == nil && req.Cordoned == nil && req.DatabaseIngress == nil && req.Runner == nil && req.DedicatedCI == nil && req.CostTier == nil {
		s.writeError(w, r, invalid("public_address", "region, public_address, worker, builder, cordoned, database_ingress, runner, dedicated_ci or cost_tier is required"))
		return
	}
	if req.Region != nil && !core.ValidRegion(*req.Region) {
		s.writeError(w, r, invalid("region", "use a lowercase region such as hk, sg or us-west (max 32 characters)"))
		return
	}
	var current *core.Node
	if req.Worker != nil || req.Builder != nil || req.Cordoned != nil || req.Runner != nil || req.DedicatedCI != nil || req.CostTier != nil {
		s.nodeSched.Lock()
		defer s.nodeSched.Unlock()
		var err error
		current, err = s.d.Store.System().Node(ctx, id)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if (req.Worker != nil || req.Builder != nil || req.Cordoned != nil) && current.OfflineState != core.NodeInService {
			s.writeError(w, r, core.ErrConflict)
			return
		}
		nextWorker := current.Worker
		if req.Worker != nil {
			nextWorker = *req.Worker
		}
		nextDedCI := current.DedicatedCI
		if req.DedicatedCI != nil {
			nextDedCI = *req.DedicatedCI
		}
		if nextDedCI && (nextWorker || current.Ingress) {
			s.writeError(w, r, invalid("dedicated_ci", "dedicated_ci requires worker=false and ingress=false so CI workloads never share a node with production services"))
			return
		}
		if nextDedCI && !current.DedicatedCI {
			live, lerr := s.d.Store.System().AllLiveInstances(ctx)
			if lerr != nil {
				s.writeError(w, r, lerr)
				return
			}
			for _, inst := range live {
				if inst.NodeID == id {
					s.writeError(w, r, invalid("dedicated_ci", "drain all running service instances off this node before enabling dedicated_ci"))
					return
				}
			}
		}
		if req.CostTier != nil && (*req.CostTier < 0 || *req.CostTier > 1000) {
			s.writeError(w, r, invalid("cost_tier", "cost_tier must be between 0 and 1000"))
			return
		}
	}
	if req.PublicAddress != nil {
		addr, ok := validPublicAddress(*req.PublicAddress)
		if !ok {
			s.writeError(w, r, invalid("public_address", "public_address must be an IP address or a DNS name"))
			return
		}
		if err := s.d.Store.System().SetNodePublicAddress(ctx, id, addr); err != nil {
			s.writeError(w, r, err)
			return
		}
		s.auditNode(r, "node.public_address", id, map[string]any{"public_address": addr})
	}
	if req.Worker != nil || req.Builder != nil || req.Cordoned != nil {
		sc := store.NodeScheduling{Worker: current.Worker, Builder: current.Builder, Cordoned: current.Cordoned}
		if req.Worker != nil {
			sc.Worker = *req.Worker
		}
		if req.Builder != nil {
			sc.Builder = *req.Builder
		}
		if req.Cordoned != nil {
			sc.Cordoned = *req.Cordoned
		}
		err := s.d.Store.System().SetNodeScheduling(ctx, id, sc)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		s.auditNode(r, "node.scheduling", id, map[string]any{"worker": sc.Worker, "builder": sc.Builder, "cordoned": sc.Cordoned})
		s.kick() // deployments waiting for a worker or builder may run now
	}
	if req.Runner != nil || req.DedicatedCI != nil || req.CostTier != nil {
		comp := store.NodeCompute{Runner: current.Runner, DedicatedCI: current.DedicatedCI, CostTier: current.CostTier}
		if req.Runner != nil {
			comp.Runner = *req.Runner
		}
		if req.DedicatedCI != nil {
			comp.DedicatedCI = *req.DedicatedCI
			if comp.DedicatedCI {
				comp.Runner = true
			}
		}
		if req.CostTier != nil {
			comp.CostTier = *req.CostTier
		}
		if err := s.d.Store.System().SetNodeCompute(ctx, id, comp); err != nil {
			s.writeError(w, r, err)
			return
		}
		s.auditNode(r, "node.compute", id, map[string]any{"runner": comp.Runner, "dedicated_ci": comp.DedicatedCI, "cost_tier": comp.CostTier})
	}
	if req.DatabaseIngress != nil {
		if err := s.d.Store.System().SetNodeDatabaseIngress(ctx, id, *req.DatabaseIngress); err != nil {
			s.writeError(w, r, err)
			return
		}
		s.auditNode(r, "node.database_ingress", id, map[string]any{"database_ingress": *req.DatabaseIngress})
		if s.d.DatabaseIngress != nil {
			s.d.DatabaseIngress.Trigger() // withdrawing it closes the node's listeners at once
		}
	}
	if req.Region != nil {
		if err := s.d.Store.System().SetNodeRegion(ctx, id, *req.Region); err != nil {
			s.writeError(w, r, err)
			return
		}
		s.auditNode(r, "node.region", id, map[string]any{"region": *req.Region})
		if s.d.Geo != nil {
			s.d.Geo.Kick()
		}
		if s.d.ConfigPush != nil && before.Region != *req.Region {
			s.d.ConfigPush.NodeRelabeled(id)
		}
	}
	n, err := s.d.Store.System().Node(ctx, id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if n.Warnings == nil {
		n.Warnings = []string{}
	}
	writeJSON(w, http.StatusOK, n)
}

// NodeRelabelPusher is the config syncer's reaction to a node changing region.
type NodeRelabelPusher interface{ NodeRelabeled(nodeID string) }
