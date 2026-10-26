package cron

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// secret returns the environment's platform secret name, creating it on first use (32 random
// bytes, hex). Concurrent first uses agree on one value (CreatePlatformSecret keeps the first).
func (m *Manager) secret(ctx context.Context, os store.OrgStore, envID, name string) ([]byte, error) {
	p, err := os.PlatformSecret(ctx, envID, name)
	if errors.Is(err, core.ErrNotFound) {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		v := []byte(hex.EncodeToString(b))
		c, n, serr := m.Box.SealOrgSecret(ctx, os.OrgID(), SecretPurpose, envID+"/"+name, v)
		if serr != nil {
			return nil, serr
		}
		p, err = os.CreatePlatformSecret(ctx, &store.PlatformSecret{EnvironmentID: envID, Name: name, Cipher: c, Nonce: n, CreatedAt: m.now()})
	}
	if err != nil {
		return nil, err
	}
	return m.Box.OpenOrgSecret(ctx, os.OrgID(), SecretPurpose, envID+"/"+name, p.Cipher, p.Nonce)
}

// cronSecret is what a vercel.json job sends as Bearer token: a CRON_SECRET variable the user
// set on the service (it is what the app compares with), else the platform's.
func (m *Manager) cronSecret(ctx context.Context, os store.OrgStore, envID, serviceID string) (string, error) {
	if vars, _, err := m.Box.Resolve(ctx, os, envID, serviceID); err == nil && vars[store.SecretCron] != "" {
		return vars[store.SecretCron], nil
	}
	b, err := m.secret(ctx, os, envID, store.SecretCron)
	return string(b), err
}

// AgentsWrapper adds BERTH_SIGNING_SECRET and CRON_SECRET (unless the service sets its own) to
// every container of a project with cron on: instances (RunContainer) and one-off jobs (RunJob).
// Both are redacted from logs. A failure leaves the container without them.
type AgentsWrapper struct {
	Inner   Agents
	Manager *Manager
}

func (a AgentsWrapper) Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if a.Manager != nil {
		if run := cmd.GetRun(); run != nil {
			if c := a.Manager.inject(ctx, run); c != nil {
				cmd = &agentpb.PanelMessage{RequestId: cmd.GetRequestId(), Cmd: &agentpb.PanelMessage_Run{Run: c}}
			}
		}
		if job := cmd.GetRunJob(); job.GetContainer() != nil {
			if c := a.Manager.inject(ctx, job.GetContainer()); c != nil {
				j := proto.Clone(job).(*agentpb.RunJob)
				j.Container = c
				cmd = &agentpb.PanelMessage{RequestId: cmd.GetRequestId(), Cmd: &agentpb.PanelMessage_RunJob{RunJob: j}}
			}
		}
	}
	return a.Inner.Send(ctx, nodeID, cmd)
}

func (a AgentsWrapper) Subscribe(streamID string) (<-chan *agentpb.LogChunk, func()) {
	return a.Inner.Subscribe(streamID)
}

// Connected passes the inner layer's answer through (see eastwest.Agents).
func (a AgentsWrapper) Connected(nodeID string) bool {
	if c, ok := a.Inner.(interface{ Connected(string) bool }); ok {
		return c.Connected(nodeID)
	}
	return true
}

func (m *Manager) inject(ctx context.Context, run *agentpb.RunContainer) *agentpb.RunContainer {
	l := run.GetLabels()
	org, envID, svcID := l["berth.org"], l["berth.env"], l["berth.service"]
	if org == "" || envID == "" || svcID == "" || m.Box == nil {
		return nil
	}
	os := m.Store.Org(org)
	svc, err := os.Service(ctx, svcID)
	if err != nil || svc.Platform != "" {
		return nil
	}
	caps, err := os.ProjectCapabilities(ctx, svc.ProjectID)
	if err != nil || !slices.Contains(caps, core.CapabilityCron) {
		return nil
	}
	sign, err := m.secret(ctx, os, envID, store.SecretSigning)
	if err != nil {
		m.log().Warn("cron signing secret for a new container", "environment", envID, "err", err)
		return nil
	}
	c := proto.Clone(run).(*agentpb.RunContainer)
	if c.Env == nil {
		c.Env = map[string]string{}
	}
	c.Env[store.SecretSigning] = string(sign)
	c.Redact = append(c.Redact, string(sign))
	if _, own := c.Env[store.SecretCron]; !own {
		if cs, err := m.secret(ctx, os, envID, store.SecretCron); err == nil {
			c.Env[store.SecretCron] = string(cs)
			c.Redact = append(c.Redact, string(cs))
		}
	}
	return c
}
