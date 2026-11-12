package deploy

import (
	"context"
	"errors"
	"fmt"

	"github.com/evumi/berth/internal/core"
)

func (c *cluster) beginPromotion(ctx context.Context, to int) error {
	m := c.members[to]
	m.PromotionPending = true
	return c.r.os.PutDBMember(ctx, m)
}

func (c *cluster) finishPromotion(ctx context.Context, to int, cause error) error {
	st, err := c.status(ctx, to)
	if err != nil || st.GetRole() != "primary" || !st.GetReady() {
		return errors.Join(cause, err, fmt.Errorf("member %d promotion is unresolved; the former primary remains fenced", to))
	}
	if err := c.setPrimary(ctx, to); err != nil {
		return err
	}
	c.members[to].PromotionPending = false
	return nil
}

// recoverPrimary runs before replacing anything: an autonomous election or lost promotion
// reply must not make the actual primary look like a disposable replica.
func (c *cluster) recoverPrimary(ctx context.Context) error {
	for _, o := range c.ordinals() {
		if c.members[o].PromotionPending {
			if c.kind == "libsql" && c.inst[o] == nil && o != c.primary() {
				// A switchover stopped between the target's stop and its start: the target never
				// ran as the primary, and the recorded primary holds every write it fenced at.
				// Dropping the claim lets this deployment start the recorded primary again.
				c.members[o].PromotionPending = false
				if err := c.r.os.PutDBMember(ctx, c.members[o]); err != nil {
					return err
				}
				c.r.event(ctx, "", fmt.Sprintf("An interrupted switchover to database member %d is abandoned; member %d stays the primary.", o, c.primary()))
				continue
			}
			if err := c.finishPromotion(ctx, o, nil); err != nil {
				return err
			}
			// Promoted in place by the interrupted switchover: its container still says replica.
			if c.inst[o] != nil && (c.kind == "postgres" || c.kind == "mysql" || c.kind == "redis") {
				if err := c.restartPromoted(ctx, o); err != nil {
					return err
				}
			}
		}
	}
	if len(c.members) == 0 {
		return nil
	}
	if c.kind == "mongodb" {
		actual := -1
		for _, o := range c.ordinals() {
			if c.inst[o] == nil {
				continue
			}
			st, err := c.status(ctx, o)
			if err != nil {
				return fmt.Errorf("cannot establish MongoDB election state: %w", err)
			}
			if st.GetRole() == "primary" && st.GetReady() {
				if actual >= 0 {
					return errors.New("multiple MongoDB primaries reported; refusing deployment")
				}
				actual = o
			}
		}
		if actual >= 0 {
			if actual != c.primary() {
				return c.setPrimary(ctx, actual)
			}
			return nil
		}
		if len(c.members) > 1 {
			return errors.New("MongoDB has no confirmed primary; wait for an election before deploying")
		}
	}
	p := c.primary()
	if p < 0 {
		return nil
	}
	if c.inst[p] != nil {
		if c.kind == "libsql" {
			return c.libsqlRecover(ctx, p)
		}
		if c.kind != "mysql" {
			return nil
		}
		st, err := c.status(ctx, p)
		if err != nil {
			return err
		}
		if st.GetRole() == "primary" && st.GetReady() {
			return nil
		}
		// A restarted MySQL primary starts read-only. Check every peer before reopening it.
		for _, o := range c.ordinals() {
			if o == p || c.inst[o] == nil {
				continue
			}
			peer, err := c.status(ctx, o)
			if err != nil {
				return err
			}
			if peer.GetRole() == "primary" {
				return errors.New("another MySQL member is writable; refusing primary recovery")
			}
		}
		return c.eng.joined(ctx, c, p, false)
	}
	// Refuse to revive a stale primary if another running member claims primary.
	for _, o := range c.ordinals() {
		if o == p || c.inst[o] == nil {
			continue
		}
		st, err := c.status(ctx, o)
		if err != nil {
			return fmt.Errorf("cannot safely recover the primary: %w", err)
		}
		if st.GetRole() == "primary" {
			return errors.New("another member reports primary without a recorded switchover; refusing to revive the old primary")
		}
	}
	if c.members[p].Role != core.DBPrimary {
		return errors.New("no primary member to recover")
	}
	return c.startMember(ctx, p, false)
}
