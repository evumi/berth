// Package agentchain builds the deploy orchestrator's agent connection: the agent registry under
// the wrappers that add platform configuration to containers. cmd/berth-panel and the deploy
// tests share it, so the tests exercise the production wrapper order.
package agentchain

import (
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/panel/config"
	"github.com/evumi/berth/internal/panel/cron"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/eastwest"
	"github.com/evumi/berth/internal/panel/objectstorage"
)

// Managers are the wrappers' dependencies; a nil one leaves its wrapper passing commands through.
type Managers struct {
	EastWest      *eastwest.Manager
	ObjectStorage *objectstorage.Manager
	Cron          *cron.Manager
	Capabilities  *capabilities.Manager
}

// Deploy wraps reg (agentsrv.Registry) as config → capabilities → cron → objectstorage →
// eastwest. outer carries config.Agents' own settings; its Inner is replaced. Every layer
// passes Connected through: the orchestrator's failover, cleanup and Redis forwarder decisions
// depend on it (2026-11-13: a dropped Connected made every node look connected).
func Deploy(reg eastwest.AgentsInner, m Managers, outer config.Agents) deploy.Agents {
	outer.Inner = capabilities.Agents{
		Manager: m.Capabilities,
		Inner: cron.AgentsWrapper{
			Manager: m.Cron,
			Inner: objectstorage.Agents{
				Manager: m.ObjectStorage,
				Inner:   eastwest.Agents{Inner: reg, EW: m.EastWest},
			},
		},
	}
	return outer
}
