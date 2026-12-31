package deploy

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// mysqlEngine: ProxySQL pauses the old primary, so its writer hostgroup is empty and new writes
// wait. The old primary is fenced (read_only, its GTID set is the position), the target is
// promoted once it has replayed that set, and the proxies resume against it. ProxySQL lists
// every possible member slot up front with inactive slots parked OFFLINE_HARD; joined resumes
// new replicas to ONLINE and leaving parks removed replicas back to OFFLINE_HARD.
type mysqlEngine struct{}

// mysqlFollowRetry bounds how long a replaced member on its own data is asked to follow before
// the deployment copies the primary's data to it again.
const mysqlFollowRetry = time.Minute

func (mysqlEngine) joined(ctx context.Context, c *cluster, m int, fresh bool) error {
	inst := c.inst[m]
	if m == c.primary() {
		// An aborted switchover leaves the old primary fenced (read_only is persisted).
		if _, err := c.control(ctx, inst, "promote", "", ""); err != nil {
			return fmt.Errorf("could not make the primary writable: %w", err)
		}
		return nil
	}
	primary := c.alias(c.primary())
	if fresh {
		if _, err := c.control(ctx, inst, "clone", primary, ""); err != nil {
			return fmt.Errorf("could not copy the primary's data: %w", err)
		}
	}
	// A clone restarts the server, so it is briefly unreachable. A replaced member on its old
	// data passes its health check before mysqld takes local connections (seen under gVisor:
	// ~10 s), so it gets a shorter retry too; failing at once made the deployment copy all of
	// the primary's data to it again.
	deadline := c.r.now().Add(memberReadyTimeout)
	if !fresh {
		deadline = c.r.now().Add(mysqlFollowRetry)
	}
	for {
		_, err := c.control(ctx, inst, "follow", primary, "")
		if err == nil {
			if fresh {
				// Pre-provisioned slots beyond BERTH_MYSQL_MEMBERS start OFFLINE_HARD;
				// resume the newly added member on every running proxy so it enters
				// rotation immediately without restarting proxies.
				for _, p := range c.proxyList() {
					if _, rerr := c.control(ctx, p, "proxy_resume", c.alias(m), ""); rerr != nil {
						return fmt.Errorf("could not resume member %d on proxy %s: %w", m, p.ID, rerr)
					}
				}
			}
			return nil
		}
		if !c.r.now().Before(deadline) {
			return fmt.Errorf("could not follow the primary: %w", err)
		}
		if serr := c.r.o.cfg.Sleep(ctx, 2*time.Second); serr != nil {
			return serr
		}
	}
}

// leaving parks a removed replica OFFLINE_HARD on every running proxy so ProxySQL stops
// probing an alias that will no longer exist. Best-effort so older agents without
// proxy_offline never block scale-down.
func (mysqlEngine) leaving(ctx context.Context, c *cluster, m int) error {
	for _, p := range c.proxyList() {
		_, _ = c.control(ctx, p, "proxy_offline", c.alias(m), "")
	}
	return nil
}
func (mysqlEngine) switchNote() string                           { return "the proxies hold queries meanwhile." }

func (mysqlEngine) hold(ctx context.Context, c *cluster) error {
	target := c.alias(c.primary())
	for _, p := range c.proxyList() {
		if _, err := c.control(ctx, p, "proxy_pause", target, ""); err != nil {
			_ = mysqlEngine{}.release(context.WithoutCancel(ctx), c)
			return err
		}
	}
	return nil
}

// release resumes every member on every proxy, the fenced old primary included (it serves
// reads). It carries on past a failing proxy so the others are not left paused.
func (mysqlEngine) release(ctx context.Context, c *cluster) error {
	for _, m := range c.members {
		if m.PromotionPending {
			c.mayBePaused(c.proxyList()...)
			return errors.New("promotion outcome is unknown; proxies remain paused")
		}
	}
	var errs []error
	aliases := c.aliases()
	for _, p := range c.proxyList() {
		for _, a := range aliases {
			if _, err := c.control(ctx, p, "proxy_resume", a, ""); err != nil {
				c.mayBePaused(p)
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (e mysqlEngine) switchover(ctx context.Context, c *cluster, to int) (err error) {
	from := c.primary()
	if err := e.hold(ctx, c); err != nil {
		return fmt.Errorf("the proxies could not pause: %w", err)
	}
	defer func() {
		if rerr := e.release(ctx, c); rerr != nil {
			err = errors.Join(err, fmt.Errorf("the proxies could not resume: %w", rerr))
		}
	}()
	// ProxySQL's read_only monitor moves the target into the writer hostgroup as soon as the
	// promotion makes it writable (read_only is what its monitor checks, and promote clears it
	// without a restart), possibly before the other members follow it or an older agent's
	// restartPromoted ran: writes sent in between were refused. Pausing it too keeps them
	// waiting until release resumes every member.
	for _, p := range c.proxyList() {
		if _, err := c.control(ctx, p, "proxy_pause", c.alias(to), ""); err != nil {
			return fmt.Errorf("the proxies could not pause member %d: %w", to, err)
		}
	}
	if err := c.beginPromotion(ctx, to); err != nil {
		return err
	}
	fence, err := c.control(ctx, c.inst[from], "fence", "", "")
	if err != nil {
		return c.fenceFailed(ctx, from, to, err)
	}
	_, perr := c.control(ctx, c.inst[to], "promote", "", fence.GetPosition())
	if err := c.finishPromotion(ctx, to, perr); err != nil {
		return err
	}
	// Its container still says replica of the former primary. Recreating it (restartPromoted)
	// holds writes for as long as MySQL takes to start (~20 s under gVisor), which most drivers
	// time out on, so the member is marked as promoted instead: a restart of this container
	// starts it as the primary. An agent without mark_promoted gets the restart.
	if _, err := c.control(ctx, c.inst[to], "mark_promoted", "", ""); err != nil {
		if err := c.restartPromoted(ctx, to); err != nil {
			return err
		}
	}
	// The old primary is not repointed here: it is replaced as a replica afterwards.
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
