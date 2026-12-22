package capabilities

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/evumi/berth/internal/agent/valkey"
	"github.com/evumi/berth/internal/agentpb"
)

// limitedAgents is realAgents with the agent's bound on one ValkeyExec.
type limitedAgents struct{ realAgents }

func (l limitedAgents) Send(ctx context.Context, node string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if n := len(cmd.GetValkey().GetCommands()); n > valkey.MaxCommands {
		return &agentpb.CommandResult{Error: fmt.Sprintf("valkey: between 1 and %d commands", valkey.MaxCommands)}, nil
	}
	return l.realAgents.Send(ctx, node, cmd)
}

// A SCAN step returns hundreds of keys, each needing three commands to describe: more than
// one ValkeyExec takes.
func TestKVListManyKeys(t *testing.T) {
	addr := os.Getenv("BERTH_TEST_VALKEY")
	if addr == "" {
		t.Skip("BERTH_TEST_VALKEY not set")
	}
	ctx := context.Background()
	f := setup(t)
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", true, "", ""); err != nil {
		t.Fatal(err)
	}
	f.live(t, "nod_a")
	f.m.Agents = limitedAgents{realAgents{addr}}
	ex := adminExec{f.m, &target{}}
	const n = 900
	prefix := Prefix(f.prod.ID) + "page:"
	var set, del [][][]byte
	for i := range n {
		k := []byte(fmt.Sprintf("%s%d", prefix, i))
		set = append(set, [][]byte{[]byte("SET"), k, []byte("v")})
		del = append(del, [][]byte{[]byte("DEL"), k})
	}
	if _, err := ex.Exec(ctx, set...); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = ex.Exec(context.Background(), del...) })

	seen := map[string]bool{}
	cursor := ""
	for range 20 {
		page, err := f.m.KVList(ctx, "org1", "prj1", f.prod.ID, "", "page:", cursor, 500)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range page.Items {
			seen[it.Key] = true
		}
		if cursor = page.Next; cursor == "" {
			break
		}
	}
	if len(seen) != n {
		t.Fatalf("listed %d of %d keys", len(seen), n)
	}
}
