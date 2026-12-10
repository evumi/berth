package api

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/publictcp"
	"github.com/evumi/berth/internal/panel/store"
)

// PublicTCPProxy pushes Phase 2 forwarded L4 TCP listeners to nodes (*publictcp.Manager).
type PublicTCPProxy interface {
	Sync(ctx context.Context) error
	States() map[string]publictcp.ListenerState
}

// PublicPortAllowlists pushes live allowlist/rate-limit updates for direct public ports
// without restarting the container (*deploy.Orchestrator).
type PublicPortAllowlists interface {
	SetPublicPortAllowlist(ctx context.Context, orgID, instanceID string, ports []core.ServicePublicPort, defaultUDPRateLimit int, closed bool) error
}

// PublicPortCaps reports per-node public port capabilities (*agentsrv.Registry).
type PublicPortCaps interface {
	SupportsPublicUDP(nodeID string) bool
	SupportsPublicTCPForwarder(nodeID string) bool
	SupportsPublicTCPProxyProtocol(nodeID string) bool
}

type publicPortInput struct {
	ID             string   `json:"id,omitempty"`
	ContainerPort  int      `json:"container_port"`
	Protocol       string   `json:"protocol"`
	HostPort       int      `json:"host_port"`
	Mode           string   `json:"mode"`
	AllowCIDRs     []string `json:"allow_cidrs"`
	ProxyProtocol  bool     `json:"proxy_protocol"`
	ListenerNodeID string   `json:"listener_node_id,omitempty"`
	RateLimitPPS   int      `json:"rate_limit_pps,omitempty"`
}

type putPublicPortsReq struct {
	Ports []publicPortInput `json:"ports"`
}

type publicPortView struct {
	ID                 string   `json:"id"`
	ContainerPort      int      `json:"container_port"`
	Protocol           string   `json:"protocol"`
	RequestedPort      int      `json:"requested_port"`
	HostPort           int      `json:"host_port"`
	Mode               string   `json:"mode"`
	AllowCIDRs         []string `json:"allow_cidrs"`
	OpenToAll          bool     `json:"open_to_all"`
	ProxyProtocol      bool     `json:"proxy_protocol"`
	ListenerNodeID     string   `json:"listener_node_id,omitempty"`
	RateLimitPPS       int      `json:"rate_limit_pps,omitempty"`
	Host               string   `json:"host,omitempty"`
	HostSource         string   `json:"host_source,omitempty"`
	Address            string   `json:"address,omitempty"`
	DNSAddress         string   `json:"dns_address,omitempty"`
	State              string   `json:"state"`
	Reason             string   `json:"reason,omitempty"`
	AllowlistEnforced  *bool    `json:"allowlist_enforced,omitempty"`
	AllowlistError     string   `json:"allowlist_error,omitempty"`
	AllowlistErrorCode string   `json:"allowlist_error_code,omitempty"`
}

type publicPortNodeOption struct {
	NodeID            string `json:"node_id"`
	Name              string `json:"name"`
	Region            string `json:"region,omitempty"`
	Host              string `json:"host,omitempty"`
	Ingress           bool   `json:"ingress"`
	ProxyProtocol     bool   `json:"proxy_protocol"`
	ExternalAllowlist bool   `json:"-"`
}

type publicPortClosing struct {
	Protocol string `json:"protocol"`
	HostPort int    `json:"host_port"`
}

type publicPortsResponse struct {
	Available              bool                   `json:"available"`
	UnavailableReason      string                 `json:"unavailable_reason,omitempty"`
	Ports                  []publicPortView       `json:"ports"`
	ClosingPorts           []publicPortClosing    `json:"closing_ports"`
	DNSHost                string                 `json:"dns_host,omitempty"`
	AutoMin                int                    `json:"auto_min"`
	AutoMax                int                    `json:"auto_max"`
	AllowedCustomPorts     string                 `json:"allowed_custom_public_ports"`
	DefaultUDPRateLimitPPS int                    `json:"default_udp_rate_limit_pps"`
	MaxPerService          int                    `json:"max_per_service"`
	OrgUsed                int                    `json:"org_used"`
	OrgLimit               int                    `json:"org_limit"`
	ListenerNodes          []publicPortNodeOption `json:"listener_nodes"`
	RedeployQueued         bool                   `json:"redeploy_queued,omitempty"`
	Warnings               []string               `json:"warnings"`
}

