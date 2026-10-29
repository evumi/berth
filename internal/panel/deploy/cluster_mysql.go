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
// every possible member up front, so a member joining or leaving needs no proxy change.
type mysqlEngine struct{}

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
	// A clone restarts the server, so it is briefly unreachable.
	deadline := c.r.now().Add(memberReadyTimeout)
	for {
		_, err := c.control(ctx, inst, "follow", primary, "")
		if err == nil {
			return nil
		}
		if !fresh || !c.r.now().Before(deadline) {
			return fmt.Errorf("could not follow the primary: %w", err)
		}
		if serr := c.r.o.cfg.Sleep(ctx, 2*time.Second); serr != nil {
			return serr
		}
	}
}

func (mysqlEngine) leaving(context.Context, *cluster, int) error { return nil }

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
	var errs []error
	aliases := c.aliases()
	for _, p := range c.proxyList() {
		for _, a := range aliases {
			if _, err := c.control(ctx, p, "proxy_resume", a, ""); err != nil {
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
	fence, err := c.control(ctx, c.inst[from], "fence", "", "")
	if err != nil {
		return err
	}
	// abort makes the old primary writable again; the target is not promoted.
	abort := func(cause error) error {
		c.r.event(ctx, "", fmt.Sprintf("Switchover aborted (%s); member %d takes writes again.", c.r.red.String(cause.Error()), from))
		if _, aerr := c.control(ctx, c.inst[from], "promote", "", ""); aerr != nil {
			return errors.Join(cause, fmt.Errorf("member %d could not be made writable again: %w", from, aerr))
		}
		return cause
	}
	res, err := c.control(ctx, c.inst[to], "promote", "", fence.GetPosition())
	if err != nil {
		return abort(err)
	}
	if res.GetRole() != "primary" {
		return abort(fmt.Errorf("member %d is still %s after the promotion", to, res.GetRole()))
	}
	if err := c.setPrimary(ctx, to); err != nil {
		return err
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
