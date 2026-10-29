package deploy

import (
	"context"
)

// mysqlEngine is the MySQL clusterEngine. Not implemented yet: deployments of a replicated MySQL
// database fail with errEngineMissing.
type mysqlEngine struct{}

func (mysqlEngine) joined(context.Context, *cluster, int, bool) error { return errEngineMissing }
func (mysqlEngine) leaving(context.Context, *cluster, int) error      { return errEngineMissing }
func (mysqlEngine) hold(context.Context, *cluster) error              { return errEngineMissing }
func (mysqlEngine) release(context.Context, *cluster) error           { return errEngineMissing }
func (mysqlEngine) switchover(context.Context, *cluster, int) error   { return errEngineMissing }