type platformPublicPortsView struct {
	AllowedCustomPorts     string `json:"allowed_custom_public_ports"`
	DefaultUDPRateLimitPPS int    `json:"default_udp_rate_limit_pps"`
	AutoMin                int    `json:"auto_min"`
	AutoMax                int    `json:"auto_max"`
	ReservedPorts          []int  `json:"reserved_ports"`
}

type putPlatformPublicPortsReq struct {
	AllowedCustomPorts     string `json:"allowed_custom_public_ports"`
	DefaultUDPRateLimitPPS int    `json:"default_udp_rate_limit_pps"`
}

func publicPortsAvailable(svc *core.Service) (bool, string) {
	if svc.Platform != "" {
		return false, "platform-managed services cannot expose public TCP/UDP ports"
	}
	if svc.Source.Type == core.SourceDatabase {
		return false, "databases use the dedicated External Access settings under Database Connection"
	}
	if svc.Source.Type == core.SourceWorker {
		return false, "Worker services only serve HTTP and cannot expose raw TCP/UDP ports"
	}
	if svc.Kind == core.ServiceGRPC {
		return false, "gRPC services are routed through Traefik HTTP/2 ingress rather than raw TCP/UDP ports"
	}
	if svc.Kind == core.ServiceKindStatic {
		return false, "static sites are served directly from edge ingress and cannot expose raw TCP/UDP ports"
	}
	return true, ""
}

