package cron

import (
	"context"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/panel/envsecrets"
	"github.com/evumi/berth/internal/panel/store"
)

// cronSecret is what a vercel.json job sends as Bearer token: a CRON_SECRET variable the user
// set on the service (it is what the app compares with), else the platform's.
func (m *Manager) cronSecret(ctx context.Context, os store.OrgStore, envID, serviceID string) (string, error) {
	if vars, _, err := m.Box.Resolve(ctx, os, envID, serviceID); err == nil && vars[store.SecretCron] != "" {
		return vars[store.SecretCron], nil
	}
	b, err := envsecrets.Get(ctx, m.Box, os, envID, store.SecretCron)
	return string(b), err
}

// AgentsWrapper adds BERTH_SIGNING_SECRET (cron, queues or alarms on) and CRON_SECRET (cron on,
// unless the service sets its own) to every container of the project: instances (RunContainer) and one-off jobs (RunJob).
// Both are redacted from logs. A failure leaves the container without them.
type AgentsWrapper struct {
	Inner   ConnectedAgents
	Manager *Manager
}

// ConnectedAgents is an Agents that also says whether a node is connected (agentsrv.Registry
// under the wrappers); the deploy orchestrator needs the answer passed through.
type ConnectedAgents interface {
	Agents
	Connected(nodeID string) bool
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
func (a AgentsWrapper) Connected(nodeID string) bool { return a.Inner.Connected(nodeID) }

// inject adds the environment's platform secrets (envsecrets.Inject: BERTH_SIGNING_SECRET when
// cron, queues or alarms is on, CRON_SECRET when cron is).
func (m *Manager) inject(ctx context.Context, run *agentpb.RunContainer) *agentpb.RunContainer {
	if m.Box == nil {
		return nil
	}
	return envsecrets.Inject(ctx, m.Store, m.Box, m.log(), run)
}
