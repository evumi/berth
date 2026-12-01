// Package otelplugin supervises the optional, signed berth-otel executable,
// authenticates and rate-limits bridge OTLP traffic, relays sanitized outbound
// egress with in-RAM credentials, and streams compacted telemetry batches to
// berth-panel. ZERO go.opentelemetry.io/proto/otlp packages are imported here.
package otelplugin

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"github.com/evumi/berth/internal/selfupdate"
)

const (
	tokenKeyFile = "otel.key"
	tokenPrefix  = "botel_"

	// Default ingestion token buckets per docs/proposals/service-otel.md §2.3.
	instReqPerSec   = 50
	instReqBurst    = 100
	instBytesPerSec = 2 << 20 // 2 MiB/s
	instBytesBurst  = 4 << 20 // 4 MiB burst

	orgReqPerSec   = 200
	orgReqBurst    = 400
	orgBytesPerSec = 8 << 20  // 8 MiB/s
	orgBytesBurst  = 16 << 20 // 16 MiB burst
)

// Container label keys persisted on containers so berth-agent can rebuild
// instance token mappings and redactors across restarts with zero downtime.
const (
	LabelOtelEnabled     = "berth.otel.enabled"
	LabelOtelOrgSlug     = "berth.otel.org_slug"
	LabelOtelProjectSlug = "berth.otel.project_slug"
	LabelOtelEnvName     = "berth.otel.env_name"
	LabelOtelEnvKind     = "berth.otel.env_kind"
	LabelOtelServiceSlug = "berth.otel.service_slug"
	LabelOtelServiceName = "berth.otel.service_name"
	LabelOtelVersion     = "berth.otel.version"
	LabelOtelSignals     = "berth.otel.signals"
)

// InstanceIdentity holds the verified identity of a container instance allowed to
// ingest OTLP telemetry on its own environment bridge.
type InstanceIdentity struct {
	Network      string
	OrgID        string
	OrgSlug      string
	ProjectID    string
	ProjectSlug  string
	EnvID        string
	EnvName      string
	EnvKind      string
	ServiceID    string
	ServiceSlug  string
	ServiceName  string
	DeploymentID string
	InstanceID   string
	Version      string
	Signals      []string
	Redact       []string
}

// ContainerSnapshot is the minimal Docker container view needed to rebuild
// instance registrations and redactors after an agent restart.
type ContainerSnapshot struct {
	Network     string
	Labels      map[string]string
	Env         []string
	ExtraRedact []string
}

type ratePair struct {
	req   *rate.Limiter
	bytes *rate.Limiter
}

type regEntry struct {
	id    InstanceIdentity
	token string
	lim   ratePair
}

// TokenStore manages the persisted per-node HMAC key, per-instance tokens,
// bridge isolation checks, and per-instance/per-org rate limiters.
type TokenStore struct {
	key []byte
	now func() time.Time

	mu        sync.RWMutex
	byInst    map[string]*regEntry
	byNet     map[string][]*regEntry
	orgLimits map[string]ratePair

	rateLimited atomic.Uint64
	svcRLMu     sync.Mutex
	svcRL       map[string]uint64
}

// NewTokenStore loads or creates the 32-byte 0600 HMAC key under dataDir.
func NewTokenStore(dataDir string) (*TokenStore, error) {
	key, err := loadOrCreateKey(dataDir)
	if err != nil {
		return nil, err
	}
	return &TokenStore{
		key:       key,
		now:       time.Now,
		byInst:    map[string]*regEntry{},
		byNet:     map[string][]*regEntry{},
		orgLimits: map[string]ratePair{},
		svcRL:     map[string]uint64{},
	}, nil
}

func loadOrCreateKey(dataDir string) ([]byte, error) {
	if dataDir != "" {
		path := filepath.Join(dataDir, tokenKeyFile)
		if b, err := os.ReadFile(path); err == nil && len(b) == 32 {
			return b, nil
		}
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generate otel.key: %w", err)
	}
	if dataDir != "" {
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return nil, fmt.Errorf("create data dir for otel.key: %w", err)
		}
		tmp, err := selfupdate.WriteFileSync(dataDir, ".otel-key-*", bytes.NewReader(key), 0o600, 64, "")
		if err != nil {
			return nil, fmt.Errorf("write otel.key: %w", err)
		}
		path := filepath.Join(dataDir, tokenKeyFile)
		if err := os.Rename(tmp, path); err != nil {
			_ = os.Remove(tmp)
			return nil, fmt.Errorf("install otel.key: %w", err)
		}
	}
	return key, nil
}

