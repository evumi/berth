package capabilities

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/queues"
)

func TestManualPreviewResetValkeyIsolation(t *testing.T) {
	addr := os.Getenv("BERTH_TEST_VALKEY")
	if addr == "" {
		t.Skip("BERTH_TEST_VALKEY not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	f := setup(t)
	for _, cap := range []string{"kv", "queues", "alarms"} {
		if _, _, err := f.m.Set(ctx, "org1", "prj1", cap, true, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	f.live(t, "nod_a")
	f.m.Agents = realAgents{addr}
	for _, env := range []string{f.prod.ID, "preview"} {
		for _, cap := range []string{"kv", "queues", "alarms"} {
			if env == "preview" {
				_ = f.m.ResetPreviewData(ctx, "org1", "prj1", cap)
			}
		}
		if err := f.m.KVPut(ctx, "org1", "prj1", env, "", "binary\x00\xff", []byte("keep or delete"), 0); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.CreateQueue(ctx, "org1", "prj1", env, QueueInput{Name: "reset-jobs"}, ""); err != nil {
			t.Fatal(err)
		}
		sc0, e := f.m.scope(ctx, "org1", "prj1", env, "queues")
		if e != nil {
			t.Fatal(e)
		}
		ex0, e := f.m.valkey(ctx, sc0)
		if e != nil {
			t.Fatal(e)
		}
		def := queues.Def{Env: sc0.env.ID, Namespace: sc0.namespace, Name: "reset-jobs"}
		if e = queues.DeleteData(ctx, ex0, def); e != nil {
			t.Fatal(e)
		}
		if _, err := f.m.SendMessage(ctx, "org1", "prj1", env, "reset-jobs", queues.MessageInput{Body: json.RawMessage(`"test"`), ContentType: "text"}); err != nil {
			t.Fatal(err)
		}
	}
	sc, err := f.m.scope(ctx, "org1", "prj1", "preview", "alarms")
	if err != nil {
		t.Fatal(err)
	}
	ex, err := f.m.valkey(ctx, sc)
	if err != nil {
		t.Fatal(err)
	}
	alarm := queues.AlarmDef(sc.env.ID, 0)
	alarm.Namespace = sc.namespace
	if _, err = queues.SetAlarm(ctx, ex, alarm, "reset-alarm", queues.New{ID: queues.NewID(), Sealed: []byte("test")}, time.Now().Add(time.Hour), time.Now(), 0); err != nil {
		t.Fatal(err)
	}
	if err = f.m.ResetPreviewData(ctx, "org2", "prj1", "kv"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("tenant isolation: %v", err)
	}
	if err = f.m.ResetPreviewData(ctx, "org1", "prj1", "kv"); err != nil {
		t.Fatal(err)
	}
	page, err := f.m.KVList(ctx, "org1", "prj1", "preview", "", "binary", "", 100)
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("preview KV: %+v %v", page, err)
	}
	page, err = f.m.KVList(ctx, "org1", "prj1", f.prod.ID, "", "binary", "", 100)
	if err != nil || len(page.Items) == 0 {
		t.Fatalf("production KV lost: %+v %v", page, err)
	}
	q, err := f.m.Queue(ctx, "org1", "prj1", "preview", "reset-jobs")
	if err != nil || q.Stats.Ready != 1 {
		t.Fatalf("KV reset cleared queue: %+v %v", q, err)
	}
	if err = f.m.ResetPreviewData(ctx, "org1", "prj1", "queues"); err != nil {
		t.Fatal(err)
	}
	q, err = f.m.Queue(ctx, "org1", "prj1", "preview", "reset-jobs")
	if err != nil || q.Stats.Ready != 0 {
		t.Fatalf("queue reset: %+v %v", q, err)
	}
	q, err = f.m.Queue(ctx, "org1", "prj1", f.prod.ID, "reset-jobs")
	if err != nil || q.Stats.Ready != 1 {
		t.Fatalf("production queue lost: %+v %v", q, err)
	}
	a, err := f.m.Alarms(ctx, "org1", "prj1", "preview", "", 100)
	if err != nil || len(a.Items) != 1 {
		t.Fatalf("queue reset cleared alarms: %+v %v", a, err)
	}
	if err = f.m.ResetPreviewData(ctx, "org1", "prj1", "alarms"); err != nil {
		t.Fatal(err)
	}
	a, err = f.m.Alarms(ctx, "org1", "prj1", "preview", "", 100)
	if err != nil || len(a.Items) != 0 {
		t.Fatalf("alarm reset: %+v %v", a, err)
	}
}