func (s *server) getPublicPorts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	resp, err := s.buildPublicPortsResponse(ctx, os, svc, false)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) putPublicPorts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if ok, why := publicPortsAvailable(svc); !ok {
		s.writeError(w, r, invalid("ports", why))
		return
	}
	var req putPublicPortsReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(req.Ports) > core.MaxPublicPortsPerService {
		s.writeError(w, r, invalid("ports", fmt.Sprintf("at most %d public ports per service are allowed", core.MaxPublicPortsPerService)))
		return
	}
	if len(req.Ports) > 0 && s.demoRestricted(r) {
		s.writeError(w, r, forbidden("public TCP/UDP ports are disabled in demo mode"))
		return
	}
	env, err := productionEnv(ctx, os, svc.ProjectID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	unlockQuota := lockQuota(os.OrgID())
	var quotaOnce sync.Once
	releaseQuota := func() { quotaOnce.Do(unlockQuota) }
	defer releaseQuota()

	if err := quotaError(s.quotaChecker().CheckPublicPorts(ctx, s.quotaOrg(os), svc.ID, len(req.Ports))); err != nil {
		s.writeError(w, r, err)
		return
	}

	pol := s.externalPolicy()
	settings, err := dbexternal.LoadPublicPortSettings(ctx, s.d.Store.System())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	customRanges, _, err := dbexternal.ParseCustomPortRanges(settings.AllowedCustomPorts, pol)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	oldPorts, err := os.ServicePublicPorts(ctx, svc.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	oldByID := map[string]core.ServicePublicPort{}
	oldByContProto := map[string]core.ServicePublicPort{}
	for _, op := range oldPorts {
		oldByID[op.ID] = op
		oldByContProto[fmt.Sprintf("%s:%d", op.Protocol, op.ContainerPort)] = op
	}

	// Find any existing live production instance (for direct node pin & live allowlist push).
	liveInsts, err := s.liveProdInstances(ctx, os, svc.ID, env.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	directNodeID := dbexternal.DirectNode(oldPorts)
	if directNodeID != "" {
		if _, err := s.d.Store.System().Node(ctx, directNodeID); errors.Is(err, core.ErrNotFound) {
			directNodeID = ""
		} else if err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	if directNodeID == "" && len(liveInsts) > 0 {
		directNodeID = liveInsts[0].NodeID
	}

	forwarderNodes, err := s.publicPortListenerNodes(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	fwdNodeByID := map[string]publicPortNodeOption{}
	for _, fn := range forwarderNodes {
		fwdNodeByID[fn.NodeID] = fn
	}

	next := make([]core.ServicePublicPort, 0, len(req.Ports))
	hasDirect := false
	hasForwarded := false
	hasUDP := false
	seenContProto := map[string]bool{}

	for i, in := range req.Ports {
		field := fmt.Sprintf("ports[%d]", i)
		if in.ContainerPort < 1 || in.ContainerPort > dbexternal.MaxPort {
			s.writeError(w, r, invalid(field+".container_port", "container_port must be between 1 and 65535"))
			return
		}
		proto := core.PublicPortProtocol(in.Protocol)
		if proto == "" {
			proto = core.PublicPortTCP
		}
		if !core.ValidPublicPortProtocol(proto) {
			s.writeError(w, r, invalid(field+".protocol", "protocol must be tcp or udp"))
			return
		}
		mode := core.PublicPortMode(in.Mode)
		if mode == "" {
			if proto == core.PublicPortUDP {
				mode = core.PublicPortDirect
			} else if len(forwarderNodes) > 0 {
				mode = core.PublicPortForwarded
			} else {
				mode = core.PublicPortDirect
			}
		}
		if !core.ValidPublicPortMode(mode) {
			s.writeError(w, r, invalid(field+".mode", "mode must be direct or forwarded"))
			return
		}
		if mode == core.PublicPortForwarded && proto != core.PublicPortTCP {
			s.writeError(w, r, invalid(field+".mode", "UDP ports only support direct mode"))
			return
		}
		if in.ProxyProtocol && mode != core.PublicPortForwarded {
			s.writeError(w, r, invalid(field+".proxy_protocol", "proxy_protocol is only supported in forwarded mode"))
			return
		}
		if in.RateLimitPPS < 0 || in.RateLimitPPS > 10000 {
			s.writeError(w, r, invalid(field+".rate_limit_pps", "rate_limit_pps must be between 0 and 10000"))
			return
		}
		if in.RateLimitPPS > 0 && proto != core.PublicPortUDP {
			s.writeError(w, r, invalid(field+".rate_limit_pps", "rate_limit_pps is only supported for UDP ports"))
			return
		}
		if in.HostPort != 0 {
			if err := pol.AllowedForService(in.HostPort, customRanges); err != nil {
				s.writeError(w, r, publicPortErr(field+".host_port", err))
				return
			}
		}
		cidrs, _, err := dbexternal.ParseCIDRs(in.AllowCIDRs)
		if err != nil {
			s.writeError(w, r, invalid(field+".allow_cidrs", err.Error()))
			return
		}
		cpKey := fmt.Sprintf("%s:%d", proto, in.ContainerPort)
		if seenContProto[cpKey] {
			s.writeError(w, r, invalid(field+".container_port", fmt.Sprintf("duplicate %s container port %d", proto, in.ContainerPort)))
			return
		}
		seenContProto[cpKey] = true

		id := in.ID
		var prevHostPort int
		var prevCreatedAt time.Time
		if prev, ok := oldByID[id]; ok {
			prevHostPort = prev.HostPort
			if prev.ContainerPort == in.ContainerPort && prev.Protocol == proto {
				prevCreatedAt = prev.CreatedAt
			}
		} else {
			id = ids.New("pp")
			if prev, ok := oldByContProto[cpKey]; ok {
				prevCreatedAt = prev.CreatedAt
			}
		}

		listenerNode := in.ListenerNodeID
		if mode == core.PublicPortDirect {
			hasDirect = true
			listenerNode = directNodeID
		} else {
			hasForwarded = true
			if listenerNode == "" {
				if prev, ok := oldByID[in.ID]; ok && prev.Mode == core.PublicPortForwarded && prev.ListenerNodeID != "" {
					if fn, valid := fwdNodeByID[prev.ListenerNodeID]; valid {
						if (!in.ProxyProtocol || fn.ProxyProtocol) && (len(cidrs) == 0 || fn.ExternalAllowlist) {
							listenerNode = prev.ListenerNodeID
						}
					}
				}
			}
			if listenerNode == "" {
				for _, fn := range forwarderNodes {
					if in.ProxyProtocol && !fn.ProxyProtocol {
						continue
					}
					if len(cidrs) > 0 && !fn.ExternalAllowlist {
						continue
					}
					listenerNode = fn.NodeID
					break
				}
			}
			if listenerNode == "" {
				if len(cidrs) > 0 && len(forwarderNodes) > 0 {
					s.writeError(w, r, conflict("no online listener node can enforce allowlist rules for forwarded mode"))
					return
				}
				s.writeError(w, r, conflict("no online node with the L4 TCP forwarder is available for forwarded mode; use direct mode or enable the dataplane forwarder"))
				return
			}
			fn, ok := fwdNodeByID[listenerNode]
			if !ok {
				s.writeError(w, r, conflict("selected listener node is offline or does not support forwarded TCP ports"))
				return
			}
			if in.ProxyProtocol && !fn.ProxyProtocol {
				s.writeError(w, r, conflict("selected listener node does not support PROXY protocol v2; upgrade its agent"))
				return
			}
			if len(cidrs) > 0 && !fn.ExternalAllowlist {
				s.writeError(w, r, conflict("allowlist rules cannot be enforced on the selected listener node"))
				return
			}
		}
		if proto == core.PublicPortUDP {
			hasUDP = true
		}

		next = append(next, core.ServicePublicPort{
			ID:             id,
			ServiceID:      svc.ID,
			ContainerPort:  in.ContainerPort,
			Protocol:       proto,
			RequestedPort:  in.HostPort,
			HostPort:       prevHostPort,
			Mode:           mode,
			AllowCIDRs:     cidrs,
			ProxyProtocol:  in.ProxyProtocol,
			ListenerNodeID: listenerNode,
			RateLimitPPS:   in.RateLimitPPS,
			CreatedAt:      prevCreatedAt,
		})
	}

	if err := directPortExtraConflict("ports", svc, next); err != nil {
		s.writeError(w, r, err)
		return
	}
	// Enforce direct-mode service constraints.
	if hasDirect {
		if svc.Replicas > 1 {
			s.writeError(w, r, invalid("ports", "direct public ports require replicas = 1; switch ports to forwarded mode or reduce replicas to 1"))
			return
		}
		if svc.Autoscale != nil {
			s.writeError(w, r, invalid("ports", "direct public ports cannot be used with autoscaling; switch ports to forwarded mode or disable autoscaling"))
			return
		}
		if directNodeID != "" {
			node, err := s.d.Store.System().Node(ctx, directNodeID)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				s.writeError(w, r, err)
				return
			}
			if node != nil {
				for _, p := range next {
					if p.Mode == core.PublicPortDirect && len(p.AllowCIDRs) > 0 && !node.ExternalAllowlist {
						s.writeError(w, r, conflict("allowlist rules cannot be enforced on the service's node"))
						return
					}
				}
				if hasUDP && s.d.PublicPortCaps != nil && !s.d.PublicPortCaps.SupportsPublicUDP(node.ID) {
					s.writeError(w, r, conflict("the agent on this service's node does not support UDP public ports; upgrade the agent"))
					return
				}
			}
		}
	}

	assigned, err := dbexternal.AssignServicePublicPorts(ctx, s.d.Store, os.OrgID(), svc.ID, next, pol, customRanges)
	releaseQuota()
	if err != nil {
		s.writeError(w, r, publicPortErr("ports", err))
		return
	}

	holds, _ := os.PublicPortHolds(ctx, svc.ID)

	// Determine whether a redeploy is required or live push suffices.
	needsRedeploy := false
	if !dbexternal.SameDirectPorts(oldPorts, assigned) {
		needsRedeploy = true
	}
	// For services without a fixed svc.Port, the primary container port (BackendAddr) is the first
	// TCP public port. Replacing or reordering it changes ContainerPort on the container spec.
	if !needsRedeploy && svc.Port <= 0 && len(liveInsts) > 0 {
		if dbexternal.FirstTCPContainerPort(oldPorts) != dbexternal.FirstTCPContainerPort(assigned) {
			needsRedeploy = true
		}
	}
	// If a forwarded TCP port targets a container port not yet published on running instances, redeploy to publish it.
	if !needsRedeploy && hasForwarded && len(liveInsts) > 0 {
		primaryPort := svc.Port
		if primaryPort <= 0 {
			primaryPort = dbexternal.FirstTCPContainerPort(assigned)
		}
		for _, p := range assigned {
			if p.Mode != core.PublicPortForwarded {
				continue
			}
			for _, inst := range liveInsts {
				if p.ContainerPort == primaryPort {
					if inst.BackendAddr == "" {
						needsRedeploy = true
					}
				} else if inst.ExtraBackends == nil || inst.ExtraBackends[p.ContainerPort] == "" {
					needsRedeploy = true
				}
			}
		}
	}
	// Direct allowlist push is only safe for live instances that actually hold those published
	// direct ports; if a running container has not yet been deployed with them, redeploy instead.
	if !needsRedeploy && dbexternal.HasDirectPorts(assigned) && len(liveInsts) > 0 {
		for _, inst := range liveInsts {
			if inst.NodeID != directNodeID || inst.ContainerID == "" || !instanceHoldsDirectPorts(inst.ID, holds, assigned) {
				needsRedeploy = true
				break
			}
		}
	}

	var allowlistErr error
	// If direct ports stayed identical on a running instance that holds them, push allowlist/rate-limit live.
	if !needsRedeploy && dbexternal.HasDirectPorts(assigned) && len(liveInsts) > 0 && s.d.PublicPortAllowlists != nil {
		for _, inst := range liveInsts {
			if inst.NodeID == directNodeID && inst.ContainerID != "" && instanceHoldsDirectPorts(inst.ID, holds, assigned) {
				if err := s.d.PublicPortAllowlists.SetPublicPortAllowlist(ctx, os.OrgID(), inst.ID, assigned, settings.DefaultUDPRateLimitPPS, false); err != nil {
					allowlistErr = fmt.Errorf("apply direct public port allowlist: %w", err)
					break
				}
			}
		}
	}

	// If direct ports were removed or moved while a container still holds old published ports, close them immediately.
	if needsRedeploy && dbexternal.HasDirectPorts(oldPorts) && len(liveInsts) > 0 && s.d.PublicPortAllowlists != nil {
		for _, inst := range liveInsts {
			if inst.ContainerID != "" && instanceHasAnyHold(inst.ID, holds) {
				_ = s.d.PublicPortAllowlists.SetPublicPortAllowlist(ctx, os.OrgID(), inst.ID, oldPorts, settings.DefaultUDPRateLimitPPS, true)
			}
		}
	}

	redeployQueued := false
	if needsRedeploy && len(liveInsts) > 0 && !svc.Paused {
		if err := s.queuePublicPortsRedeploy(ctx, os, svc, env); err != nil {
			s.log.WarnContext(ctx, "queue redeploy for public ports", "service", svc.ID, "err", err)
		} else {
			redeployQueued = true
		}
	}

	// Always run Phase 2 sync, DNS reconciliation, and audit once AssignServicePublicPorts committed.
	if s.d.PublicTCPProxy != nil && (hasForwarded || dbexternal.HasForwardedPorts(oldPorts)) {
		if err := s.d.PublicTCPProxy.Sync(ctx); err != nil {
			s.log.WarnContext(ctx, "sync public tcp forwarder after save", "service", svc.ID, "err", err)
		}
	}
	if s.d.Certs != nil {
		s.d.Certs.DomainsChanged()
	}

	meta := map[string]any{
		"count":           len(assigned),
		"has_direct":      hasDirect,
		"has_forwarded":   hasForwarded,
		"has_udp":         hasUDP,
		"redeploy_queued": redeployQueued,
	}
	if allowlistErr != nil {
		meta["allowlist_error"] = allowlistErr.Error()
	}
	s.audit(r, os, "service.public_ports", "service:"+svc.ID, meta)

	if allowlistErr != nil {
		s.writeError(w, r, allowlistErr)
		return
	}

	resp, err := s.buildPublicPortsResponse(ctx, os, svc, redeployQueued)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) buildPublicPortsResponse(ctx context.Context, os store.OrgStore, svc *core.Service, redeployQueued bool) (*publicPortsResponse, error) {
	avail, unavailReason := publicPortsAvailable(svc)
	settings, err := dbexternal.LoadPublicPortSettings(ctx, s.d.Store.System())
	if err != nil {
		return nil, err
	}
	org, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	used, err := s.quotaOrg(os).CountOrgPublicPorts(ctx, "")
	if err != nil {
		return nil, err
	}
	limits := s.quotaChecker().LimitsFor(org, core.Org{})
	listenerNodes, err := s.publicPortListenerNodes(ctx)
	if err != nil {
		return nil, err
	}

	resp := &publicPortsResponse{
		Available:              avail,
		UnavailableReason:      unavailReason,
		Ports:                  []publicPortView{},
		ClosingPorts:           []publicPortClosing{},
		AutoMin:                dbexternal.AutoMin,
		AutoMax:                dbexternal.AutoMax,
		AllowedCustomPorts:     settings.AllowedCustomPorts,
		DefaultUDPRateLimitPPS: settings.DefaultUDPRateLimitPPS,
		MaxPerService:          core.MaxPublicPortsPerService,
		OrgUsed:                used,
		OrgLimit:               limits.MaxPublicPorts,
		ListenerNodes:          listenerNodes,
		RedeployQueued:         redeployQueued,
		Warnings:               []string{},
	}
	if s.d.BaseDomain != "" && org.Slug != "" && svc.DNSLabel != "" {
		if h, err := dbexternal.PublicTCPHost(s.d.BaseDomain, org.Slug, svc.DNSLabel); err == nil {
			resp.DNSHost = h
		}
	}

	ports, err := os.ServicePublicPorts(ctx, svc.ID)
	if err != nil {
		return nil, err
	}
	holds, err := os.PublicPortHolds(ctx, svc.ID)
	if err != nil {
		return nil, err
	}

	var fwdStates map[string]publictcp.ListenerState
	if s.d.PublicTCPProxy != nil {
		fwdStates = s.d.PublicTCPProxy.States()
	}

	// Load referenced listener nodes once and select the DNS A-record target node using the
	// exact same rule as deploy.TCPRecordsWanted (first online forwarded node with IPv4, else
	// first online node with IPv4) so dns_address is only populated on ports on that node.
	nodeCache := map[string]*core.Node{}
	loadNode := func(id string) *core.Node {
		if id == "" {
			return nil
		}
		if n, ok := nodeCache[id]; ok {
			return n
		}
		n, err := s.d.Store.System().Node(ctx, id)
		if err != nil {
			nodeCache[id] = nil
			return nil
		}
		nodeCache[id] = n
		return n
	}
	dnsNodeID := ""
	if resp.DNSHost != "" && !svc.Deleting && !svc.Paused {
		for _, p := range ports {
			if p.Mode != core.PublicPortForwarded || p.HostPort <= 0 || p.ListenerNodeID == "" {
				continue
			}
			if n := loadNode(p.ListenerNodeID); n != nil && n.Status == core.NodeOnline && publicPortIPv4(n) != "" {
				dnsNodeID = n.ID
				break
			}
		}
		if dnsNodeID == "" {
			for _, p := range ports {
				if p.HostPort <= 0 || p.ListenerNodeID == "" {
					continue
				}
				if n := loadNode(p.ListenerNodeID); n != nil && n.Status == core.NodeOnline && publicPortIPv4(n) != "" {
					dnsNodeID = n.ID
					break
				}
			}
		}
	}

	anyOpen := false
	anyDirect := false
	activeDirect := map[string]bool{}
	for _, p := range ports {
		_, openToAll, _ := dbexternal.ParseCIDRs(p.AllowCIDRs)
		if openToAll {
			anyOpen = true
		}
		if p.Mode == core.PublicPortDirect {
			anyDirect = true
			activeDirect[fmt.Sprintf("%s:%d", p.Protocol, p.HostPort)] = true
		}
		pv := publicPortView{
			ID:             p.ID,
			ContainerPort:  p.ContainerPort,
			Protocol:       string(p.Protocol),
			RequestedPort:  p.RequestedPort,
			HostPort:       p.HostPort,
			Mode:           string(p.Mode),
			AllowCIDRs:     nonNilStrings(p.AllowCIDRs),
			OpenToAll:      openToAll,
			ProxyProtocol:  p.ProxyProtocol,
			ListenerNodeID: p.ListenerNodeID,
			RateLimitPPS:   p.RateLimitPPS,
			State:          "pending",
		}
		if node := loadNode(p.ListenerNodeID); node != nil {
			host, src := s.externalHost(node)
			pv.Host, pv.HostSource = host, src
			enforced := node.ExternalAllowlist
			pv.AllowlistEnforced = &enforced
			if !enforced {
				pv.AllowlistErrorCode, pv.AllowlistError = allowlistReason(node.ExternalAllowlistError)
			}
		}
		if pv.Host != "" && p.HostPort > 0 {
			pv.Address = fmt.Sprintf("%s:%d", pv.Host, p.HostPort)
		}
		if resp.DNSHost != "" && p.HostPort > 0 && dnsNodeID != "" && p.ListenerNodeID == dnsNodeID {
			pv.DNSAddress = fmt.Sprintf("%s:%d", resp.DNSHost, p.HostPort)
		}
		if p.Mode == core.PublicPortForwarded {
			if st, ok := fwdStates[p.ID]; ok {
				pv.State, pv.Reason = st.State, st.Reason
			}
		} else if p.ListenerNodeID != "" && p.HostPort > 0 {
			pv.State = "active"
		}
		resp.Ports = append(resp.Ports, pv)
	}

	seenClosing := map[string]bool{}
	for _, h := range holds {
		k := fmt.Sprintf("%s:%d", h.Protocol, h.HostPort)
		if !activeDirect[k] && !seenClosing[k] {
			seenClosing[k] = true
			resp.ClosingPorts = append(resp.ClosingPorts, publicPortClosing{
				Protocol: string(h.Protocol),
				HostPort: h.HostPort,
			})
		}
	}
	if len(resp.Ports) > 0 {
		resp.Warnings = append(resp.Warnings, "cloud_firewall", "no_edge_protection")
		if anyOpen {
			resp.Warnings = append(resp.Warnings, "open_to_all")
		}
		if anyDirect {
			resp.Warnings = append(resp.Warnings, "direct_downtime")
		}
	}
	return resp, nil
}

func (s *server) publicPortListenerNodes(ctx context.Context) ([]publicPortNodeOption, error) {
	nodes, err := s.d.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]publicPortNodeOption, 0)
	for _, n := range nodes {
		if n.Status != core.NodeOnline || n.OfflineState != core.NodeInService {
			continue
		}
		if s.d.PublicPortCaps != nil && !s.d.PublicPortCaps.SupportsPublicTCPForwarder(n.ID) {
			continue
		}
		proxyProto := true
		if s.d.PublicPortCaps != nil {
			proxyProto = s.d.PublicPortCaps.SupportsPublicTCPProxyProtocol(n.ID)
		}
		host, _ := s.externalHost(&n)
		out = append(out, publicPortNodeOption{
			NodeID:            n.ID,
			Name:              n.Name,
			Region:            n.Region,
			Host:              host,
			Ingress:           n.Ingress,
			ProxyProtocol:     proxyProto,
			ExternalAllowlist: n.ExternalAllowlist,
		})
	}
	// Prefer ingress nodes first, then by name/id.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Ingress != out[j].Ingress {
			return out[i].Ingress
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].NodeID < out[j].NodeID
	})
	return out, nil
}