// DeriveToken deterministically computes botel_<hex> via HMAC-SHA256(key, envID|instanceID|deploymentID).
func (ts *TokenStore) DeriveToken(envID, instanceID, deploymentID string) string {
	mac := hmac.New(sha256.New, ts.key)
	_, _ = mac.Write([]byte(envID))
	_, _ = mac.Write([]byte("|"))
	_, _ = mac.Write([]byte(instanceID))
	_, _ = mac.Write([]byte("|"))
	_, _ = mac.Write([]byte(deploymentID))
	return tokenPrefix + hex.EncodeToString(mac.Sum(nil))
}

// RegisterInstance registers (or updates) an instance and returns its deterministic Bearer token.
func (ts *TokenStore) RegisterInstance(id InstanceIdentity) string {
	if id.Network == "" && id.EnvID != "" {
		id.Network = "berth-" + strings.ToLower(id.EnvID)
	}
	tok := ts.DeriveToken(id.EnvID, id.InstanceID, id.DeploymentID)

	redactVals := make([]string, 0, len(id.Redact)+2)
	redactVals = append(redactVals, id.Redact...)
	redactVals = append(redactVals, tok, "authorization=Bearer "+tok)
	id.Redact = redactVals
	id.Signals = append([]string(nil), id.Signals...)

	entry := &regEntry{
		id:    id,
		token: tok,
		lim: ratePair{
			req:   rate.NewLimiter(rate.Limit(instReqPerSec), instReqBurst),
			bytes: rate.NewLimiter(rate.Limit(instBytesPerSec), instBytesBurst),
		},
	}

	ts.mu.Lock()
	defer ts.mu.Unlock()
	if old, ok := ts.byInst[id.InstanceID]; ok {
		ts.removeFromNetLocked(old.id.Network, id.InstanceID)
		// Preserve limiter state on re-registration of the same instance.
		entry.lim = old.lim
	}
	ts.byInst[id.InstanceID] = entry
	ts.byNet[id.Network] = append(ts.byNet[id.Network], entry)
	if id.OrgID != "" {
		if _, ok := ts.orgLimits[id.OrgID]; !ok {
			ts.orgLimits[id.OrgID] = ratePair{
				req:   rate.NewLimiter(rate.Limit(orgReqPerSec), orgReqBurst),
				bytes: rate.NewLimiter(rate.Limit(orgBytesPerSec), orgBytesBurst),
			}
		}
	}
	return tok
}

