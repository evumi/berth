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

func isNoScript(r *agentpb.ValkeyReply) bool {
	return strings.HasPrefix(r.GetError(), "NOSCRIPT")
}

// durableScripts pipelines EVALSHA calls with a single WAITAOF barrier. If Valkey has not
// yet cached the script(s), every script command returns NOSCRIPT before making any write,
// so falling back to EVAL (only on the first command per unique script, keeping EVALSHA for
// the rest of the batch) is strictly safe and never replays an applied mutation.
func durableScripts(ctx context.Context, ex Execer, calls ...scriptCall) ([]*agentpb.ValkeyReply, error) {
	replicas := 0
	if r, ok := ex.(ReplicaAcker); ok {
		replicas = max(r.ReplicaAcks(), 0)
	}
	var repArg []byte
	switch replicas {
	case 0:
		repArg = argZero
	case 1:
		repArg = argOne
	case 2:
		repArg = argTwo
	default:
		repArg = []byte(strconv.Itoa(replicas))
	}
	waitCmd := [][]byte{cmdWAITAOF, argOne, repArg, argWaitAOFTimeout}
	pipeline := make([][][]byte, len(calls)+1)
	for i := range calls {
		pipeline[i] = calls[i].cmd
	}
	pipeline[len(calls)] = waitCmd
	replies, err := ex.Exec(ctx, pipeline...)
	if err != nil || len(replies) != len(pipeline) {
		return nil, ErrDurabilityUnknown
	}
	// Check whether EVERY script failed with NOSCRIPT (meaning zero mutations occurred).
	allNoScript := len(calls) > 0
	for i := range calls {
		if !isNoScript(replies[i]) {
			allNoScript = false
			break
		}
	}
	if allNoScript {
		// Upgrade only the first occurrence of each script to EVAL so Valkey caches it
		// before executing the remaining EVALSHA commands in the same pipeline.
		loaded := make(map[string]bool, 1)
		for i := range calls {
			sha := string(calls[i].script.sha)
			if !loaded[sha] {
				loaded[sha] = true
				calls[i].cmd[0] = cmdEVAL
				calls[i].cmd[1] = calls[i].script.src
			}
		}
		replies, err = ex.Exec(ctx, pipeline...)
		if err != nil || len(replies) != len(pipeline) {
			return nil, ErrDurabilityUnknown
		}
	}
	return checkDurableReplies(replies, len(calls), replicas)
}

func checkDurableReplies(replies []*agentpb.ValkeyReply, nCmds, replicas int) ([]*agentpb.ValkeyReply, error) {
	// Preserve a single rejected operation's useful error (quota/OOM/permissions).
	// Lua can fail after earlier writes, so a mixed pipeline cannot report a
	// simple rejection: some of its operations may already have been applied.
	if nCmds == 1 && replies[0].GetError() != "" {
		err := replyErr(replies[0])
		if errors.Is(err, ErrFull) || errors.Is(err, ErrQuota) {
			return nil, err
		}
		if strings.HasPrefix(replies[0].GetError(), "NOPERM") {
			return nil, fmt.Errorf("%w (NOPERM)", ErrDurabilityUnknown)
		}
		return nil, ErrDurabilityUnknown
	}
	// Publish scripts reject for quota or memory before they write. A pipeline they all
	// rejected stored nothing; one rejected in part is uncertain and still carries the
	// refusal, which keeps a spilling send in its cell.
	rejected, refusal := 0, error(nil)
	for _, r := range replies[:nCmds] {
		if r.GetError() == "" {
			continue
		}
		if err := replyErr(r); errors.Is(err, ErrFull) || errors.Is(err, ErrQuota) {
			rejected, refusal = rejected+1, err
		}
	}
	if rejected == nCmds && nCmds > 0 {
		return nil, refusal
	}
	unknown := ErrDurabilityUnknown
	if refusal != nil {
		unknown = fmt.Errorf("%w (%w)", ErrDurabilityUnknown, refusal)
	}
	ack := replies[nCmds]
	a := ack.GetArray()
	if ack.GetError() != "" || !ack.GetIsArray() || len(a) != 2 ||
		!a[0].GetIsInt() || a[0].GetInt() != 1 || !a[1].GetIsInt() || a[1].GetInt() < int64(replicas) {
		return nil, unknown
	}
	for _, r := range replies[:nCmds] {
		if r.GetError() != "" {
			return nil, unknown
		}
	}
	return replies[:nCmds], nil
}

func durableOneScript(ctx context.Context, ex Execer, call scriptCall) (*agentpb.ValkeyReply, error) {
	r, err := durableScripts(ctx, ex, call)
	if err != nil {
		return nil, err
	}
	return r[0], nil
}

// replicatedOrFastScript skips WAITAOF on single-node (ReplicaAcks() == 0) Claim/Tick calls
// because queues are at-least-once and single-node restarts redeliver cleanly, while still
// enforcing WAITAOF when replicated (ReplicaAcks() > 0) so failover never loses state.
func replicatedOrFastScript(ctx context.Context, ex Execer, call scriptCall) (*agentpb.ValkeyReply, error) {
	if r, ok := ex.(ReplicaAcker); ok && r.ReplicaAcks() > 0 {
		return durableOneScript(ctx, ex, call)
	}
	return oneScript(ctx, ex, call)
}
