package deploy

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// ---------- libSQL (D2) ----------

// libsqlEngine: sqld has no way to change a running member's role, so a switchover fences the
// primary (writes, including those the replicas forward, are refused), waits until the target
// has the primary's last frame, and restarts the target as the primary on its own data. The
// other replicas are restarted to follow it; the old primary is replaced as a replica.
type libsqlEngine struct{}

func (libsqlEngine) joined(context.Context, *cluster, int, bool) error { return nil }
func (libsqlEngine) leaving(context.Context, *cluster, int) error      { return nil }

// No proxy holds queries: a single member's restart is a short outage.
func (libsqlEngine) hold(context.Context, *cluster) error    { return nil }
func (libsqlEngine) release(context.Context, *cluster) error { return nil }

func (libsqlEngine) switchNote() string {
	return "writes are refused from the moment the primary is fenced until the replica runs as the primary (a few seconds); reads keep working on the replicas."
}

func (e libsqlEngine) switchover(ctx context.Context, c *cluster, to int) error {
	from := c.primary()
	if err := c.beginPromotion(ctx, to); err != nil {
		return err
	}
	unpend := func(cause error) error {
		c.members[to].PromotionPending = false
		return errors.Join(cause, c.r.os.PutDBMember(ctx, c.members[to]))
	}
	fence, err := c.control(ctx, c.inst[from], "fence", "", "")
	if err != nil {
		return unpend(err)
	}
	if err := e.catchUp(ctx, c, to, fence.GetPosition()); err != nil {
		_, uerr := c.control(ctx, c.inst[from], "unfence", "", "")
		return unpend(errors.Join(err, uerr))
	}
	if err := c.stopMember(ctx, from); err != nil {
		_, uerr := c.control(ctx, c.inst[from], "unfence", "", "")
		return unpend(errors.Join(err, uerr))
	}
	if err := c.stopMember(ctx, to); err != nil {
		return errors.Join(err, e.restore(ctx, c, from, to))
	}
	c.members[from].Role, c.members[to].Role = core.DBReplica, core.DBPrimary
	if err := c.startMember(ctx, to, false); err != nil {
		return errors.Join(err, e.restore(ctx, c, from, to))
	}
	if err := c.finishPromotion(ctx, to, nil); err != nil {
		return err
	}
	// The other replicas still pull from the old primary's alias: restart them on the new one.
	for _, o := range c.ordinals() {
		if o == to || o == from || c.inst[o] == nil {
			continue
		}
		if !c.r.o.connected(c.members[o].NodeID) {
			// Its node is away: it is replaced once back (replaceReplicas skips it the same way).
			c.r.event(ctx, "", fmt.Sprintf("Database member %d is on node %s, which is not connected; it follows the new primary after a later deployment.", o, nodeName(c.nodes[c.members[o].NodeID])))
			continue
		}
		if err := c.replace(ctx, o); err != nil {
			return err
		}
	}
	return nil
}

// restore brings the old primary back after the target could not take over.
func (libsqlEngine) restore(ctx context.Context, c *cluster, from, to int) error {
	c.members[from].Role, c.members[to].Role = core.DBPrimary, core.DBReplica
	c.members[to].PromotionPending = false
	if err := c.r.os.PutDBMember(ctx, c.members[to]); err != nil {
		return err
	}
	c.r.event(ctx, "", fmt.Sprintf("Switchover aborted; starting member %d as the primary again.", from))
	var errs []error
	if c.inst[to] != nil {
		errs = append(errs, c.stopMember(ctx, to))
	}
	errs = append(errs, c.startMember(ctx, from, false))
	return errors.Join(errs...)
}

// catchUp waits until member to has the frames up to the fenced primary's replication index.
func (libsqlEngine) catchUp(ctx context.Context, c *cluster, to int, fence string) error {
	want, err := strconv.ParseUint(fence, 10, 64)
	if err != nil {
		return fmt.Errorf("unexpected replication index %q", fence)
	}
	deadline := c.r.now().Add(catchUpTimeout)
	for {
		st, err := c.status(ctx, to)
		if err == nil {
			if got, perr := strconv.ParseUint(st.GetPosition(), 10, 64); perr == nil && got >= want {
				return nil
			}
		}
		if !c.r.now().Before(deadline) {
			return fmt.Errorf("member %d did not receive the primary's last writes within %s", to, catchUpTimeout)
		}
		if err := c.r.o.cfg.Sleep(ctx, 200*time.Millisecond); err != nil {
			return err
		}
	}
}

// libsqlRecover runs when the recorded primary has a container: after a failover promoted a
// replica while the primary's node was away, that member still runs as a replica of the old
// primary and is restarted as the primary.
func (c *cluster) libsqlRecover(ctx context.Context, p int) error {
	st, err := c.status(ctx, p)
	if err != nil {
		return fmt.Errorf("cannot read the libSQL primary's state: %w", err)
	}
	if st.GetRole() == "primary" {
		return nil
	}
	c.r.event(ctx, "", fmt.Sprintf("Database member %d is the recorded primary but runs as a replica; restarting it as the primary.", p))
	cctx := context.WithoutCancel(ctx)
	if err := c.stopMember(cctx, p); err != nil {
		return err
	}
	return c.startMember(cctx, p, false)
}

// libsqlFiles derives member m's replication certificate from the database's signing key.
func (c *cluster) libsqlFiles(ctx context.Context, m int) ([]*agentpb.ContainerFile, error) {
	r := c.r
	box, ok := r.o.secrets.(databases.KeyOpener)
	if !ok {
		return nil, errors.New("database key decryption is unavailable")
	}
	priv, _, err := databases.OpenSigningKey(ctx, box, r.os, r.svc.ID, r.env.ID)
	if err != nil {
		return nil, fmt.Errorf("could not open the database signing key: %w", err)
	}
	defer clear(priv)
	ca, cert, key, err := databases.LibSQLReplicationTLS(priv, c.alias(m))
	if err != nil {
		return nil, err
	}
	r.red = r.red.Add(string(key))
	file := func(name string, content []byte, mode int32) *agentpb.ContainerFile {
		return &agentpb.ContainerFile{Path: databases.ExternalTLSDir + name, Content: content, Mode: mode}
	}
	return []*agentpb.ContainerFile{
		file(databases.LibSQLReplicationCA, ca, 0o644),
		file(databases.LibSQLReplicationCert, cert, 0o644),
		file(databases.LibSQLReplicationKey, key, 0o600),
	}, nil
}
