package deploy

import (
	"context"
	"fmt"
	"slices"
)

// mongoEngine runs a MongoDB database as one replica set without proxies: clients use the slug
// as a seed and their driver follows the set. The engine keeps the membership in step with the
// members (a joining member is added through the primary, a leaving one is dropped before it
// stops) and moves the primary with replSetStepUp.
type mongoEngine struct{}

func (mongoEngine) joined(ctx context.Context, c *cluster, m int, _ bool) error {
	p := c.primary()
	if m == p {
		if _, err := c.control(ctx, c.inst[m], "rs_sync", c.alias(m), ""); err != nil {
			return fmt.Errorf("the replica set did not come up: %w", err)
		}
		return nil
	}
	if c.inst[p] == nil {
		return fmt.Errorf("the primary (member %d) is not running", p)
	}
	if _, err := c.control(ctx, c.inst[p], "rs_sync", c.alias(p), ""); err != nil {
		return fmt.Errorf("the primary could not add the member to the replica set: %w", err)
	}
	return nil
}

func (mongoEngine) switchNote() string {
	return "drivers see an election and retry writes across it."
}

func (mongoEngine) leaving(ctx context.Context, c *cluster, m int) error {
	p := c.primary()
	if c.inst[p] == nil {
		return fmt.Errorf("the primary (member %d) is not running", p)
	}
	members := slices.DeleteFunc(c.aliases(), func(a string) bool { return a == c.alias(m) })
	_, err := c.controlMembers(ctx, c.inst[p], "rs_sync", c.alias(p), "", members)
	return err
}

// The drivers retry writes across the primary's restart, so nothing is held.
func (mongoEngine) hold(context.Context, *cluster) error    { return nil }
func (mongoEngine) release(context.Context, *cluster) error { return nil }

// switchover asks replica to step up. A failed step-up leaves the old primary in place, so
// there is nothing to undo.
func (mongoEngine) switchover(ctx context.Context, c *cluster, to int) error {
	res, err := c.control(ctx, c.inst[to], "promote", "", "")
	if err != nil {
		return err
	}
	if res.GetRole() != "primary" {
		return fmt.Errorf("member %d is still %s after the promotion", to, res.GetRole())
	}
	return c.setPrimary(ctx, to)
}
