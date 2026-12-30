package alerts

import (
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/panel/store"
)

// MeshCondition is one mesh alert kind as the panel last judged it (meshadmin.Manager.Alerts).
// The rule decides from it: the window for mesh_control_down, the days for the expiries.
type MeshCondition struct {
	Kind string // one of the KindMesh… kinds
	// Unknown: nothing can be said now (an operation runs on Headscale, a version could not
	// be read). An open incident is neither resolved nor repeated.
	Unknown bool
	Active  bool
	Since   time.Time // when Active began
	// DaysLeft until the certificate or key expires (negative: expired). The expiry kinds
	// are judged by it alone; Active says whether an expiry is known at all.
	DaysLeft float64
	Host     string // mesh_cert_expiring: the name; empty for the others
	// Detail is a sentence in English for the notice. No secrets.
	Detail string
	Nodes  []string // names of the nodes concerned
}

// meshTargetName is what people see as the target of the mesh kinds without a host.
const meshTargetName = "Headscale"

var meshKinds = []string{KindMeshControlDown, KindMeshVersionConflict, KindMeshCertExpiring, KindMeshAPIKeyExpiring, KindMeshUpgradeFailed}

// meshExpiry reports whether the kind is judged by the days left.
func meshExpiry(kind string) bool {
	return kind == KindMeshCertExpiring || kind == KindMeshAPIKeyExpiring
}

func meshTarget(c MeshCondition) *target {
	t := &target{key: "mesh:headscale", name: meshTargetName, nodeName: strings.Join(c.Nodes, ", "), note: strings.TrimSpace(c.Detail)}
	if c.Kind == KindMeshCertExpiring && c.Host != "" {
		t.host = strings.ToLower(c.Host)
		t.key, t.name = "mesh-cert:"+t.host, t.host
	}
	return t
}

// observeMesh evaluates the mesh kinds from Config.Mesh. open are the org's open incidents:
// those nothing can be said about are kept as they are.
func (m *Manager) observeMesh(rules []store.AlertRule, open []store.AlertIncident, now time.Time) []observation {
	var out []observation
	seen := map[string]bool{}
	keep := map[string]bool{} // kinds whose unlisted incidents are kept
	if m.cfg.Mesh == nil {
		for _, k := range meshKinds {
			keep[k] = true
		}
	} else {
		for _, c := range m.cfg.Mesh() {
			if !slices.Contains(meshKinds, c.Kind) {
				continue
			}
			if c.Kind == KindMeshCertExpiring && c.Host == "" && c.Unknown {
				keep[c.Kind] = true // not even the hosts are known yet
				continue
			}
			t := meshTarget(c)
			if k := c.Kind + "|" + t.key; !seen[k] {
				seen[k] = true
				out = append(out, m.observeMeshCondition(resolve(rules, c.Kind, t), t, c, now))
			}
		}
	}
	for _, inc := range open {
		if !keep[inc.Kind] || seen[inc.Kind+"|"+inc.TargetKey] {
			continue
		}
		t := &target{key: inc.TargetKey, name: inc.TargetName}
		if inc.Kind == KindMeshCertExpiring {
			t.host = inc.TargetName
		}
		out = append(out, observation{kind: inc.Kind, t: t, rule: resolve(rules, inc.Kind, t), unknown: true, value: inc.Value})
	}
	return out
}

func (m *Manager) observeMeshCondition(r *store.AlertRule, t *target, c MeshCondition, now time.Time) observation {
	o := observation{kind: c.Kind, t: t, rule: r}
	if r == nil || !r.Enabled {
		return o
	}
	if c.Unknown {
		o.unknown = true
		return o
	}
	switch c.Kind {
	case KindMeshControlDown:
		// Back for less than the hold, or down again but not yet for the window: an open
		// incident goes on, so a Headscale that comes and goes is one notice pair.
		_, returning := m.held("mesh|control_up", !c.Active, now, recoveryHold, map[string]bool{})
		if !c.Active {
			o.unknown = returning
			return o
		}
		since := c.Since
		if since.IsZero() {
			since = m.started.UTC()
		}
		down := now.Sub(since)
		o.value, o.firing = down.Truncate(time.Second).Seconds(), down >= window(r)
		o.unknown = !o.firing
	case KindMeshCertExpiring, KindMeshAPIKeyExpiring:
		if c.Active {
			o.value, o.firing = c.DaysLeft, c.DaysLeft < r.Threshold
		}
	case KindMeshVersionConflict:
		o.firing = c.Active
		if c.Active {
			o.value = float64(len(c.Nodes))
		}
	default:
		o.firing = c.Active
	}
	return o
}
