package deploy

import "context"

// MachineScaler provisions an elastic cloud builder or stateless worker when no online node is available.
type MachineScaler interface {
	EnsureBuilder(ctx context.Context, orgID, deploymentID string, needWorker bool, region string) (release func(outcome string), err error)
	EnsureWorker(ctx context.Context, orgID, deploymentID, region, arch string) (release func(outcome string), err error)
}

// SetMachineScaler attaches an optional cloud machine autoscaler for builders and stateless workers.
func (o *Orchestrator) SetMachineScaler(s MachineScaler) {
	o.machineScaler = s
}

// DrainNodeForMachine satisfies machines.NodeDrainer by cordoning and moving stateless services.
func (o *Orchestrator) DrainNodeForMachine(ctx context.Context, nodeID string) error {
	_, err := o.DrainNode(ctx, nodeID)
	return err
}