// UnregisterInstance removes an instance from the active bridge token table.
func (ts *TokenStore) UnregisterInstance(instanceID string) {
	if instanceID == "" {
		return
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	old, ok := ts.byInst[instanceID]
	if !ok {
		return
	}
	delete(ts.byInst, instanceID)
	ts.removeFromNetLocked(old.id.Network, instanceID)
}

func (ts *TokenStore) removeFromNetLocked(network, instanceID string) {
	list := ts.byNet[network]
	for i, e := range list {
		if e.id.InstanceID == instanceID {
			list[i] = list[len(list)-1]
			list[len(list)-1] = nil
			list = list[:len(list)-1]
			break
		}
	}
	if len(list) == 0 {
		delete(ts.byNet, network)
	} else {
		ts.byNet[network] = list
	}
}

// Authenticate validates that authHeader holds a Bearer token belonging to a container
// registered on network (constant-time compare) and enforces per-instance and per-org limits.
func (ts *TokenStore) Authenticate(network, authHeader string, bodyBytes int) (*InstanceIdentity, int, error) {
	tok := parseBearer(authHeader)
	if network == "" || tok == "" {
		return nil, http.StatusUnauthorized, errors.New("missing or invalid bearer token")
	}
	tokBytes := []byte(tok)

	ts.mu.RLock()
	candidates := ts.byNet[network]
	var matched *regEntry
	for _, c := range candidates {
		if subtle.ConstantTimeCompare([]byte(c.token), tokBytes) == 1 {
			matched = c
		}
	}
	var orgLim ratePair
	if matched != nil && matched.id.OrgID != "" {
		orgLim = ts.orgLimits[matched.id.OrgID]
	}
	ts.mu.RUnlock()

	if matched == nil {
		return nil, http.StatusUnauthorized, errors.New("unauthorized token for bridge")
	}

	now := ts.now()
	cost := max(1, bodyBytes)
	if !matched.lim.req.AllowN(now, 1) || !matched.lim.bytes.AllowN(now, cost) ||
		(orgLim.req != nil && (!orgLim.req.AllowN(now, 1) || !orgLim.bytes.AllowN(now, cost))) {
		ts.rateLimited.Add(1)
		if matched.id.ServiceID != "" {
			key := matched.id.ServiceID + ":" + matched.id.EnvID
			ts.svcRLMu.Lock()
			ts.svcRL[key]++
			ts.svcRLMu.Unlock()
		}
		return nil, http.StatusTooManyRequests, errors.New("rate limit exceeded")
	}

	cp := matched.id
	return &cp, http.StatusOK, nil
}

// HasInstance reports whether instanceID is currently registered in the token store.
func (ts *TokenStore) HasInstance(instanceID string) bool {
	if instanceID == "" {
		return false
	}
	ts.mu.RLock()
	_, ok := ts.byInst[instanceID]
	ts.mu.RUnlock()
	return ok
}

// RedactMap returns a copy of instanceID -> secret values for pushing into berth-otel.
// Every registered instance gets an entry (even an empty slice when it has 0 secrets)
// so berth-otel can distinguish synced containers from not-yet-synced ones and fail closed.
func (ts *TokenStore) RedactMap() map[string][]string {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	if len(ts.byInst) == 0 {
		return nil
	}
	out := make(map[string][]string, len(ts.byInst))
	for id, e := range ts.byInst {
		vals := make([]string, len(e.id.Redact))
		copy(vals, e.id.Redact)
		out[id] = vals
	}
	return out
}

// RebuildFromContainers recovers instance registrations and redaction values from
// running containers' Berth labels after an agent restart, keeping telemetry flowing
// without restarting tenant containers.
func (ts *TokenStore) RebuildFromContainers(containers []ContainerSnapshot) int {
	rebuilt := 0
	for _, c := range containers {
		l := c.Labels
		if l[LabelOtelEnabled] != "1" {
			continue
		}
		instID := l["berth.instance"]
		envID := l["berth.env"]
		if instID == "" || envID == "" {
			continue
		}
		netName := c.Network
		if netName == "" {
			netName = "berth-" + strings.ToLower(envID)
		}
		var sigs []string
		if raw := l[LabelOtelSignals]; raw != "" {
			for _, s := range strings.Split(raw, ",") {
				if s = strings.TrimSpace(s); s != "" {
					sigs = append(sigs, s)
				}
			}
		}
		redactVals := extractContainerSecrets(c.Env, l["berth.redact-env"])
		if len(c.ExtraRedact) > 0 {
			redactVals = append(redactVals, c.ExtraRedact...)
		}
		ts.RegisterInstance(InstanceIdentity{
			Network:      netName,
			OrgID:        l["berth.org"],
			OrgSlug:      l[LabelOtelOrgSlug],
			ProjectID:    l["berth.project"],
			ProjectSlug:  l[LabelOtelProjectSlug],
			EnvID:        envID,
			EnvName:      l[LabelOtelEnvName],
			EnvKind:      l[LabelOtelEnvKind],
			ServiceID:    l["berth.service"],
			ServiceSlug:  l[LabelOtelServiceSlug],
			ServiceName:  l[LabelOtelServiceName],
			DeploymentID: l["berth.deployment"],
			InstanceID:   instID,
			Version:      l[LabelOtelVersion],
			Signals:      sigs,
			Redact:       redactVals,
		})
		rebuilt++
	}
	return rebuilt
}

// RateLimitedCount returns the total number of rejected requests due to rate limiting.
func (ts *TokenStore) RateLimitedCount() uint64 {
	return ts.rateLimited.Load()
}

// ServiceRateLimits returns per-(serviceID:envID) rate limit counters.
func (ts *TokenStore) ServiceRateLimits() map[string]uint64 {
	ts.svcRLMu.Lock()
	defer ts.svcRLMu.Unlock()
	if len(ts.svcRL) == 0 {
		return nil
	}
	out := make(map[string]uint64, len(ts.svcRL))
	for k, v := range ts.svcRL {
		out[k] = v
	}
	return out
}

func parseBearer(h string) string {
	h = strings.TrimSpace(h)
	if len(h) < 7 || !strings.EqualFold(h[:7], "bearer ") {
		return ""
	}
	return strings.TrimSpace(h[7:])
}

func extractContainerSecrets(env []string, redactKeysCSV string) []string {
	keys := map[string]bool{"OTEL_EXPORTER_OTLP_HEADERS": true}
	for _, k := range strings.Split(redactKeysCSV, ",") {
		if k = strings.TrimSpace(k); k != "" {
			keys[k] = true
		}
	}
	var vals []string
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || v == "" {
			continue
		}
		if keys[k] {
			vals = append(vals, v)
			if k == "OTEL_EXPORTER_OTLP_HEADERS" {
				for _, pair := range strings.Split(v, ",") {
					if _, hv, ok := strings.Cut(strings.TrimSpace(pair), "="); ok {
						if hv = strings.TrimSpace(hv); hv != "" {
							vals = append(vals, hv)
						}
					}
				}
			}
		}
	}
	return vals
}