func (s *server) liveProdInstances(ctx context.Context, os store.OrgStore, serviceID, envID string) ([]core.Instance, error) {
	insts, err := os.ServiceInstances(ctx, serviceID, envID)
	if err != nil {
		return nil, err
	}
	var out []core.Instance
	for _, i := range insts {
		if i.State == core.InstanceHealthy || i.State == core.InstanceStarting {
			out = append(out, i)
		}
	}
	return out, nil
}

func (s *server) queuePublicPortsRedeploy(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment) error {
	if s.d.Deploys == nil {
		return nil
	}
	d := &core.Deployment{
		ID:            ids.New(ids.Deployment),
		OrgID:         os.OrgID(),
		ProjectID:     svc.ProjectID,
		ServiceID:     svc.ID,
		EnvironmentID: env.ID,
		Status:        core.DeployQueued,
		Trigger:       "config",
		CreatedAt:     s.now(),
	}
	// Preserve the current live image so config changes redeploy quickly without rebuilding.
	if ds, err := os.Deployments(ctx, svc.ID, env.ID, 5); err == nil {
		for _, prev := range ds {
			if prev.Status == core.DeployLive && prev.Image != "" {
				d.Image = prev.Image
				d.CommitSHA = prev.CommitSHA
				break
			}
		}
	}
	if err := os.CreateDeployment(ctx, d); err != nil {
		return err
	}
	s.d.Deploys.Kick()
	return nil
}

