package sqlite

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Database external access (migration 0008).

func (s *orgStore) ExternalAccess(ctx context.Context, serviceID string) (*store.ExternalAccess, error) {
	var a store.ExternalAccess
	var enabled int
	var tlsOn int
	var cidrs, hosts string
	var up int64
	err := s.d.q.QueryRowContext(ctx, `SELECT org_id, service_id, enabled, requested_port, port, allow_cidrs, node_id,
		tls, tls_cert_pem, tls_key_sealed, tls_hosts, tls_issuer, updated_by, updated_at
		FROM database_external_access WHERE org_id = ? AND service_id = ?`, s.org, serviceID).
		Scan(&a.OrgID, &a.ServiceID, &enabled, &a.RequestedPort, &a.Port, &cidrs, &a.NodeID,
			&tlsOn, &a.TLSCertPEM, &a.TLSKeySealed, &hosts, &a.TLSIssuer, &a.UpdatedBy, &up)
	if err != nil {
		return nil, mapErr(err, "external access")
	}
	a.Enabled, a.TLS, a.UpdatedAt = enabled == 1, tlsOn == 1, fromTS(up)
	a.AllowCIDRs, a.TLSHosts = []string{}, []string{}
	if err := json.Unmarshal([]byte(cidrs), &a.AllowCIDRs); err != nil {
		return nil, fmt.Errorf("external access: allow_cidrs: %w", err)
	}
	if err := json.Unmarshal([]byte(hosts), &a.TLSHosts); err != nil {
		return nil, fmt.Errorf("external access: tls_hosts: %w", err)
	}
	return &a, nil
}

func (s *orgStore) SetExternalAccess(ctx context.Context, a *store.ExternalAccess) error {
	if a.ServiceID == "" || a.Port < 0 || a.Port > 65535 || a.RequestedPort < 0 || a.RequestedPort > 65535 {
		return fmt.Errorf("external access: %w", core.ErrInvalid)
	}
	cidrs := a.AllowCIDRs
	if cidrs == nil {
		cidrs = []string{}
	}
	cj, err := json.Marshal(cidrs)
	if err != nil {
		return err
	}
	hosts := a.TLSHosts
	if hosts == nil {
		hosts = []string{}
	}
	hj, err := json.Marshal(hosts)
	if err != nil {
		return err
	}
	a.OrgID = s.org
	if a.UpdatedAt.IsZero() {
		a.UpdatedAt = now()
	}
	return s.tx(ctx, func(x *orgStore) error {
		if _, err := x.Service(ctx, a.ServiceID); err != nil {
			return err
		}
		if a.Enabled && a.Port > 0 && a.NodeID != "" {
			// A port another service's live container still publishes (closing) is taken too.
			// The write transaction is immediate, so this check and the insert are atomic.
			var n int
			if err := x.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM database_external_holds h JOIN instances i ON i.id = h.instance_id
				WHERE h.node_id = ? AND h.port = ? AND h.service_id <> ? AND i.state IN `+liveStates, a.NodeID, a.Port, a.ServiceID).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return fmt.Errorf("external port: %w", core.ErrConflict)
			}
		}
		_, err := x.d.q.ExecContext(ctx, `INSERT INTO database_external_access(service_id, org_id, enabled, requested_port, port,
			allow_cidrs, node_id, tls, tls_cert_pem, tls_key_sealed, tls_hosts, tls_issuer, updated_by, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(service_id) DO UPDATE SET enabled=excluded.enabled, requested_port=excluded.requested_port, port=excluded.port,
			allow_cidrs=excluded.allow_cidrs, node_id=excluded.node_id, tls=excluded.tls, tls_cert_pem=excluded.tls_cert_pem,
			tls_key_sealed=excluded.tls_key_sealed, tls_hosts=excluded.tls_hosts, tls_issuer=excluded.tls_issuer, updated_by=excluded.updated_by, updated_at=excluded.updated_at
			WHERE database_external_access.org_id = excluded.org_id`,
			a.ServiceID, x.org, b2i(a.Enabled), a.RequestedPort, a.Port, string(cj), a.NodeID,
			b2i(a.TLS), a.TLSCertPEM, a.TLSKeySealed, string(hj), a.TLSIssuer, a.UpdatedBy, ts(a.UpdatedAt))
		return mapErr(err, "external port")
	})
}

// liveStates are the instance states whose container may publish its external port.
const liveStates = `('starting','healthy','draining')`

func (s *orgStore) HoldExternalPort(ctx context.Context, h *store.ExternalHold) error {
	if h.InstanceID == "" || h.NodeID == "" || h.Port <= 0 || h.Port > 65535 || h.ContainerPort <= 0 || h.ContainerPort > 65535 {
		return fmt.Errorf("external hold: %w", core.ErrInvalid)
	}
	if h.CreatedAt.IsZero() {
		h.CreatedAt = now()
	}
	return s.tx(ctx, func(x *orgStore) error {
		inst, err := x.Instance(ctx, h.InstanceID)
		if err != nil {
			return err
		}
		h.ServiceID = inst.ServiceID
		_, err = x.d.q.ExecContext(ctx, `INSERT INTO database_external_holds(instance_id, org_id, service_id, node_id, port, container_port, created_at)
			VALUES (?,?,?,?,?,?,?) ON CONFLICT(instance_id) DO UPDATE SET node_id=excluded.node_id, port=excluded.port,
			container_port=excluded.container_port WHERE database_external_holds.org_id = excluded.org_id`,
			h.InstanceID, x.org, inst.ServiceID, h.NodeID, h.Port, h.ContainerPort, ts(h.CreatedAt))
		return err
	})
}

func (s *orgStore) ExternalHolds(ctx context.Context, serviceID string) ([]store.ExternalHold, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT h.instance_id, h.service_id, h.node_id, h.port, h.container_port, h.created_at
		FROM database_external_holds h JOIN instances i ON i.id = h.instance_id AND i.org_id = h.org_id
		WHERE h.org_id = ? AND h.service_id = ? AND i.state IN `+liveStates+` ORDER BY h.created_at, h.instance_id`, s.org, serviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.ExternalHold{}
	for rows.Next() {
		var h store.ExternalHold
		var at int64
		if err := rows.Scan(&h.InstanceID, &h.ServiceID, &h.NodeID, &h.Port, &h.ContainerPort, &at); err != nil {
			return nil, err
		}
		h.CreatedAt = fromTS(at)
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *systemStore) ExternalPortsBetween(ctx context.Context, lo, hi int) ([]int, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT port FROM database_external_access WHERE port BETWEEN ? AND ?
		UNION SELECT requested_port FROM database_external_access WHERE requested_port BETWEEN ? AND ?
		UNION SELECT port FROM database_external_holds WHERE port BETWEEN ? AND ?
		ORDER BY 1`, lo, hi, lo, hi, lo, hi)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var p int
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *systemStore) ExternalPortsInUse(ctx context.Context, nodeID, exceptServiceID string) ([]int, error) {
	if nodeID == "" {
		return nil, nil // not placed: nothing to collide with until it is
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT port FROM database_external_access
			WHERE enabled = 1 AND port > 0 AND service_id <> ? AND node_id = ?
		UNION
		SELECT h.port FROM database_external_holds h JOIN instances i ON i.id = h.instance_id
			WHERE h.service_id <> ? AND h.node_id = ? AND i.state IN `+liveStates+`
		ORDER BY 1`, exceptServiceID, nodeID, exceptServiceID, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var p int
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
