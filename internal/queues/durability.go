package queues

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/agentpb"
)

// ErrDurabilityUnknown means the operation may have taken effect, but local AOF
// persistence was not confirmed. It must never trigger a transparent write retry.
var ErrDurabilityUnknown = errors.New("queues: durability_unknown: local AOF persistence was not confirmed; the operation may have taken effect; retry sends with the same dedup_id and make consumers idempotent")

// ReplicaAcker is an Execer of a Valkey with replicas: a durable write also waits until this
// many replicas have written it to their own AOF.
type ReplicaAcker interface {
	ReplicaAcks() int
}

// durableExec keeps the writes and WAITAOF in the same connection (Execer's
// contract). WAITAOF must be outside Lua/MULTI and its acknowledgement count must
// be checked: a timeout is a normal RESP reply with an insufficient count.
// This confirms the local disk and, with ReplicaAcker, that many replicas' disks; it does
// not confirm survival of more lost nodes or volumes than that.
func durableExec(ctx context.Context, ex Execer, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) {
	replicas := 0
	if r, ok := ex.(ReplicaAcker); ok {
		replicas = max(r.ReplicaAcks(), 0)
	}
	pipeline := make([][][]byte, 0, len(cmds)+1)
	pipeline = append(pipeline, cmds...)
	pipeline = append(pipeline, [][]byte{[]byte("WAITAOF"), []byte("1"), []byte(strconv.Itoa(replicas)), []byte("5000")})
	replies, err := ex.Exec(ctx, pipeline...)
	if err != nil || len(replies) != len(pipeline) {
		return nil, ErrDurabilityUnknown
	}
	// Preserve a single rejected operation's useful error (quota/OOM/permissions).
	// Lua can fail after earlier writes, so a mixed pipeline cannot report a
	// simple rejection: some of its operations may already have been applied.
	if len(cmds) == 1 && replies[0].GetError() != "" {
		err := replyErr(replies[0])
		if errors.Is(err, ErrFull) || errors.Is(err, ErrQuota) {
			return nil, err
		}
		if strings.HasPrefix(replies[0].GetError(), "NOPERM") {
			return nil, fmt.Errorf("%w (NOPERM)", ErrDurabilityUnknown)
		}
		return nil, ErrDurabilityUnknown
	}
	ack := replies[len(cmds)]
	a := ack.GetArray()
	if ack.GetError() != "" || !ack.GetIsArray() || len(a) != 2 ||
		!a[0].GetIsInt() || a[0].GetInt() != 1 || !a[1].GetIsInt() || a[1].GetInt() < int64(replicas) {
		return nil, ErrDurabilityUnknown
	}
	for _, r := range replies[:len(cmds)] {
		if r.GetError() != "" {
			return nil, ErrDurabilityUnknown
		}
	}
	return replies[:len(cmds)], nil
}

func durableOne(ctx context.Context, ex Execer, cmd [][]byte) (*agentpb.ValkeyReply, error) {
	r, err := durableExec(ctx, ex, cmd)
	if err != nil {
		return nil, err
	}
	return r[0], nil
}
