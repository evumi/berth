package main

import (
	"context"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/dbingress"
)

// ingressNodes adapts the agent registry to dbingress.Nodes (database external ingress,
// docs/ARCHITECTURE.md §14 "Multi-ingress").
type ingressNodes struct{ reg *agentsrv.Registry }

func (n ingressNodes) Observe(nodeID string) dbingress.Observation {
	o := n.reg.DBIngress(nodeID)
	return dbingress.Observation{Connected: o.Connected, Capable: o.Capable, ConnID: o.ConnID, Status: o.Status, At: o.At}
}

func (n ingressNodes) Record(nodeID string, connID uint64, st *agentpb.DBIngressStatus) {
	n.reg.RecordDBIngress(nodeID, connID, st)
}

func (n ingressNodes) Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	return n.reg.Send(ctx, nodeID, cmd)
}
