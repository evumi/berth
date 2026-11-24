package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// mongoEngine runs a MongoDB database as one replica set without proxies: clients use the slug
// as a seed and their driver follows the set. The engine keeps the membership in step with the
// members (a joining member is added through the primary, a leaving one is dropped before it
// stops) and moves the primary with replSetStepUp.
//
// Moving members into the deployment regions (cluster_regions.go) or off a node being taken
// offline (offline.go) adds in-region members next to the outside ones, switches the primary
// over and then removes the outside ones, the flow of the other engines. MongoDB's rules for it:
//
//   - a reconfig adds or removes one voter at most (4.4+). Every call here names one change
//     against the set's membership, and rs_sync applies one per reconfig anyway;
//   - a joining member does not vote and cannot be elected until it reached SECONDARY (5.0+
//     newlyAdded), which mongoStatus reports as ready: STARTUP2 and RECOVERING are not, so
//     waitReady keeps the flow from switching to it or removing an outside copy before then;
//   - a reconfig needs the previous config committed, which a primary freshly elected by the
//     switchover has not always done when evacuate asks for the first removal. The agent says
//     only that the client failed, so any rs_sync failure is retried a bounded number of times
//     (rsSyncRetryable);
//   - MongoDB elects by itself, so the recorded primary is read from the set again before a
//     member joins or leaves (reconcileMongoPrimary).
type mongoEngine struct{}

const (
	mongoRetries    = 12
	mongoRetryDelay = 2 * time.Second
)

// rsSyncRetryable reports whether a failed rs_sync is worth running again. The agent never
// forwards the client's stderr (it can quote statements and secrets), so the panel cannot tell
// replSetReconfig's CurrentConfigNotCommittedYet or ConfigurationInProgress (a primary freshly
// elected by a switchover has not majority-committed its config yet) from any other failure:
// the call says only "client exited with status N". rs_sync is declarative (it computes the
// change against the set's current membership), so running it again is safe; the bounded
// retries end a real failure a minute or so later. A timeout (the client ran its whole limit),
// an agent that lacks the operation and a cancelled context are final.
func rsSyncRetryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	msg := err.Error()
	return !strings.Contains(msg, "timed out") && !strings.Contains(msg, "unsupported")
}

// rsSync runs rs_sync on the primary's container with the members the set must have.
func (c *cluster) rsSync(ctx context.Context, p int, members []string) error {
	var err error
	for try := 0; ; try++ {
		if c.inst[p] == nil {
			return fmt.Errorf("the primary (member %d) is not running", p)
		}
		_, err = c.controlMembers(ctx, c.inst[p], "rs_sync", c.alias(p), "", members)
		if err == nil || try >= mongoRetries || !rsSyncRetryable(err) {
			return err
		}
		if serr := c.r.o.cfg.Sleep(ctx, mongoRetryDelay); serr != nil {
			return serr
		}
	}
}

func (mongoEngine) joined(ctx context.Context, c *cluster, m int, _ bool) error {
	p := c.primary()
	if m == p {
		if _, err := c.control(ctx, c.inst[m], "rs_sync", c.alias(m), ""); err != nil {
			return fmt.Errorf("the replica set did not come up: %w", err)
		}
		return nil
	}
	// A long copy (or an election meanwhile) may have moved the primary. Best effort: when the
	// set cannot be read the recorded primary is tried, as before.
	_, _ = c.reconcileMongoPrimary(ctx)
	p = c.primary()
	if c.inst[p] == nil {
		return fmt.Errorf("the primary (member %d) is not running", p)
	}
	if err := c.rsSync(ctx, p, c.aliases()); err != nil {
		return fmt.Errorf("the primary could not add the member to the replica set: %w", err)
	}
	return nil
}

func (mongoEngine) switchNote() string {
	return "drivers see an election and retry writes across it."
}

func (mongoEngine) leaving(ctx context.Context, c *cluster, m int) error {
	_, _ = c.reconcileMongoPrimary(ctx) // see joined
	p := c.primary()
	if p == m {
		// An election gave the member back its primary role: dropping it would step the set down.
		return fmt.Errorf("member %d is the primary of the replica set now; it was not removed", m)
	}
	members := slices.DeleteFunc(c.aliases(), func(a string) bool { return a == c.alias(m) })
	return c.rsSync(ctx, p, members)
}

// The drivers retry writes across the primary's restart, so nothing is held.
func (mongoEngine) hold(context.Context, *cluster) error    { return nil }
func (mongoEngine) release(context.Context, *cluster) error { return nil }

const (
	mongoStepUpTries = 6
	mongoStepUpDelay = 3 * time.Second
)

// switchover asks replica to step up. A failed step-up leaves the old primary in place, so
// there is nothing to undo, and it is tried again a few times: the election fails while the
// member is still a little behind the primary or while the primary has not yet cleared its
// newlyAdded flag (just after the initial sync), and both pass within seconds.
func (mongoEngine) switchover(ctx context.Context, c *cluster, to int) error {
	var err error
	for try := 1; ; try++ {
		var res *agentpb.DatabaseControlResult
		res, err = c.control(ctx, c.inst[to], "promote", "", "")
		if err == nil {
			if res.GetRole() != "primary" {
				return fmt.Errorf("member %d is still %s after the promotion", to, res.GetRole())
			}
			return c.setPrimary(ctx, to)
		}
		if try >= mongoStepUpTries {
			return err
		}
		if serr := c.r.o.cfg.Sleep(ctx, mongoStepUpDelay); serr != nil {
			return serr
		}
	}
}
