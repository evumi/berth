package sqlite

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestScriptScopeAndImmutableBindings(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "moea", 901)
	b := buildGraph(t, db, "moeb", 902)
	os := db.Org(a.org.ID)
	other := db.Org(b.org.ID)
	source := `export default x=>({allow:true})`
	sum := sha256.Sum256([]byte(source))
	v := &core.ScriptVersion{ID: "jsv_test", ProjectID: a.project.ID, Kind: "deploy", Name: "Admission", Source: source, SHA256: hex.EncodeToString(sum[:]), CreatedAt: time.Now()}
	must(t, os.CreateScriptVersion(ctx, v))
	if err := os.CreateScriptVersion(ctx, v); err == nil {
		t.Fatal("version overwritten")
	}
	if _, err := other.ScriptVersion(ctx, v.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := other.ScriptVersions(ctx, a.project.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	bind := core.ScriptBinding{ProjectID: a.project.ID, Kind: "deploy", VersionID: v.ID}
	must(t, os.PutScriptBinding(ctx, bind))
	if err := os.PutScriptBinding(ctx, bind); !errors.Is(err, core.ErrConflict) {
		t.Fatal("stale binding accepted", err)
	}
	if err := other.PutScriptBinding(ctx, bind); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	bind.ProjectID = b.project.ID
	if err := other.PutScriptBinding(ctx, bind); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("foreign version bound", err)
	}
	if _, err := other.ScriptBindings(ctx, a.project.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
}
func TestScriptWebhookReplayAndScope(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "hooka", 911)
	b := buildGraph(t, db, "hookb", 912)
	os := db.Org(a.org.ID)
	other := db.Org(b.org.ID)
	v := &core.ScriptWebhook{ID: "jwh_test", ProjectID: a.project.ID, ServiceID: a.service.ID, EnvironmentID: a.prod.ID, SecretCipher: []byte("encrypted"), SecretNonce: []byte("nonce")}
	must(t, os.CreateScriptWebhook(ctx, v))
	if _, err := other.ScriptWebhook(ctx, v.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := other.ClaimScriptDelivery(ctx, v.ID, "hash", now); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	if err := other.FinishScriptDelivery(ctx, v.ID, "hash", now, true); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	fresh, err := os.ClaimScriptDelivery(ctx, v.ID, "hash", now)
	must(t, err)
	if !fresh {
		t.Fatal("first claim")
	}
	_, err = os.ClaimScriptDelivery(ctx, v.ID, "hash", now)
	if !errors.Is(err, core.ErrConflict) {
		t.Fatal("inflight replay", err)
	}
	must(t, os.FinishScriptDelivery(ctx, v.ID, "hash", now, false))
	fresh, err = os.ClaimScriptDelivery(ctx, v.ID, "hash", now)
	must(t, err)
	if !fresh {
		t.Fatal("retry not released")
	}
	must(t, os.FinishScriptDelivery(ctx, v.ID, "hash", now, true))
	fresh, err = os.ClaimScriptDelivery(ctx, v.ID, "hash", now)
	must(t, err)
	if fresh {
		t.Fatal("completed replay")
	}
	for _, staleSuccess := range []bool{false, true} {
		digest := "lease-failure"
		if staleSuccess {
			digest = "lease-success"
		}
		fresh, err = os.ClaimScriptDelivery(ctx, v.ID, digest, now)
		must(t, err)
		if !fresh {
			t.Fatal("initial lease")
		}
		reclaimed := now.Add(3 * time.Minute)
		fresh, err = os.ClaimScriptDelivery(ctx, v.ID, digest, reclaimed)
		must(t, err)
		if !fresh {
			t.Fatal("stale lease not reclaimed")
		}
		must(t, os.FinishScriptDelivery(ctx, v.ID, digest, now, staleSuccess))
		_, err = os.ClaimScriptDelivery(ctx, v.ID, digest, reclaimed.Add(time.Second))
		if !errors.Is(err, core.ErrConflict) {
			t.Fatal("stale finisher changed current lease", err)
		}
		must(t, os.FinishScriptDelivery(ctx, v.ID, digest, reclaimed, true))
		fresh, err = os.ClaimScriptDelivery(ctx, v.ID, digest, reclaimed.Add(time.Second))
		must(t, err)
		if fresh {
			t.Fatal("completed reclaimed lease replayed")
		}
	}
	foreign := *v
	foreign.ID = "jwh_foreign"
	foreign.EnvironmentID = b.prod.ID
	if err := os.CreateScriptWebhook(ctx, &foreign); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestNotificationScriptsAreOrgScoped(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "notia", 921)
	b := buildGraph(t, db, "notib", 922)
	os := db.Org(a.org.ID)
	other := db.Org(b.org.ID)
	src := "export default x=>({title:'Hi',message:'Hello'})"
	sum := sha256.Sum256([]byte(src))
	v := &core.ScriptVersion{ID: "jsv_notify", Kind: "notification", Name: "Template", Source: src, SHA256: hex.EncodeToString(sum[:])}
	must(t, os.CreateScriptVersion(ctx, v))
	must(t, os.PutScriptBinding(ctx, core.ScriptBinding{Kind: "notification", VersionID: v.ID}))
	if _, err := other.ScriptVersion(ctx, v.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	versions, err := other.ScriptVersions(ctx, "")
	must(t, err)
	if len(versions) != 0 {
		t.Fatal("org template leak")
	}
	bindings, err := other.ScriptBindings(ctx, "")
	must(t, err)
	if len(bindings) != 0 {
		t.Fatal("org binding leak")
	}
	if err := other.PutScriptBinding(ctx, core.ScriptBinding{Kind: "notification", VersionID: v.ID}); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	invalid := *v
	invalid.ID = "jsv_invalid"
	invalid.ProjectID = a.project.ID
	if err := os.CreateScriptVersion(ctx, &invalid); !errors.Is(err, core.ErrInvalid) {
		t.Fatal("project notification accepted", err)
	}
	invalid.ProjectID = ""
	invalid.Kind = "deploy"
	if err := os.CreateScriptVersion(ctx, &invalid); !errors.Is(err, core.ErrInvalid) {
		t.Fatal("org deployment accepted", err)
	}
}

func TestNotificationBindingScope(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "bindscope", 931)
	os := db.Org(a.org.ID)
	for _, v := range []core.ScriptBinding{{ProjectID: a.project.ID, Kind: "notification"}, {Kind: "deploy"}, {Kind: "request"}, {Kind: "webhook"}} {
		if err := os.PutScriptBinding(ctx, v); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("invalid binding accepted: %v", err)
		}
	}
}
