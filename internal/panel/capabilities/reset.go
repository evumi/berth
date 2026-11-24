package capabilities

import (
	"context"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/queues"
)

// ResetPreviewData is explicit only. It retains queue definitions, bindings and credentials.
func (m *Manager) ResetPreviewData(ctx context.Context, org, project, capability string) error {
	if capability != "kv" && capability != "queues" && capability != "alarms" {
		return core.ErrInvalid
	}
	if capability == "kv" {
		target, prefix, err := m.kvTarget(ctx, org, project, "preview", "")
		if err != nil {
			return err
		}
		cursor := "0"
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			replies, err := m.exec(ctx, target, []string{"EVAL", resetKVPage, "0", cursor, globEscape(prefix) + "*", prefix})
			if err != nil {
				return err
			}
			if len(replies) != 1 || replies[0].GetError() != "" {
				return ErrNotReady
			}
			cursor = string(replies[0].GetStr())
			if cursor == "0" {
				return nil
			}
		}
	}
	sc, err := m.scope(ctx, org, project, "preview", capability)
	if err != nil {
		return err
	}
	ex, err := m.valkey(ctx, sc)
	if err != nil {
		return err
	}
	if capability == "alarms" {
		d := queues.AlarmDef(sc.env.ID, 0)
		d.Namespace = sc.namespace
		return engineErr(queues.DeleteData(ctx, ex, d))
	}
	all, err := sc.os.Queues(ctx, sc.env.ID)
	if err != nil {
		return err
	}
	for _, q := range all {
		if q.Name == queues.AlarmQueue {
			continue
		}
		if err := queues.DeleteData(ctx, ex, sc.def(&q)); err != nil {
			return engineErr(err)
		}
	}
	return nil
}

// Queue internals and daily quota counters share the ACL prefix, but are not user KV data.
const resetKVPage = `local r=redis.call('SCAN',ARGV[1],'MATCH',ARGV[2],'COUNT',500)
for _,k in ipairs(r[2]) do
 local suffix=string.sub(k,string.len(ARGV[3])+1)
 if string.sub(suffix,1,2)~='q:' and string.sub(suffix,1,5)~='qday:' then redis.call('UNLINK',k) end
end
return r[1]`
