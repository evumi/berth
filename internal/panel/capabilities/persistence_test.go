package capabilities

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/panel/store"
)

func TestValkeyPersistenceHealthFailsAndRecovers(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "queues", true, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := f.live(t, "nodeA"); got.Status != store.ValkeyReady {
		t.Fatalf("initial status=%s", got.Status)
	}
	for _, info := range []string{"aof_enabled:0\r\naof_last_write_status:ok\r\n", "aof_enabled:1\r\naof_last_write_status:err\r\n"} {
		f.agents.mu.Lock()
		f.agents.persistence = info
		f.agents.mu.Unlock()
		f.m.Reconcile(ctx)
		pv, err := f.st.Org("org1").ProjectValkey(ctx, "prj1")
		if err != nil || pv.Status != store.ValkeyFailed || !strings.Contains(pv.Error, "AOF") {
			t.Fatalf("failed health=%v error=%v", pv, err)
		}
		f.agents.mu.Lock()
		f.agents.persistence = "aof_enabled:1\r\naof_last_write_status:ok\r\n"
		f.agents.mu.Unlock()
		f.m.Reconcile(ctx)
		pv, err = f.st.Org("org1").ProjectValkey(ctx, "prj1")
		if err != nil || pv.Status != store.ValkeyReady || pv.Error != "" {
			t.Fatalf("recovered health=%v error=%v", pv, err)
		}
	}
}
