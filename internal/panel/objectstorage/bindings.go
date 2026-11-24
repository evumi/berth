package objectstorage

import (
	"context"
	"errors"
	"maps"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/duckdb"
	"github.com/evumi/berth/internal/panel/ids"
	"google.golang.org/protobuf/proto"
)

func (m *Manager) Bind(ctx context.Context, org, project, env string, in BindingInput, by string) (*Binding, error) {
	if in.Permission != "read" && in.Permission != "write" {
		return nil, invalid("permission", "Choose read or write permission.")
	}
	unlock := m.lock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		return nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, err
	}
	if err = enabled(d); err != nil {
		return nil, err
	}
	if err := validateOwner(ctx, os, project, d.OwnerServiceID); err != nil {
		return nil, err
	}
	b, err := bucket(d, e.ID, in.Bucket)
	if err != nil {
		return nil, err
	}
	if err := validateOwner(ctx, os, project, b.OwnerServiceID); err != nil {
		return nil, err
	}
	svc, err := os.Service(ctx, in.ServiceID)
	if err != nil {
		return nil, err
	}
	if svc.Deleting || svc.ProjectID != project || svc.Platform != "" || svc.ID == d.ServiceID {
		return nil, core.ErrNotFound
	}
	for _, x := range d.Bindings {
		if x.EnvironmentID == e.ID && x.ServiceID == svc.ID && x.Status != "revoked" {
			if x.Bucket == b.ID && x.Permission == in.Permission {
				return &x.Binding, nil
			}
			return nil, invalid("service_id", "Unbind this application's existing storage before changing its bucket or permissions.")
		}
	}
	c, err := m.primary(ctx, os, d)
	if err != nil {
		return nil, err
	}
	id := ids.New("sbind")
	r := bindingRecord{Binding: Binding{Locked: false, ID: id, ServiceID: svc.ID, EnvironmentID: e.ID, Bucket: b.ID, Permission: in.Permission, Status: "active", CreatedAt: m.now()}, User: id, Policy: id}
	cred, err := c.Grant(ctx, r.User, r.Policy, b.Name, r.Permission)
	if err != nil {
		return nil, upstreamError(err)
	}
	r.Secret, err = m.seal(ctx, org, project+"/binding/"+id, cred)
	if err != nil {
		_ = c.Revoke(context.WithoutCancel(ctx), r.User, r.Policy, cred.AccessKey)
		return nil, err
	}
	if hasReadStandby(d) {
		// Read standbys exist: the application starts with its read key on the primary.
		key, err := m.grantRead(ctx, org, d, &r, c, d.ServiceID)
		if err != nil {
			_ = m.revokeBinding(context.WithoutCancel(ctx), org, c, &r)
			return nil, err
		}
		r.ReadKey = &key
		if m.verifyReadKey(ctx, os, d, &r, d.ServiceID, key) == nil {
			r.setReadVerified(d.ServiceID, true)
		}
	}
	d.Bindings = append(d.Bindings, r)
	if err = m.save(ctx, os, p.ID, d); err != nil {
		_ = c.Revoke(context.WithoutCancel(ctx), r.User, r.Policy, cred.AccessKey)
		return nil, err
	}
	if err = m.ensureDomain(ctx, org, os, p, e, d); err != nil {
		return nil, err
	}
	m.pushEnv(org, e.ID) // the environment gets its gateway
	return &r.Binding, nil
}
func (m *Manager) Unbind(ctx context.Context, org, project, env, id string) error {
	unlock := m.lock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		return err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return err
	}
	for i := range d.Bindings {
		r := &d.Bindings[i]
		if r.ID != id || r.EnvironmentID != e.ID {
			continue
		}
		if r.Status == "revoked" {
			return nil
		}
		c, err := m.primary(ctx, os, d)
		if err != nil {
			return err
		}
		if err = m.revokeBinding(ctx, org, c, r); err != nil {
			return err
		}
		r.Status = "revoked"
		if err := m.save(ctx, os, p.ID, d); err != nil {
			return err
		}
		m.pushEnv(org, e.ID) // and loses it with the last binding
		return nil
	}
	return core.ErrNotFound
}

