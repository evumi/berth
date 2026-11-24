package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func testQueue(env, name, consumer string) *store.Queue {
	q := &store.Queue{EnvironmentID: env, Name: name, Mode: "push", ConsumerServiceID: consumer, Path: "/jobs",
		Concurrency: 10, MaxAttempts: 5, TimeoutSeconds: 30, RetentionSeconds: 604800, CreatedBy: "usr_x"}
	if consumer == "" {
		q.Mode, q.Path = "pull", ""
	}
	return q
}

func TestQueues(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)

	q := testQueue(g.prod.ID, "emails", g.service.ID)
	must(t, os.CreateQueue(ctx, q, 3))
	if q.ProjectID != g.project.ID || q.OrgID != g.org.ID || q.CreatedAt.IsZero() {
		t.Fatalf("created %+v", q)
	}
	if err := os.CreateQueue(ctx, testQueue(g.prod.ID, "emails", ""), 3); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("duplicate name: %v", err)
	}
	if err := os.CreateQueue(ctx, testQueue(g.prod.ID, "x", "svc_missing"), 3); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown consumer: %v", err)
	}
	// A platform service (the project's Valkey) is never a consumer.
	vk := addValkeyService(t, db, g)
	if err := os.CreateQueue(ctx, testQueue(g.prod.ID, "x", vk.ID), 3); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("platform consumer: %v", err)
	}
	must(t, os.CreateQueue(ctx, testQueue(g.prod.ID, "jobs", ""), 3))
	must(t, os.CreateQueue(ctx, testQueue(g.prod.ID, "more", ""), 3))
	if err := os.CreateQueue(ctx, testQueue(g.prod.ID, "fourth", ""), 3); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("quota: %v", err)
	}
	if err := os.CreateQueue(ctx, testQueue(g.prod.ID, "emails", ""), 3); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("duplicate at the quota: %v", err)
	}
	// The alarm target is stored as the queue "_alarms" and does not count.
	must(t, os.CreateQueue(ctx, testQueue(g.prod.ID, "_alarms", g.service.ID), 3))
	must(t, os.DeleteQueue(ctx, g.prod.ID, "_alarms"))
	l, err := os.Queues(ctx, g.prod.ID)
	must(t, err)
	if len(l) != 3 || l[0].Name != "emails" || l[0].ConsumerServiceID != g.service.ID || l[1].Mode != "pull" {
		t.Fatalf("list %+v", l)
	}

	upd := *q
	upd.Path, upd.Concurrency, upd.ConsumerServiceID = "/v2", 3, ""
	upd.Mode = "pull"
	must(t, os.UpdateQueue(ctx, &upd))
	got, err := os.Queue(ctx, g.prod.ID, "emails")
	must(t, err)
	if got.Path != "/v2" || got.Concurrency != 3 || got.ConsumerServiceID != "" || got.CreatedBy != "usr_x" {
		t.Fatalf("updated %+v", got)
	}
	upd.ConsumerServiceID = g.service.ID
	upd.Mode = "push"
	must(t, os.UpdateQueue(ctx, &upd))

	// A new preview gets production's definitions once.
	n, err := os.CopyQueues(ctx, g.prod.ID, g.preview.ID, time.Time{})
	must(t, err)
	if n != 3 {
		t.Fatalf("copied %d", n)
	}
	if n, _ := os.CopyQueues(ctx, g.prod.ID, g.preview.ID, time.Time{}); n != 0 {
		t.Fatalf("copied again: %d", n)
	}
	pl, err := os.Queues(ctx, g.preview.ID)
	must(t, err)
	if len(pl) != 3 || pl[0].EnvironmentID != g.preview.ID || pl[0].ConsumerServiceID != g.service.ID {
		t.Fatalf("preview queues %+v", pl)
	}
	all, err := os.ProjectQueues(ctx, g.project.ID)
	must(t, err)
	if len(all) != 6 {
		t.Fatalf("project queues %d", len(all))
	}

	// The queue key is one of the environment's platform secrets (migration 0023 allows it).
	for _, env := range []string{g.prod.ID, g.preview.ID} {
		_, err = os.CreatePlatformSecret(ctx, &store.PlatformSecret{EnvironmentID: env, Name: store.SecretQueueKey, Cipher: []byte{3}, Nonce: []byte{4}})
		must(t, err)
	}
	_, err = os.CreatePlatformSecret(ctx, &store.PlatformSecret{EnvironmentID: g.prod.ID, Name: store.SecretSigning, Cipher: []byte{1}, Nonce: []byte{2}})
	must(t, err)

	// Closing the preview drops its queues and queue key; production keeps its own.
	must(t, os.DeleteEnvQueues(ctx, g.preview.ID))
	if pl, _ := os.Queues(ctx, g.preview.ID); len(pl) != 0 {
		t.Fatalf("preview queues left: %+v", pl)
	}
	if _, err := os.PlatformSecret(ctx, g.preview.ID, store.SecretQueueKey); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("preview queue key left: %v", err)
	}
	if _, err := os.PlatformSecret(ctx, g.prod.ID, store.SecretQueueKey); err != nil {
		t.Fatal(err)
	}
	if _, err := os.PlatformSecret(ctx, g.prod.ID, store.SecretSigning); err != nil {
		t.Fatal(err)
	}

	// Deleting the consumer leaves the queue without one; deleting the queue removes it.
	must(t, os.DeleteService(ctx, g.service.ID))
	got, err = os.Queue(ctx, g.prod.ID, "emails")
	must(t, err)
	if got.ConsumerServiceID != "" {
		t.Fatalf("consumer kept after delete: %+v", got)
	}
	must(t, os.DeleteQueue(ctx, g.prod.ID, "emails"))
	if err := os.DeleteQueue(ctx, g.prod.ID, "emails"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
}

