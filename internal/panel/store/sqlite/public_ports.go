package sqlite

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/evumi/berth/internal/core"
)

// Service public TCP/UDP ports and unified node port reservations (migration 0106).

func scanPublicPort(s scanner) (core.ServicePublicPort, error) {
	var p core.ServicePublicPort
	var proto, mode, cidrs string
	var proxyProto int
	var created, updated int64
	if err := s.Scan(&p.ID, &p.OrgID, &p.ServiceID, &p.ContainerPort, &proto, &p.RequestedPort,
		&p.HostPort, &mode, &cidrs, &proxyProto, &p.ListenerNodeID, &p.RateLimitPPS, &created, &updated); err != nil {
		return p, err
	}
	p.Protocol = core.PublicPortProtocol(proto)
	p.Mode = core.PublicPortMode(mode)
	p.ProxyProtocol = proxyProto == 1
	p.CreatedAt = fromTS(created)
	p.UpdatedAt = fromTS(updated)
	p.AllowCIDRs = []string{}
	if err := json.Unmarshal([]byte(cidrs), &p.AllowCIDRs); err != nil {
		return p, fmt.Errorf("service public port: allow_cidrs: %w", err)
	}
	return p, nil
}

const publicPortCols = `id, org_id, service_id, container_port, protocol, requested_port, host_port, mode, allow_cidrs_json, proxy_protocol, listener_node_id, rate_limit_pps, created_at, updated_at`