func (s *server) getPlatformPublicPorts(w http.ResponseWriter, r *http.Request) {
	settings, err := dbexternal.LoadPublicPortSettings(r.Context(), s.d.Store.System())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, platformPublicPortsView{
		AllowedCustomPorts:     settings.AllowedCustomPorts,
		DefaultUDPRateLimitPPS: settings.DefaultUDPRateLimitPPS,
		AutoMin:                dbexternal.AutoMin,
		AutoMax:                dbexternal.AutoMax,
		ReservedPorts:          dbexternal.Reserved(),
	})
}

func (s *server) putPlatformPublicPorts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req putPlatformPublicPortsReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.DefaultUDPRateLimitPPS < 0 || req.DefaultUDPRateLimitPPS > 10000 {
		s.writeError(w, r, invalid("default_udp_rate_limit_pps", "default_udp_rate_limit_pps must be between 0 and 10000"))
		return
	}
	pol := s.externalPolicy()
	saved, err := dbexternal.SavePublicPortSettings(ctx, s.d.Store.System(), dbexternal.PublicPortSettings{
		AllowedCustomPorts:     req.AllowedCustomPorts,
		DefaultUDPRateLimitPPS: req.DefaultUDPRateLimitPPS,
	}, pol)
	if err != nil {
		s.writeError(w, r, invalid("allowed_custom_public_ports", err.Error()))
		return
	}
	s.auditPlatform(r, "platform.public_ports", map[string]any{
		"allowed_custom_public_ports": saved.AllowedCustomPorts,
		"default_udp_rate_limit_pps":  saved.DefaultUDPRateLimitPPS,
	})
	writeJSON(w, http.StatusOK, platformPublicPortsView{
		AllowedCustomPorts:     saved.AllowedCustomPorts,
		DefaultUDPRateLimitPPS: saved.DefaultUDPRateLimitPPS,
		AutoMin:                dbexternal.AutoMin,
		AutoMax:                dbexternal.AutoMax,
		ReservedPorts:          dbexternal.Reserved(),
	})
}