func queueCrossTenant(t *testing.T, db *DB, a, b *graph) map[string]func(*testing.T) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	must(t, sa.CreateQueue(ctx, testQueue(a.prod.ID, "emails", a.service.ID), 20))
	_, err := sa.CreatePlatformSecret(ctx, &store.PlatformSecret{EnvironmentID: a.prod.ID, Name: store.SecretQueueKey, Cipher: []byte{7}, Nonce: []byte{8}})
	must(t, err)
	notFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
	aIntact := func(t *testing.T) {
		t.Helper()
		q, err := sa.Queue(ctx, a.prod.ID, "emails")
		must(t, err)
		if q.Path != "/jobs" || q.ConsumerServiceID != a.service.ID {
			t.Fatalf("A's queue changed: %+v", q)
		}
		if l, _ := sa.Queues(ctx, a.preview.ID); len(l) != 0 {
			t.Fatalf("queues copied into A's preview: %+v", l)
		}
		s, err := sa.PlatformSecret(ctx, a.prod.ID, store.SecretQueueKey)
		must(t, err)
		if s.Cipher[0] != 7 {
			t.Fatalf("A's queue key changed: %+v", s)
		}
	}
	return map[string]func(*testing.T){
		"Queues":        func(t *testing.T) { _, err := sb.Queues(ctx, a.prod.ID); notFound(t, err) },
		"ProjectQueues": func(t *testing.T) { _, err := sb.ProjectQueues(ctx, a.project.ID); notFound(t, err) },
		"Queue":         func(t *testing.T) { _, err := sb.Queue(ctx, a.prod.ID, "emails"); notFound(t, err) },
		"CreateQueue": func(t *testing.T) {
			notFound(t, sb.CreateQueue(ctx, testQueue(a.prod.ID, "evil", ""), 20))
			// B's environment with A's service as the consumer.
			notFound(t, sb.CreateQueue(ctx, testQueue(b.prod.ID, "evil", a.service.ID), 20))
			aIntact(t)
		},
		"UpdateQueue": func(t *testing.T) {
			q := testQueue(a.prod.ID, "emails", "")
			q.Path = "/evil"
			notFound(t, sb.UpdateQueue(ctx, q))
			must(t, sb.CreateQueue(ctx, testQueue(b.prod.ID, "mine", ""), 20))
			own := testQueue(b.prod.ID, "mine", a.service.ID)
			notFound(t, sb.UpdateQueue(ctx, own))
			aIntact(t)
		},
		"DeleteQueue": func(t *testing.T) {
			notFound(t, sb.DeleteQueue(ctx, a.prod.ID, "emails"))
			aIntact(t)
		},
		"CopyQueues": func(t *testing.T) {
			_, err := sb.CopyQueues(ctx, a.prod.ID, a.preview.ID, time.Time{})
			notFound(t, err)
			_, err = sb.CopyQueues(ctx, a.prod.ID, b.preview.ID, time.Time{})
			notFound(t, err)
			aIntact(t)
		},
		"DeleteEnvQueues": func(t *testing.T) {
			notFound(t, sb.DeleteEnvQueues(ctx, a.prod.ID))
			aIntact(t)
		},
	}
}

// route_to_consumers is off by default, survives create, update and the copy a preview gets, and
// another organization can neither read nor change it.
func TestQueueRouteToConsumers(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	other := buildGraph(t, db, "beta", 2)
	os := db.Org(g.org.ID)

	plain := testQueue(g.prod.ID, "plain", "")
	must(t, os.CreateQueue(ctx, plain, 0))
	routed := testQueue(g.prod.ID, "routed", "")
	routed.RouteToConsumers = true
	must(t, os.CreateQueue(ctx, routed, 0))
	for name, want := range map[string]bool{"plain": false, "routed": true} {
		got, err := os.Queue(ctx, g.prod.ID, name)
		must(t, err)
		if got.RouteToConsumers != want {
			t.Fatalf("%s: route_to_consumers %v, want %v", name, got.RouteToConsumers, want)
		}
	}
	upd := *plain
	upd.RouteToConsumers = true
	must(t, os.UpdateQueue(ctx, &upd))
	if got, _ := os.Queue(ctx, g.prod.ID, "plain"); !got.RouteToConsumers {
		t.Fatal("update did not store the setting")
	}
	upd.RouteToConsumers = false
	must(t, os.UpdateQueue(ctx, &upd))
	if got, _ := os.Queue(ctx, g.prod.ID, "plain"); got.RouteToConsumers {
		t.Fatal("update did not clear the setting")
	}
	if _, err := os.CopyQueues(ctx, g.prod.ID, g.preview.ID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Queue(ctx, g.preview.ID, "routed"); err != nil || !got.RouteToConsumers {
		t.Fatalf("copied: %+v %v", got, err)
	}
	// Another org: not found, and its update of the same ids changes nothing.
	oo := db.Org(other.org.ID)
	if _, err := oo.Queue(ctx, g.prod.ID, "routed"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another org reads it: %v", err)
	}
	steal := *routed
	steal.RouteToConsumers = false
	if err := oo.UpdateQueue(ctx, &steal); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another org updates it: %v", err)
	}
	if got, _ := os.Queue(ctx, g.prod.ID, "routed"); !got.RouteToConsumers {
		t.Fatal("another org changed the setting")
	}
}
