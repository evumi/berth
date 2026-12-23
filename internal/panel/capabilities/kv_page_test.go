package capabilities

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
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

type scanRecordAgent struct {
	counts []int
	reply  func(step int, count int) (cursor string, keys []string)
	step   int
}

func (a *scanRecordAgent) Send(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	cmds := cmd.GetValkey().GetCommands()
	replies := make([]*agentpb.ValkeyReply, 0, len(cmds))
	for _, c := range cmds {
		args := c.GetArgs()
		op := string(args[0])
		switch op {
		case "SCAN":
			count, _ := strconv.Atoi(string(args[5]))
			a.counts = append(a.counts, count)
			cur, ks := a.reply(a.step, count)
			a.step++
			arr := make([]*agentpb.ValkeyReply, 0, len(ks))
			for _, k := range ks {
				arr = append(arr, &agentpb.ValkeyReply{Str: []byte(k)})
			}
			replies = append(replies, &agentpb.ValkeyReply{
				IsArray: true,
				Array: []*agentpb.ValkeyReply{
					{Str: []byte(cur)},
					{IsArray: true, Array: arr},
				},
			})
		case "TYPE":
			replies = append(replies, &agentpb.ValkeyReply{Str: []byte("string")})
		case "MEMORY":
			replies = append(replies, &agentpb.ValkeyReply{IsInt: true, Int: 16})
		case "PTTL":
			replies = append(replies, &agentpb.ValkeyReply{IsInt: true, Int: -1})
		default:
			replies = append(replies, &agentpb.ValkeyReply{Str: []byte("OK")})
		}
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Valkey{Valkey: &agentpb.ValkeyResult{Replies: replies}}}, nil
}

func TestKVListCapsScanCount(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", true, "", ""); err != nil {
		t.Fatal(err)
	}
	f.live(t, "nod_a")
	pfx := Prefix(f.prod.ID)

	t.Run("small limit uses remaining budget instead of 400", func(t *testing.T) {
		ag := &scanRecordAgent{
			reply: func(step, count int) (string, []string) {
				switch step {
				case 0:
					ks := make([]string, 7)
					for i := range ks {
						ks[i] = fmt.Sprintf("%sk%d", pfx, i)
					}
					return "1", ks
				default:
					return "2", []string{pfx + "k7", pfx + "k8", pfx + "k9"}
				}
			},
		}
		f.m.Agents = ag
		page, err := f.m.KVList(ctx, "org1", "prj1", f.prod.ID, "", "", "", 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 10 {
			t.Fatalf("items = %d, want 10", len(page.Items))
		}
		if want := []int{10, 3}; !slices.Equal(ag.counts, want) {
			t.Fatalf("SCAN counts = %v, want %v", ag.counts, want)
		}
	})

	t.Run("large limit caps SCAN COUNT below 4000", func(t *testing.T) {
		ag := &scanRecordAgent{
			reply: func(step, count int) (string, []string) {
				if count > maxKVScanCount {
					t.Errorf("SCAN COUNT = %d exceeds cap %d", count, maxKVScanCount)
				}
				ks := make([]string, count)
				for i := range ks {
					ks[i] = fmt.Sprintf("%sl%d-%d", pfx, step, i)
				}
				return fmt.Sprintf("%d", step+1), ks
			},
		}
		f.m.Agents = ag
		page, err := f.m.KVList(ctx, "org1", "prj1", f.prod.ID, "", "", "", 1000)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 1000 {
			t.Fatalf("items = %d, want 1000", len(page.Items))
		}
		if want := []int{500, 500}; !slices.Equal(ag.counts, want) {
			t.Fatalf("SCAN counts = %v, want %v", ag.counts, want)
		}
	})

	t.Run("sparse scan ramps gradually up to cap", func(t *testing.T) {
		ag := &scanRecordAgent{
			reply: func(step, count int) (string, []string) {
				if step < 7 {
					return fmt.Sprintf("%d", step+1), nil
				}
				return "0", []string{pfx + "found"}
			},
		}
		f.m.Agents = ag
		page, err := f.m.KVList(ctx, "org1", "prj1", f.prod.ID, "", "", "", 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 1 {
			t.Fatalf("items = %d, want 1", len(page.Items))
		}
		want := []int{10, 20, 40, 80, 160, 320, 500, 500}
		if !slices.Equal(ag.counts, want) {
			t.Fatalf("sparse SCAN counts = %v, want %v", ag.counts, want)
		}
	})
}