func instanceHoldsDirectPorts(instID string, holds []core.PublicPortHold, ports []core.ServicePublicPort) bool {
	for _, p := range ports {
		if p.Mode != core.PublicPortDirect || p.HostPort <= 0 {
			continue
		}
		found := false
		for _, h := range holds {
			if h.InstanceID == instID && h.Protocol == p.Protocol && h.HostPort == p.HostPort && h.ContainerPort == p.ContainerPort {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func instanceHasAnyHold(instID string, holds []core.PublicPortHold) bool {
	for _, h := range holds {
		if h.InstanceID == instID {
			return true
		}
	}
	return false
}

func publicPortIPv4(node *core.Node) string {
	if node == nil {
		return ""
	}
	if node.PublicAddress != "" {
		if parsed := net.ParseIP(node.PublicAddress); parsed != nil && parsed.To4() != nil {
			return parsed.To4().String()
		}
		return ""
	}
	if parsed := net.ParseIP(node.PublicIP); parsed != nil && parsed.To4() != nil {
		return parsed.To4().String()
	}
	return ""
}

func publicPortErr(field string, err error) error {
	if errors.Is(err, core.ErrConflict) {
		// Never leak other orgs' IDs or service names in conflict errors.
		return conflict("requested host port is already in use on this node")
	}
	if errors.Is(err, core.ErrInvalid) {
		return invalid(field, err.Error())
	}
	return err
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return slices.Clone(in)
}
