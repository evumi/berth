package deploy

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// Holding PostgreSQL's queries (docs/ARCHITECTURE.md §16b "Before a pause"). A PgBouncer PAUSE
// waits for the open transactions of every database behind the proxy and makes all new queries
// wait meanwhile. One transaction that somebody keeps open therefore stops every database of the
// cluster for the whole length of the PAUSE, which then fails. So the proxies are asked first
// what they would wait for, and nothing is paused while the answer is "too long".

const (
	// holdBudget is how long open transactions may make the other queries wait. One already open
	// for longer is not expected to end within the PAUSE.
	holdBudget = 10 * time.Second
	// holdShort: below this a transaction is ordinary traffic.
	holdShort = 2 * time.Second
	// holdWait is how long the check waits for longer transactions to end. Nothing is paused then.
	holdWait = 30 * time.Second
	holdPoll = 2 * time.Second
	// holdPause limits the PAUSE itself, and so how long a transaction that began after the check
	// can make every query wait: the budget and a little for the command.
	holdPause = holdBudget + 2*time.Second
	// resumeTries bounds the attempts to resume a proxy.
	resumeTries = 3
	// askTries: a proxy that fails to answer this often in a row (its node is gone) is no reason
	// to wait for transactions.
	askTries = 3
)

// openTransactionsError refuses a hold before any proxy was paused.
type openTransactionsError struct{ list string }

func (e *openTransactionsError) Error() string {
	return "the database was not paused or restarted, because open transactions would have made every query behind its proxies wait: " + e.list +
		". End them first: stop or pause the service that keeps the transaction open (one that holds a lease or a lock in it has to finish its work and release it), then deploy again. The database keeps running as before"
}

// drainable reports whether a PAUSE sent now can be expected to end within holdBudget, after the
// transactions were watched for watched. A young transaction may be the start of a long one, and
// ordinary traffic always shows young ones, so the first look at any open transaction decides
// nothing: at the next one, whatever was open before is at least holdShort old. Longer ones have
// to be watched for a whole budget before those below it are known to have begun since.
func drainable(acts []core.ProxyActivity, watched time.Duration) bool {
	limit := int64(0)
	switch {
	case watched >= holdBudget:
		limit = int64(holdBudget / time.Second)
	case watched >= holdShort:
		limit = int64(holdShort / time.Second)
	}
	return !hasOlder(acts, limit)
}

// hasOlder reports a transaction at least limit seconds old, or one whose age is hidden.
func hasOlder(acts []core.ProxyActivity, limit int64) bool {
	return slices.ContainsFunc(acts, func(a core.ProxyActivity) bool {
		return a.Hidden > 0 || slices.ContainsFunc(a.Transactions, func(t core.ProxyTransactions) bool { return t.OldestSeconds >= limit })
	})
}

// describeOpen names what blocks a hold: databases, phases, counts and durations only.
func describeOpen(acts []core.ProxyActivity) string {
	type key struct{ db, phase string }
	sum := map[key]core.ProxyTransactions{}
	hidden := 0
	for _, a := range acts {
		hidden += a.Hidden
		for _, t := range a.Transactions {
			if t.OldestSeconds < int64(holdBudget/time.Second) {
				continue
			}
			k := key{t.Database, t.Phase}
			s := sum[k]
			sum[k] = core.ProxyTransactions{Database: t.Database, Phase: t.Phase, Count: s.Count + t.Count, OldestSeconds: max(s.OldestSeconds, t.OldestSeconds)}
		}
	}
	list := make([]core.ProxyTransactions, 0, len(sum))
	for _, t := range sum {
		list = append(list, t)
	}
	slices.SortFunc(list, func(a, b core.ProxyTransactions) int {
		return cmp.Or(cmp.Compare(b.OldestSeconds, a.OldestSeconds), cmp.Compare(a.Database, b.Database), cmp.Compare(a.Phase, b.Phase))
	})
	const most = 5
	var parts []string
	for i, t := range list {
		if i == most {
			parts = append(parts, fmt.Sprintf("%d more", len(list)-most))
			break
		}
		parts = append(parts, fmt.Sprintf("database %q has %d open for up to %s (%s)", t.Database, t.Count, time.Duration(t.OldestSeconds)*time.Second, t.Phase))
	}
	if hidden > 0 {
		parts = append(parts, fmt.Sprintf("the server does not tell how long %d more are open (the database user lacks the right to see it, or track_activities is off)", hidden))
	}
	return strings.Join(parts, "; ")
}

