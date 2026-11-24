package databases

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestServiceDeletingRemovesLinkVariables(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name      string
		second    string // kind of a second database also linked to the app ("" none)
		wantGone  bool   // POSTGRES_URL removed from the app
		wantCount int
	}{
		{name: "only link", wantGone: true, wantCount: 4},                                // production and the preview, the URL and the read URL
		{name: "another kind linked too", second: "redis", wantGone: true, wantCount: 4}, // REDIS_URL and REDIS_READ_URL stay
		{name: "same kind linked too", second: "postgres", wantGone: false},              // the key is the other's now
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			db := f.newDB(t, "postgres", f.app.ID)
			if tc.second != "" {
				o := &core.Service{ProjectID: f.project.ID, Name: "second", Slug: "second", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: tc.second}}
				o.Defaults()
				if err := Normalize(o); err != nil {
					t.Fatal(err)
				}
				if err := f.m.Create(ctx, f.ms, f.org, o, CreateOptions{LinkTo: []string{f.app.ID}}); err != nil {
					t.Fatal(err)
				}
			}
			before := vars(t, f.os, f.prod.ID, f.app.ID)
			removed, err := f.m.ServiceDeleting(ctx, f.os, db)
			if err != nil {
				t.Fatal(err)
			}
			if len(removed) != tc.wantCount {
				t.Fatalf("removed %v", removed)
			}
			for _, r := range removed {
				if strings.Contains(r, "postgres://") || !strings.HasSuffix(r, "/POSTGRES_URL") && !strings.HasSuffix(r, "/POSTGRES_READ_URL") {
					t.Fatalf("removed entry %q", r)
				}
			}
			after := vars(t, f.os, f.prod.ID, f.app.ID)
			if _, ok := after["POSTGRES_URL"]; ok == tc.wantGone {
				t.Fatalf("POSTGRES_URL present=%v, want gone=%v", ok, tc.wantGone)
			}
			if _, ok := after["POSTGRES_READ_URL"]; ok == tc.wantGone {
				t.Fatalf("POSTGRES_READ_URL present=%v, want gone=%v: the read URL goes with the link", ok, tc.wantGone)
			}
			if tc.second == "redis" && (after["REDIS_URL"] != before["REDIS_URL"] || after["REDIS_READ_URL"] != before["REDIS_READ_URL"] || after["REDIS_READ_URL"] == "") {
				t.Fatal("another database's link variable was touched")
			}
			if links, _ := f.os.ServiceLinks(ctx, db.ID); len(links) != 0 {
				t.Fatal("links of the deleted database kept")
			}
			// The database's own variables are not this hook's (they go with its rows).
			if vars(t, f.os, f.prod.ID, db.ID)["POSTGRES_PASSWORD"] == "" {
				t.Fatal("the database's own variables were removed")
			}
		})
	}
	// Not a database: nothing.
	f := setup(t)
	if r, err := f.m.ServiceDeleting(ctx, f.os, f.app); err != nil || r != nil {
		t.Fatalf("app: %v %v", r, err)
	}
	// A project being deleted: nothing to keep consistent.
	db := f.newDB(t, "postgres", f.app.ID)
	if err := f.os.MarkProjectDeleting(ctx, f.project.ID); err != nil {
		t.Fatal(err)
	}
	if r, err := f.m.ServiceDeleting(ctx, f.os, db); err != nil || r != nil {
		t.Fatalf("deleting project: %v %v", r, err)
	}
}
