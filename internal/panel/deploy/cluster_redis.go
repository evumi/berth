package deploy

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// redisEngine: the old primary runs FAILOVER, which pauses its writes, lets the target catch up
// and promotes it; the old primary then streams from the target. HAProxy sends clients to the
// member reporting role:master, and so do the agents' forwarders in forwarder mode
// (cluster_forwarder.go: no proxies, forwarderNote), so nothing needs holding or re-pointing.
type redisEngine struct{}

func (redisEngine) joined(context.Context, *cluster, int, bool) error { return nil }
func (redisEngine) leaving(context.Context, *cluster, int) error      { return nil }

// HAProxy cannot hold a TCP session, so the paused write that FAILOVER rejects reaches clients.
func (redisEngine) switchNote() string {
	return "Redis pauses writes until the target has caught up, and a write still waiting when the switch happens is answered READONLY (it was not executed)."
}

// HAProxy cannot hold queries, so a single member's restart is a short blip for clients.
func (redisEngine) hold(context.Context, *cluster) error    { return nil }
func (redisEngine) release(context.Context, *cluster) error { return nil }

func (redisEngine) switchover(ctx context.Context, c *cluster, to int) error {
	from := c.primary()
	if _, err := c.control(ctx, c.inst[from], "handover", c.alias(to), ""); err != nil {
		return err
	}
	// FAILOVER returns at once; the target's role is the only proof that it took over.
	deadline := c.r.now().Add(catchUpTimeout)
	for {
		st, err := c.status(ctx, to)
		if err == nil && st.GetRole() == "primary" {
			break
		}
		if !c.r.now().Before(deadline) {
			return fmt.Errorf("member %d did not become the primary within %s; Redis aborts the failover and the old primary keeps serving", to, catchUpTimeout)
		}
		if err := c.r.o.cfg.Sleep(ctx, 200*time.Millisecond); err != nil {
			return err
		}
	}
	if err := c.setPrimary(ctx, to); err != nil {
		return err
	}
	// Its container still says replica of the former primary (cluster.restartPromoted).
	if err := c.restartPromoted(ctx, to); err != nil {
		return err
	}
	var errs []error
	for _, o := range c.ordinals() {
		if o == to || o == from || c.inst[o] == nil {
			continue
		}
		if _, err := c.control(ctx, c.inst[o], "follow", c.alias(to), ""); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
