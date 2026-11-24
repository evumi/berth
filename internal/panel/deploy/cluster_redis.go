package deploy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/panel/databases"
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
	// Its container still says replica of the former primary. Recreating it (restartPromoted)
	// would refuse writes for seconds, which HAProxy cannot hold, so the member is marked as
	// promoted instead: a restart of this container starts it as the primary. An agent without
	// mark_promoted, or a project Valkey whose start script predates the mark, gets the restart
	// (otherwise an OOM kill would make it follow the old primary, which is its replica now).
	marked := databases.StartsPromotedInPlace(c.r.svc)
	if marked {
		_, err := c.control(ctx, c.inst[to], "mark_promoted", "", "")
		marked = err == nil
	}
	if !marked {
		if err := c.restartPromoted(ctx, to); err != nil {
			return err
		}
	}
	// FAILOVER already made the old primary a replica of the target; follow also clears a mark
	// it may carry from an earlier in-place promotion. If that fails (after one retry) the mark
	// may stay, and a restart of this container would then start it as a second primary: the
	// step fails rather than moving on to replace it as if it were safely a replica.
	if c.inst[from] != nil {
		_, err := c.control(ctx, c.inst[from], "follow", c.alias(to), "")
		if err != nil {
			_, err = c.control(ctx, c.inst[from], "follow", c.alias(to), "")
		}
		if err != nil {
			c.r.event(ctx, "", fmt.Sprintf("Database member %d could not be repointed at the new primary (%s); a restart of it could start it as a second primary, so the deployment stops here. Deploy again to finish.", from, c.r.red.String(err.Error())))
			return fmt.Errorf("repoint the old primary, member %d: %w", from, err)
		}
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