func (s *orgStore) ServicePublicPorts(ctx context.Context, serviceID string) ([]core.ServicePublicPort, error) {
	if _, err := s.Service(ctx, serviceID); err != nil {
		return nil, err
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+publicPortCols+` FROM service_public_ports
		WHERE org_id = ? AND service_id = ? ORDER BY created_at, id`, s.org, serviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.ServicePublicPort{}
	for rows.Next() {
		p, err := scanPublicPort(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *orgStore) SetServicePublicPorts(ctx context.Context, serviceID string, ports []core.ServicePublicPort) error {
	if len(ports) > core.MaxPublicPortsPerService {
		return fmt.Errorf("public ports: %w", core.ErrInvalid)
	}
	at := now()
	for i := range ports {
		p := &ports[i]
		if p.ID == "" || p.ContainerPort <= 0 || p.ContainerPort > 65535 || p.HostPort < 0 || p.HostPort > 65535 || p.RequestedPort < 0 || p.RequestedPort > 65535 {
			return fmt.Errorf("public port: %w", core.ErrInvalid)
		}
		if !core.ValidPublicPortProtocol(p.Protocol) || !core.ValidPublicPortMode(p.Mode) {
			return fmt.Errorf("public port: %w", core.ErrInvalid)
		}
		if p.Mode == core.PublicPortForwarded && p.Protocol != core.PublicPortTCP {
			return fmt.Errorf("public port: %w", core.ErrInvalid)
		}
		if p.RateLimitPPS < 0 {
			return fmt.Errorf("public port: %w", core.ErrInvalid)
		}
		p.OrgID = s.org
		p.ServiceID = serviceID
		if p.CreatedAt.IsZero() {
			p.CreatedAt = at
		}
		if p.UpdatedAt.IsZero() {
			p.UpdatedAt = at
		}
		if p.AllowCIDRs == nil {
			p.AllowCIDRs = []string{}
		}
	}
	return s.globalTx(ctx, func(x *orgStore) error {
		if _, err := x.Service(ctx, serviceID); err != nil {
			return err
		}
		if _, err := x.d.q.ExecContext(ctx, `DELETE FROM node_port_reservations WHERE org_id = ? AND service_id = ? AND mode IN ('direct','forwarded')`, x.org, serviceID); err != nil {
			return err
		}
		if _, err := x.d.q.ExecContext(ctx, `DELETE FROM service_public_ports WHERE org_id = ? AND service_id = ?`, x.org, serviceID); err != nil {
			return err
		}
		for i := range ports {
			p := &ports[i]
			cj, err := json.Marshal(p.AllowCIDRs)
			if err != nil {
				return err
			}
			if p.ListenerNodeID != "" && p.HostPort > 0 {
				if err := x.portHoldConflict(ctx, serviceID, p.Protocol, p.HostPort, p.ListenerNodeID); err != nil {
					return err
				}
				if _, err := x.d.q.ExecContext(ctx, `INSERT INTO node_port_reservations(node_id, protocol, host_port, org_id, service_id, container_port, mode, created_at)
					VALUES (?,?,?,?,?,?,?,?)`, p.ListenerNodeID, string(p.Protocol), p.HostPort, x.org, serviceID, p.ContainerPort, string(p.Mode), ts(p.CreatedAt)); err != nil {
					return mapErr(err, "public port")
				}
			}
			if _, err := x.d.q.ExecContext(ctx, `INSERT INTO service_public_ports(`+publicPortCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				p.ID, x.org, serviceID, p.ContainerPort, string(p.Protocol), p.RequestedPort, p.HostPort,
				string(p.Mode), string(cj), b2i(p.ProxyProtocol), p.ListenerNodeID, p.RateLimitPPS,
				ts(p.CreatedAt), ts(p.UpdatedAt)); err != nil {
				return mapErr(err, "public port")
			}
		}
		return nil
	})
}

func (s *orgStore) HoldPublicPort(ctx context.Context, h *core.PublicPortHold) error {
	if h.InstanceID == "" || h.NodeID == "" || h.HostPort <= 0 || h.HostPort > 65535 || h.ContainerPort <= 0 || h.ContainerPort > 65535 || !core.ValidPublicPortProtocol(h.Protocol) {
		return fmt.Errorf("public port hold: %w", core.ErrInvalid)
	}
	if h.CreatedAt.IsZero() {
		h.CreatedAt = now()
	}
	return s.globalTx(ctx, func(x *orgStore) error {
		inst, err := x.Instance(ctx, h.InstanceID)
		if err != nil {
			return err
		}
		h.OrgID, h.ServiceID = x.org, inst.ServiceID
		_, err = x.d.q.ExecContext(ctx, `INSERT INTO service_public_port_holds(instance_id, org_id, service_id, node_id, protocol, host_port, container_port, created_at)
			VALUES (?,?,?,?,?,?,?,?)
			ON CONFLICT(instance_id, protocol, host_port) DO UPDATE SET node_id=excluded.node_id, container_port=excluded.container_port
			WHERE service_public_port_holds.org_id = excluded.org_id`,
			h.InstanceID, x.org, inst.ServiceID, h.NodeID, string(h.Protocol), h.HostPort, h.ContainerPort, ts(h.CreatedAt))
		return err
	})
}

func (s *orgStore) PublicPortHolds(ctx context.Context, serviceID string) ([]core.PublicPortHold, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT h.instance_id, h.org_id, h.service_id, h.node_id, h.protocol, h.host_port, h.container_port, h.created_at
		FROM service_public_port_holds h JOIN instances i ON i.id = h.instance_id AND i.org_id = h.org_id
		WHERE h.org_id = ? AND h.service_id = ? AND i.state IN `+liveStates+`
		ORDER BY h.created_at, h.instance_id, h.protocol, h.host_port`, s.org, serviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.PublicPortHold{}
	for rows.Next() {
		var h core.PublicPortHold
		var proto string
		var at int64
		if err := rows.Scan(&h.InstanceID, &h.OrgID, &h.ServiceID, &h.NodeID, &proto, &h.HostPort, &h.ContainerPort, &at); err != nil {
			return nil, err
		}
		h.Protocol, h.CreatedAt = core.PublicPortProtocol(proto), fromTS(at)
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *orgStore) CountOrgPublicPorts(ctx context.Context, exceptServiceID string) (int, error) {
	var n int
	if err := s.d.q.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM database_external_access WHERE org_id = ? AND enabled = 1 AND service_id <> ?) +
		(SELECT COUNT(*) FROM service_public_ports WHERE org_id = ? AND service_id <> ?)`,
		s.org, exceptServiceID, s.org, exceptServiceID).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

func (s *systemStore) PortsInUse(ctx context.Context, nodeID string, protocol core.PublicPortProtocol, exceptServiceID string) ([]int, error) {
	if nodeID == "" {
		return nil, nil // not placed: nothing to collide with until it is
	}
	var (
		rows interface {
			Next() bool
			Scan(...any) error
			Close() error
			Err() error
		}
		err error
	)
	if protocol == core.PublicPortTCP {
		rows, err = s.d.q.QueryContext(ctx, `SELECT host_port FROM node_port_reservations
				WHERE node_id = ? AND protocol = ? AND service_id <> ?
			UNION
			SELECT h.port FROM database_external_holds h JOIN instances i ON i.id = h.instance_id
				WHERE h.service_id <> ? AND h.node_id = ? AND i.state IN `+liveStates+`
			UNION
			SELECT h.host_port FROM service_public_port_holds h JOIN instances i ON i.id = h.instance_id
				WHERE h.service_id <> ? AND h.node_id = ? AND h.protocol = ? AND i.state IN `+liveStates+`
			ORDER BY 1`, nodeID, string(protocol), exceptServiceID,
			exceptServiceID, nodeID,
			exceptServiceID, nodeID, string(protocol))
	} else {
		rows, err = s.d.q.QueryContext(ctx, `SELECT host_port FROM node_port_reservations
				WHERE node_id = ? AND protocol = ? AND service_id <> ?
			UNION
			SELECT h.host_port FROM service_public_port_holds h JOIN instances i ON i.id = h.instance_id
				WHERE h.service_id <> ? AND h.node_id = ? AND h.protocol = ? AND i.state IN `+liveStates+`
			ORDER BY 1`, nodeID, string(protocol), exceptServiceID,
			exceptServiceID, nodeID, string(protocol))
	}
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

func (s *systemStore) AllServicePublicPorts(ctx context.Context) ([]core.ServicePublicPort, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+publicPortCols+` FROM service_public_ports
		ORDER BY service_id, created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.ServicePublicPort{}
	for rows.Next() {
		p, err := scanPublicPort(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
