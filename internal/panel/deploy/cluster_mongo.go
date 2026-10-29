package deploy

import (
	"context"
)

// mongoEngine is the MongoDB clusterEngine. Not implemented yet: deployments of a replicated MongoDB
// database fail with errEngineMissing.
type mongoEngine struct{}

func (mongoEngine) joined(context.Context, *cluster, int, bool) error { return errEngineMissing }
func (mongoEngine) leaving(context.Context, *cluster, int) error      { return errEngineMissing }
func (mongoEngine) hold(context.Context, *cluster) error              { return errEngineMissing }
func (mongoEngine) release(context.Context, *cluster) error           { return errEngineMissing }
func (mongoEngine) switchover(context.Context, *cluster, int) error   { return errEngineMissing }
