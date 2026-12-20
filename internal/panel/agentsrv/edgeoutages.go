package agentsrv

import "time"

// EdgeBackendOutage is one period during which an ingress node had no usable backend for a
// host (Heartbeat.edge.backend_outages): it answered the platform 503 page there. Until is
// zero while it lasts.
type EdgeBackendOutage struct {
	NodeID                         string
	ServiceID, EnvironmentID, Host string
	Backends                       int
	Since, Until                   time.Time
	Responses                      int64  // 503 pages answered for lack of a backend
	Reason                         string // connect | timeout | status
}

// EdgeBackendOutages is what the connected ingress nodes last reported: the ongoing outages
// and the ones that ended in the last ten minutes. A node that is not connected, or runs an
// agent that does not report them, contributes nothing; its silence is not "all reachable".
func (r *Registry) EdgeBackendOutages() []EdgeBackendOutage {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []EdgeBackendOutage
	for id, c := range r.conns {
		if c == nil || c.hb == nil {
			continue
		}
		for _, o := range c.hb.GetEdge().GetBackendOutages() {
			if o.GetServiceId() == "" || o.GetSinceUnix() <= 0 {
				continue
			}
			e := EdgeBackendOutage{NodeID: id, ServiceID: o.GetServiceId(), EnvironmentID: o.GetEnvironmentId(), Host: o.GetHost(),
				Backends: int(o.GetBackends()), Since: time.Unix(o.GetSinceUnix(), 0).UTC(), Responses: o.GetNoBackendResponses(), Reason: o.GetReason()}
			if u := o.GetUntilUnix(); u > 0 {
				e.Until = time.Unix(u, 0).UTC()
			}
			out = append(out, e)
		}
	}
	return out
}

// EdgeBackendReporters are the connected nodes whose agent reports backend outages, by id. A
// node that is missing has said nothing: neither that a host is cut off nor that it is back.
func (r *Registry) EdgeBackendReporters() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]bool{}
	for id, c := range r.conns {
		if c != nil && c.hb != nil && c.hb.GetEdge().GetBackendHealth() {
			out[id] = true
		}
	}
	return out
}

