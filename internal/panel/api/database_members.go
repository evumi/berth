package api

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// memberRoles maps member ordinals to their roles for a replicated database (nil for any other
// service). A database not yet deployed as a cluster runs as member 0, the primary.
func memberRoles(ctx context.Context, os store.OrgStore, svc *core.Service, envID string) (map[int]core.DBRole, error) {
	if !hasMembers(svc) {
		return nil, nil
	}
	ms, err := os.DBMembers(ctx, svc.ID, envID)
	if err != nil {
		return nil, err
	}
	roles := map[int]core.DBRole{}
	if len(ms) == 0 {
		roles[0] = core.DBPrimary
	}
	for _, m := range ms {
		roles[m.Ordinal] = m.Role
	}
	return roles, nil
}

// hasMembers: the user-facing replicated databases, and the project D2 database once it has
// replicas (its own service page shows them).
func hasMembers(svc *core.Service) bool {
	return databases.IsCluster(svc) || databases.ReplicatedD2(svc)
}

type dbMemberLive struct {
	Role  string `json:"role"`
	Ready bool   `json:"ready"`
	Lag   int64  `json:"lag"`
}

type dbMemberView struct {
	Ordinal    int         `json:"ordinal"`
	Role       core.DBRole `json:"role"`
	NodeID     string      `json:"node_id"`
	NodeName   string      `json:"node_name"`
	NodeOnline bool        `json:"node_online"`
	InstanceID string      `json:"instance_id,omitempty"`
	// Live is what the member itself reports (nil when it is not running or did not answer).
	Live *dbMemberLive `json:"live"`
}

// lagUnit is what a member's reported replication lag counts.
func lagUnit(kind string) string {
	switch kind {
	case "postgres":
		return "bytes" // WAL received but not yet replayed
	case "mysql", "mongodb":
		return "seconds"
	}
	return ""
}

// memberStatusTimeout bounds asking one member for its replication state.
const memberStatusTimeout = 5 * time.Second

// databaseMembers lists a replicated database's members in an environment with the replication
// state each reports.
func (s *server) databaseMembers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, env, err := s.serviceEnv(ctx, r, os)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !hasMembers(svc) {
		s.writeError(w, r, invalid("service", "only replicated databases (postgres, mysql, redis, mongodb, and a D2 database with replicas) have members"))
		return
	}
	ms, err := os.DBMembers(ctx, svc.ID, env.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	insts, err := os.ServiceInstances(ctx, svc.ID, env.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	running := map[int]*core.Instance{}
	for i := range insts {
		if in := &insts[i]; in.Member != databases.ProxyMember && in.State == core.InstanceHealthy && in.ContainerID != "" {
			running[in.Member] = in
		}
	}
	out := make([]dbMemberView, len(ms))
	var wg sync.WaitGroup
	for i, m := range ms {
		v := dbMemberView{Ordinal: m.Ordinal, Role: m.Role, NodeID: m.NodeID}
		// nodes are platform rows (store.System); only the name and state are shown
		if n, _ := s.d.Store.System().Node(ctx, m.NodeID); n != nil {
			v.NodeName, v.NodeOnline = n.Name, n.Status == core.NodeOnline
		}
		in := running[m.Ordinal]
		if in != nil {
			v.InstanceID = in.ID
		}
		out[i] = v
		if in == nil || s.d.DatabaseAgent == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, memberStatusTimeout)
			defer cancel()
			res, err := s.d.DatabaseAgent.Send(cctx, in.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_DatabaseControl{DatabaseControl: &agentpb.DatabaseControl{
				ContainerId: in.ContainerID, InstanceId: in.ID, OrgId: in.OrgID, ServiceId: in.ServiceID, EnvironmentId: in.EnvironmentID,
				Kind: svc.Source.DatabaseKind, Op: "status",
			}}})
			if err != nil || !res.GetOk() || res.GetDatabaseControl() == nil {
				return
			}
			st := res.GetDatabaseControl()
			out[i].Live = &dbMemberLive{Role: st.GetRole(), Ready: st.GetReady(), Lag: st.GetLag()}
		}()
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, map[string]any{"items": out, "lag_unit": lagUnit(svc.Source.DatabaseKind)})
}
