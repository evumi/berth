package deploy

import (
	"context"
)

// redisEngine is the Redis clusterEngine. Not implemented yet: deployments of a replicated Redis
// database fail with errEngineMissing.
type redisEngine struct{}

func (redisEngine) joined(context.Context, *cluster, int, bool) error { return errEngineMissing }
func (redisEngine) leaving(context.Context, *cluster, int) error      { return errEngineMissing }
func (redisEngine) hold(context.Context, *cluster) error              { return errEngineMissing }
func (redisEngine) release(context.Context, *cluster) error           { return errEngineMissing }
func (redisEngine) switchover(context.Context, *cluster, int) error   { return errEngineMissing }
