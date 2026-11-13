package deploy_test

import (
	"testing"

	"github.com/evumi/berth/internal/panel/agentchain"
	"github.com/evumi/berth/internal/panel/config"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/eastwest"
)

// The connection-state regressions run through agentchain.Deploy, the builder cmd/berth-panel
// uses for deploy.Deps.Agents.
func TestProductionChain(t *testing.T) {
	deploy.RunProductionChainTests(t, func(reg eastwest.AgentsInner, ew *eastwest.Manager) deploy.Agents {
		return agentchain.Deploy(reg, agentchain.Managers{EastWest: ew}, config.Agents{})
	})
}