type AgentsInner interface {
	Send(context.Context, string, *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	Subscribe(string) (<-chan *agentpb.LogChunk, func())
	Connected(string) bool
}

// Agents injects reserved runtime variables without making them ordinary readable variables
// or copying production credentials into previews. Sources use only their own admin secret.
type Agents struct {
	Inner   AgentsInner
	Manager *Manager
}

func (a Agents) Subscribe(id string) (<-chan *agentpb.LogChunk, func()) { return a.Inner.Subscribe(id) }

// Connected passes the registry's answer through (see config.Agents).
func (a Agents) Connected(node string) bool { return a.Inner.Connected(node) }
func (a Agents) Send(ctx context.Context, node string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if a.Manager == nil {
		return a.Inner.Send(ctx, node, cmd)
	}
	if r := cmd.GetRun(); r != nil {
		v, err := a.Manager.PrepareRun(ctx, r)
		if err != nil {
			return nil, err
		}
		if v != nil {
			cmd = proto.Clone(cmd).(*agentpb.PanelMessage)
			cmd.Cmd = &agentpb.PanelMessage_Run{Run: a.Manager.withInternalEndpoint(node, v)}
		}
	}
	if j := cmd.GetRunJob(); j != nil && j.GetContainer() != nil {
		v, err := a.Manager.PrepareRun(ctx, j.GetContainer())
		if err != nil {
			return nil, err
		}
		if v != nil {
			cmd = proto.Clone(cmd).(*agentpb.PanelMessage)
			cmd.GetRunJob().Container = a.Manager.withInternalEndpoint(node, v)
		}
	}
	return a.Inner.Send(ctx, node, cmd)
}
func (m *Manager) PrepareRun(ctx context.Context, run *agentpb.RunContainer) (*agentpb.RunContainer, error) {
	expectedBinding := run.GetEnv()["BERTH_S3_BINDING_ID"]
	missing := func() (*agentpb.RunContainer, error) {
		if expectedBinding != "" || run.GetEnv()[duckdb.BindingKey] != "" {
			return nil, errors.New("storage binding changed or was revoked before deployment")
		}
		return nil, nil
	}
	l := run.GetLabels()
	org, svcID, envID := l["berth.org"], l["berth.service"], l["berth.env"]
	if org == "" || svcID == "" || envID == "" {
		return missing()
	}
	os := m.Store.Org(org)
	svc, err := os.Service(ctx, svcID)
	if err != nil {
		return nil, err
	}
	unlock := m.lock(org, svc.ProjectID)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, svc.ProjectID, envID)
	if err != nil {
		return nil, err
	}
	if l["berth.project"] != "" && l["berth.project"] != p.ID {
		return nil, core.ErrNotFound
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, err
	}
	if d.ServiceID == "" {
		if svc.Platform == Platform {
			return nil, unavailable()
		}
		return missing()
	}
	var c credential
	admin := false
	// The cluster a migration builds and the archive a switch left are storage setups of their
	// own, with their own keys; src is the one the service belongs to.
	src := d
	if !ownsService(d, svcID) {
		for _, side := range d.sideDocs() {
			if ownsService(side, svcID) {
				src = side
				break
			}
		}
	}
	if svcID == src.ServiceID && src.Mode == "managed" && e.ID == d.SourceEnvironmentID {
		c, err = m.open(ctx, org, src.Admin)
		admin = true
	}
	for _, r := range d.Replicas {
		if r.ServiceID == svcID && r.Mode == "node" && e.ID == d.SourceEnvironmentID {
			c, err = m.open(ctx, org, r.Secret)
			admin = true
		}
	}
	for _, s := range src.Standbys {
		if s.ServiceID == svcID && d.Mode == "managed" && e.ID == d.SourceEnvironmentID {
			c, err = m.open(ctx, org, s.Admin)
			admin = true
		}
	}
	// A cluster member runs with the cluster's one administrator key and its cluster settings.
	var member *memberRecord
	if src.Cluster != nil && d.Mode == "managed" && e.ID == d.SourceEnvironmentID {
		if member = src.Cluster.member(svcID); member != nil {
			c, err = m.open(ctx, org, src.Admin)
			admin = true
		}
	}
	if err != nil {
		return nil, err
	}
	if admin {
		v := proto.Clone(run).(*agentpb.RunContainer)
		if v.Env == nil {
			v.Env = map[string]string{}
		}
		if svcID == src.ServiceID && len(src.Standbys) > 0 {
			peers, redact, err := m.peerEnv(ctx, os, src)
			if err != nil {
				return nil, err
			}
			maps.Copy(v.Env, peers)
			v.Redact = append(v.Redact, redact...)
		}
		if member != nil {
			env, redact, err := m.clusterEnv(ctx, os, src, member)
			if err != nil {
				return nil, err
			}
			maps.Copy(v.Env, env)
			v.Redact = append(v.Redact, redact...)
			// The service keeps the script it was created with; this panel's script must run, or a
			// member formed by an older panel ignores settings it now passes (peer_apis). The
			// image's entrypoint is vaults3 itself, which would take the script as ignored
			// arguments and start from the default config, so the command replaces it.
			if len(v.Command) == 4 && v.Command[3] == core.StorageClusterArg {
				v.Command = ClusterMemberCommand()
				v.ExecCommand = true
			}
		}
		v.Env["VAULTS3_ACCESS_KEY"] = c.AccessKey
		v.Env["VAULTS3_SECRET_KEY"] = c.SecretKey
		v.Env["VAULTS3_DATA_DIR"] = "/data"
		v.Env["VAULTS3_METADATA_DIR"] = "/metadata"
		v.Redact = append(v.Redact, c.SecretKey, c.AccessKey)
		return v, nil
	}
	if svc.Platform == Platform {
		return nil, unavailable()
	}
	if svc.Platform != "" {
		return missing()
	}
	if !d.Enabled {
		return missing()
	}
	for _, r := range d.Bindings {
		if r.ServiceID != svc.ID || r.EnvironmentID != e.ID || r.Status != "active" {
			continue
		}
		if expectedBinding != "" && expectedBinding != r.ID {
			return nil, errors.New("storage binding changed before deployment")
		}
		b, err := bucket(d, e.ID, r.Bucket)
		if err != nil {
			return nil, err
		}
		c, err := m.open(ctx, org, r.Secret)
		if err != nil {
			return nil, err
		}
		host, err := m.endpointHost(ctx, os, d)
		if err != nil {
			return nil, err
		}
		if host == "" {
			return nil, errors.New("storage endpoint is not configured")
		}
		v := proto.Clone(run).(*agentpb.RunContainer)
		if v.Env == nil {
			v.Env = map[string]string{}
		}
		maps.Copy(v.Env, map[string]string{"BERTH_S3_BINDING_ID": r.ID, "BERTH_S3_PERMISSION": r.Permission, "BERTH_S3_ENDPOINT": "https://" + host, "BERTH_S3_REGION": Region, "BERTH_S3_BUCKET": b.Name, "BERTH_S3_ACCESS_KEY_ID": c.AccessKey, "BERTH_S3_SECRET_ACCESS_KEY": c.SecretKey, "BERTH_S3_FORCE_PATH_STYLE": "true"})
		v.Redact = append(v.Redact, c.AccessKey, c.SecretKey)
		if r.ReadKey != nil && r.readVerified(d.ServiceID) {
			// The read credential, with the public address as its endpoint; a node whose agent
			// runs the gateway replaces the address (withInternalEndpoint).
			rc, err := m.open(ctx, org, *r.ReadKey)
			if err != nil {
				return nil, err
			}
			maps.Copy(v.Env, map[string]string{core.EnvS3ReadEndpoint: "https://" + host, core.EnvS3ReadAccessKeyID: rc.AccessKey, core.EnvS3ReadSecretAccessKey: rc.SecretKey})
			v.Redact = append(v.Redact, rc.AccessKey, rc.SecretKey)
		}
		if svc.DuckDB != nil && svc.DuckDB.Storage == core.DuckDBStorageR2 {
			// Bucket scope may be shared across previews, while each deployment keeps its own data prefix.
			deploymentEnv, err := os.Environment(ctx, envID)
			if err != nil {
				return nil, err
			}
			configured, _, err := duckdb.Env(svc.DuckDB, deploymentEnv, v.Env)
			if err != nil {
				return nil, err
			}
			maps.Copy(v.Env, configured)
		}
		return v, nil
	}
	return missing()
}
