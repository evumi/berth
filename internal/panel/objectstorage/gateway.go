package objectstorage

import (
	"context"
	"net/netip"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// The agent's environment-local S3 gateway (docs/ARCHITECTURE.md "Object storage gateway")
// forwards application requests, unparsed, to storage members: services that accept the keys
// the applications hold. This file says which services those are and where they listen.

// EnvPusher brings agents' config caches of an environment up to date (config.Syncer).
type EnvPusher interface{ EnvChanged(orgID, envID string) }

// memberServiceIDs are the services the write port forwards to, in the order the panel prefers
// them. Today that is the primary only: a standby lags it by about a second, so a write that
// reached it would be refused or lost. A standby holds a different key for every binding, which
// the gateway also translates (EnvStorageKeys), but a read standby is listed apart, for the read
// port only (readMemberIDs). A storage cluster, whose keys are replicated, lists the head and
// every member that joined the Raft configuration (one that has not joined yet, or was removed,
// holds no keys).
func (d *document) memberServiceIDs() []string {
	if d.ServiceID == "" {
		return nil
	}
	out := []string{d.ServiceID}
	if d.Cluster != nil {
		for _, m := range d.Cluster.Members {
			if m.Joined && m.ServiceID != d.ServiceID {
				out = append(out, m.ServiceID)
			}
		}
	}
	return out
}

// EnvStorageMembers lists the members the agent's S3 gateway forwards the environment's
// applications to (config.StorageSource): the healthy instances of the project's storage
// services on online nodes, each with its node and region. bound is false when the environment
// has no active storage binding, so it gets no gateway.
func (m *Manager) EnvStorageMembers(ctx context.Context, orgID, projectID, envID string) (members []*agentpb.EnvStorageMember, bound bool, err error) {
	os := m.Store.Org(orgID)
	env, err := os.Environment(ctx, envID)
	if err != nil {
		return nil, false, err
	}
	if env.ProjectID != projectID {
		return nil, false, core.ErrNotFound
	}
	d, err := load(ctx, os, projectID)
	if err != nil {
		return nil, false, err
	}
	if !d.Enabled {
		return nil, false, nil
	}
	for _, r := range d.Bindings {
		if r.EnvironmentID == envID && r.Status == "active" {
			bound = true
			break
		}
	}
	if !bound {
		return nil, false, nil
	}
	members, err = m.memberAddrs(ctx, os, d, envID)
	return members, true, err
}

func (m *Manager) memberAddrs(ctx context.Context, os store.OrgStore, d *document, envID string) ([]*agentpb.EnvStorageMember, error) {
	var out []*agentpb.EnvStorageMember
	add := func(id string, readOnly bool) error {
		insts, err := os.ServiceInstances(ctx, id, d.SourceEnvironmentID)
		if err != nil {
			return err
		}
		for _, i := range insts {
			if i.State != core.InstanceHealthy || i.Weight <= 0 || i.BackendAddr == "" || i.NodeID == "" {
				continue
			}
			n, err := m.Store.System().Node(ctx, i.NodeID)
			if err != nil || n.Status != core.NodeOnline {
				continue
			}
			ap, err := netip.ParseAddrPort(i.BackendAddr)
			if err != nil || ap.Port() == 0 || ap.Addr().String() != n.BackendIP {
				continue
			}
			out = append(out, &agentpb.EnvStorageMember{Addr: ap.String(), NodeId: n.ID, Region: n.Region, ServiceId: id, ReadOnly: readOnly})
		}
		return nil
	}
	for _, id := range d.memberServiceIDs() {
		if err := add(id, false); err != nil {
			return nil, err
		}
	}
	// Read standbys take reads only: the gateway's write port never forwards to them.
	for _, id := range d.readMemberIDs(envID) {
		if err := add(id, true); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// pushProject tells the agents about every environment of the project: its members changed.
func (m *Manager) pushProject(ctx context.Context, os store.OrgStore, project string) {
	if m.Push == nil {
		return
	}
	envs, err := os.Environments(ctx, project)
	if err != nil {
		return
	}
	for _, e := range envs {
		m.Push.EnvChanged(os.OrgID(), e.ID)
	}
}

func (m *Manager) pushEnv(org, env string) {
	if m.Push != nil {
		m.Push.EnvChanged(org, env)
	}
}

// withInternalEndpoint adds BERTH_S3_INTERNAL_ENDPOINT to a bound application's container when
// the node's agent runs the S3 gateway (Hello.s3_gateway). BERTH_S3_ENDPOINT stays the public
// address: presigned URLs are for browsers, and the signature covers the host.
func (m *Manager) withInternalEndpoint(node string, run *agentpb.RunContainer) *agentpb.RunContainer {
	if m.S3Gateway == nil || run == nil || run.GetEnv()["BERTH_S3_BINDING_ID"] == "" || !m.S3Gateway(node) {
		return run
	}
	c := proto.Clone(run).(*agentpb.RunContainer)
	c.Env[core.EnvS3InternalEndpoint] = core.S3InternalEndpoint()
	if c.Env[core.EnvS3ReadAccessKeyID] != "" && m.S3Keys != nil && m.S3Keys(node) {
		c.Env[core.EnvS3ReadEndpoint] = core.S3ReadInternalEndpoint() // the nearest read standby
	}
	return c
}
