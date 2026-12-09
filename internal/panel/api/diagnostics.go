package api

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/databases"
)

// diagnosticsPerMinute limits GET /instances/{instance}/diagnostics per user: each call makes the
// node's engine take a stats sample and list the processes.
const diagnosticsPerMinute = 20

// instanceDiagnostics answers what the container engine reports about a running instance
// (docs/API.md "Instance diagnostics"): state, image, configured command, mounts, ports,
// memory, CPU and processes, without anything running inside the image. It needs the role that
// may open a terminal in that environment (core.CanOperateTerminal), since the command line and
// the process list show how the application runs. An id of another org is "not found".
func (s *server) instanceDiagnostics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	inst, err := os.Instance(ctx, chi.URLParam(r, "instance"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	o, err := os.Get(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	svc, err := os.Service(ctx, inst.ServiceID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := os.Environment(ctx, inst.EnvironmentID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !terminalAllowed(s.effectiveRole(r, svc.ProjectID), env.Kind, o) {
		s.writeError(w, r, forbidden("your role cannot read instance diagnostics here (the same roles may open a terminal)"))
		return
	}
	// Database proxies are managed infrastructure that may hold shared platform keys.
	if inst.Member == databases.ProxyMember {
		s.writeError(w, r, forbidden("database proxy instances do not support diagnostics"))
		return
	}
	switch inst.State {
	case core.InstanceStarting, core.InstanceHealthy, core.InstanceDraining:
	default:
		s.writeError(w, r, &Error{Status: http.StatusConflict, Code: codeConflict, Message: "the instance is not running"})
		return
	}
	if inst.ContainerID == "" || inst.NodeID == "" {
		s.writeError(w, r, &Error{Status: http.StatusConflict, Code: codeConflict, Message: "the instance is not running"})
		return
	}
	if s.d.Diagnostics == nil {
		s.writeError(w, r, unavailable("instance diagnostics"))
		return
	}
	if ok, wait := s.diags.allow(s.user(r).ID, s.now()); !ok {
		s.writeError(w, r, rateLimited(w, wait, "too many diagnostics requests; wait before retrying"))
		return
	}
	n, err := s.d.Store.System().Node(ctx, inst.NodeID)
	if err != nil || n.Status != core.NodeOnline {
		s.writeError(w, r, &Error{Status: http.StatusServiceUnavailable, Code: "node_offline", Message: "the instance's node is offline"})
		return
	}
	d, err := s.d.Diagnostics.DiagnoseInstance(ctx, inst.NodeID, inst.ID, inst.ContainerID)
	switch {
	case errors.Is(err, core.ErrDiagnosticsUnsupported):
		s.writeError(w, r, &Error{Status: http.StatusNotImplemented, Code: "agent_too_old", Message: "the node's agent is too old to report diagnostics; upgrade the agent on " + n.Name})
		return
	case errors.Is(err, core.ErrDiagnosticsGone):
		s.writeError(w, r, &Error{Status: http.StatusConflict, Code: codeConflict, Message: "the instance's container is not on its node any more"})
		return
	case errors.Is(err, agentsrv.ErrNodeOffline):
		s.writeError(w, r, &Error{Status: http.StatusServiceUnavailable, Code: "node_offline", Message: "the instance's node is offline"})
		return
	case err != nil:
		s.log.WarnContext(ctx, "instance diagnostics", "instance", inst.ID, "node", inst.NodeID, "err", err)
		s.writeError(w, r, &Error{Status: http.StatusBadGateway, Code: codeUnavailable, Message: "the node could not report the instance; check the agent"})
		return
	}
	// Like a terminal session: who looked at which instance, never what it showed.
	s.audit(r, os, "instance.diagnostics", "instance:"+inst.ID, map[string]any{})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, d)
}
