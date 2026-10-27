package capabilities

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/panel/store"
)

type brokenBox struct{ fakeBox }

func (brokenBox) SealOrgSecret(context.Context, string, string, string, []byte) ([]byte, []byte, error) {
	return nil, nil, errors.New("storage failed")
}

type brokenACL struct{ budget time.Duration }

func (b *brokenACL) Send(ctx context.Context, _ string, _ *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if d, ok := ctx.Deadline(); ok {
		b.budget = time.Until(d)
	}
	return nil, errors.New("node replied with a private credential")
}

func TestReadinessFailureIsVisibleAndRetainsInstance(t *testing.T) {
	for _, phase := range []string{"credentials", "acl"} {
		t.Run(phase, func(t *testing.T) {
			f := setup(t)
			ctx := context.Background()
			if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", true, "", ""); err != nil {
				t.Fatal(err)
			}
			broken := &brokenACL{}
			if phase == "credentials" {
				f.m.Box = brokenBox{}
			} else {
				f.m.Agents = broken
			}
			pv := f.live(t, "nodeA")
			if pv.Status != store.ValkeyFailed || pv.Error == "" {
				t.Fatalf("failure hidden: %+v", pv)
			}
			if strings.Contains(pv.Error, "private credential") {
				t.Fatal("raw node response exposed")
			}
			if phase == "acl" && (broken.budget <= 0 || broken.budget > 30*time.Second) {
				t.Fatalf("command budget %v", broken.budget)
			}
			if _, err := f.m.target(ctx, f.st.Org("org1"), pv); err != nil || len(f.td.deleted) > 0 {
				t.Fatal("failed initialization deleted the running instance")
			}
			f.m.Box, f.m.Agents = fakeBox{}, f.agents
			f.m.Reconcile(ctx)
			v, err := f.m.Get(ctx, "org1", "prj1")
			if err != nil || v.Valkey.Status != store.ValkeyReady {
				t.Fatalf("recovery %v %+v", err, v)
			}
		})
	}
}