// proxyActivities asks every proxy what a PAUSE would wait for. A proxy that is paused already
// was left so by an operation that could not finish: its clients are waiting now, and whatever
// this check decides must not leave them there, so it is released first. The recorded primary is
// certain here (recoverPrimary settled any pending promotion). A proxy that fails does not keep the
// others from being asked, and released. unsupported collects the agents too old to tell; nil: they
// were named before.
func (c *cluster) proxyActivities(ctx context.Context, unsupported map[string]bool) ([]core.ProxyActivity, error) {
	var acts []core.ProxyActivity
	var errs []error
	for _, p := range c.proxyList() {
		if unsupported[p.ID] {
			continue
		}
		res, err := c.control(ctx, p, "proxy_activity", "", "")
		if err != nil {
			if strings.Contains(err.Error(), "does not support proxy_activity") {
				if unsupported == nil {
					continue
				}
				unsupported[p.ID] = true
				c.r.event(ctx, "", fmt.Sprintf("Warning: the agent on node %s is too old to look for open transactions before the database proxy pauses, so one that stays open can make all queries wait for up to 40 s. Update the agent.", nodeName(c.nodes[p.NodeID])))
				continue
			}
			errs = append(errs, fmt.Errorf("the open transactions behind database proxy %s could not be checked: %w", p.ID, err))
			continue
		}
		var act core.ProxyActivity
		if err := json.Unmarshal([]byte(res.GetPosition()), &act); err != nil {
			errs = append(errs, fmt.Errorf("the open transactions behind database proxy %s could not be checked: unexpected answer", p.ID))
			continue
		}
		if act.Paused {
			if err := c.resumeProxy(context.WithoutCancel(ctx), p); err != nil {
				c.mayBePaused(p)
				errs = append(errs, stillPaused(p, err))
				continue
			}
			c.r.event(ctx, "", fmt.Sprintf("Database proxy %s was still paused by an earlier operation; it was resumed.", p.ID))
		}
		acts = append(acts, act)
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return acts, nil
}

// awaitDrainable returns once a PAUSE can be expected to end within holdBudget. It only reads.
func (c *cluster) awaitDrainable(ctx context.Context) error {
	r := c.r
	began := r.now()
	unsupported := map[string]bool{}
	told, failed := false, 0
	for {
		if err := c.interrupted(); err != nil {
			return err
		}
		acts, err := c.proxyActivities(ctx, unsupported)
		watched := r.now().Sub(began)
		if err == nil && drainable(acts, watched) {
			return nil
		}
		if err != nil {
			if failed++; failed >= askTries || watched >= holdWait {
				return err
			}
		} else if failed = 0; watched >= holdWait {
			return &openTransactionsError{list: describeOpen(acts)}
		}
		if !told && err == nil && hasOlder(acts, int64(holdShort/time.Second)) {
			told = true
			r.event(ctx, "", fmt.Sprintf("Waiting up to %s for open transactions to end before the database proxies pause; queries keep running meanwhile.", holdWait))
		}
		if err := r.o.cfg.Sleep(ctx, holdPoll); err != nil {
			return err
		}
	}
}

// interrupted reports the deployment's own end (a deadline, the service paused or deleted, the
// panel stopping). The steps that change the primary run without its cancellation, but until the
// primary stops there is nothing to finish.
func (c *cluster) interrupted() error {
	if c.wait != nil && c.wait.Err() != nil {
		return context.Cause(c.wait)
	}
	return nil
}

func (pgEngine) hold(ctx context.Context, c *cluster) error {
	proxies := c.proxyList()
	if databases.PostgresPoolMode(c.r.svc) == "session" {
		// A session may hold locks while idle. Disconnect it so the client learns
		// that its locks and session state are gone before the primary changes.
		for i, p := range proxies {
			err := c.interrupted()
			if err == nil {
				i++ // a hold that failed may still be in force
				_, err = c.control(ctx, p, "proxy_kill", "", "")
			}
			if err != nil {
				return errors.Join(err, c.abandonHold(context.WithoutCancel(ctx), proxies[:i]))
			}
		}
		return nil
	}
	if err := c.awaitDrainable(ctx); err != nil {
		return err
	}
	if err := c.interrupted(); err != nil {
		return err
	}
	// All at once: one after another, the clients of the first would wait for every other
	// proxy's transactions as well.
	errs := make([]error, len(proxies))
	var wg sync.WaitGroup
	for i, p := range proxies {
		wg.Go(func() {
			_, errs[i] = c.control(ctx, p, "proxy_pause", "", strconv.Itoa(int(holdPause/time.Second)))
		})
	}
	wg.Wait()
	err := errors.Join(append(errs, c.interrupted())...)
	if err == nil {
		return nil
	}
	resumed := c.abandonHold(context.WithoutCancel(ctx), proxies)
	if resumed == nil && c.interrupted() == nil {
		err = c.explainPause(ctx, err)
	}
	return errors.Join(err, resumed)
}

// explainPause says what a PAUSE that failed was waiting for, once the queries run again.
func (c *cluster) explainPause(ctx context.Context, err error) error {
	acts, aerr := c.proxyActivities(ctx, nil)
	if aerr != nil || !hasOlder(acts, int64(holdBudget/time.Second)) {
		return err
	}
	return fmt.Errorf("a transaction that began after the check kept the proxies from pausing, so the pause was given up after %s and queries run again: %s. Stop or pause the service that keeps it open, then deploy again (%w)", holdPause, describeOpen(acts), err)
}

// abandonHold resumes the proxies of a hold that failed part way: the primary was not touched,
// so all of them serve it again. What stays paused is reported, never only logged.
func (c *cluster) abandonHold(ctx context.Context, tried []*core.Instance) error {
	for _, m := range c.members {
		if m.PromotionPending {
			c.mayBePaused(tried...)
			return errors.New("promotion outcome is unknown; proxies remain paused")
		}
	}
	// All at once: the clients of the others must not wait for a proxy whose node is gone.
	errs := make([]error, len(tried))
	var wg sync.WaitGroup
	for i, p := range tried {
		wg.Go(func() { errs[i] = c.resumeProxy(ctx, p) })
	}
	wg.Wait()
	for i, p := range tried {
		if err := errs[i]; err != nil {
			errs[i] = stillPaused(p, err)
			c.mayBePaused(p)
			c.r.event(ctx, "", fmt.Sprintf("Error: database proxy %s on node %s could not be resumed and may still be paused: queries through it wait. Berth keeps trying, and resumes it once the node answers.", p.ID, nodeName(c.nodes[p.NodeID])))
		}
	}
	return errors.Join(errs...)
}

func stillPaused(p *core.Instance, err error) error {
	return fmt.Errorf("database proxy %s could not be resumed and may still be paused, so queries through it wait: %w", p.ID, err)
}

// resumeProxy points p at the recorded primary and resumes it, trying a few times. A proxy whose
// route could not be written is not resumed: it might lead to another member.
func (c *cluster) resumeProxy(ctx context.Context, p *core.Instance) (err error) {
	for try := range resumeTries {
		if try > 0 {
			if serr := c.r.o.cfg.Sleep(ctx, 2*time.Second); serr != nil {
				return err
			}
		}
		if _, err = c.control(ctx, p, "proxy_primary", c.alias(c.primary()), ""); err != nil {
			continue
		}
		if _, err = c.control(ctx, p, "proxy_resume", "", ""); err == nil {
			return nil
		}
	}
	return err
}

// releaseHeld releases the proxies after the only member restarted. They hold all queries, so a
// failure is retried before it is reported.
func (c *cluster) releaseHeld(ctx context.Context) (err error) {
	for try := range resumeTries {
		if try > 0 {
			if serr := c.r.o.cfg.Sleep(ctx, 2*time.Second); serr != nil {
				return err
			}
		}
		if err = c.eng.release(ctx, c); err == nil {
			return nil
		}
	}
	return err
}
