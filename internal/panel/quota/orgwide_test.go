package quota

import (
	"context"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// usageReference and previewReference are the per-project loops the org-wide reads replaced.
func usageReference(ctx context.Context, t *testing.T, os store.OrgStore, skip map[string]bool) Usage {
	t.Helper()
	var u Usage
	projects, err := os.Projects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range projects {
		svcs, err := os.Services(ctx, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		for i := range svcs {
			if svcs[i].Platform == core.PlatformValkey || skip[svcs[i].ID] {
				continue
			}
			if svcs[i].Kind == core.ServiceKindStatic {
				u.StaticSites++
				continue
			}
			m, mr, c, request := footprint(&svcs[i])
			u.Services++
			u.MemoryMB += m
			u.MemoryRequestMB += mr
			u.CPUMilli += c
			u.CPURequestMilli += request
		}
	}
	return u
}

func previewReference(ctx context.Context, t *testing.T, os store.OrgStore) int {
	t.Helper()
	projects, err := os.Projects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, p := range projects {
		envs, err := os.Environments(ctx, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range envs {
			if e.Kind == core.EnvPreview && !e.CapabilityScope && !e.Status.RemovesData() {
				n++
			}
		}
	}
	return n
}

// onlyOrgWide fails the test if quota accounting goes back to reading project by project.
type onlyOrgWide struct {
	store.OrgStore
	t     *testing.T
	reads *int
}

func (o onlyOrgWide) OrgServices(ctx context.Context) ([]core.Service, error) {
	*o.reads++
	return o.OrgStore.OrgServices(ctx)
}

func (o onlyOrgWide) OrgEnvironments(ctx context.Context) ([]core.Environment, error) {
	*o.reads++
	return o.OrgStore.OrgEnvironments(ctx)
}

func (o onlyOrgWide) Projects(context.Context) ([]core.Project, error) {
	o.t.Error("Projects read during quota accounting")
	return nil, nil
}

func (o onlyOrgWide) Services(context.Context, string) ([]core.Service, error) {
	o.t.Error("per-project Services read during quota accounting")
	return nil, nil
}

func (o onlyOrgWide) Environments(context.Context, string) ([]core.Environment, error) {
	o.t.Error("per-project Environments read during quota accounting")
	return nil, nil
}

func TestOrgWideAccountingMatchesPerProjectReads(t *testing.T) {
	ctx := context.Background()
	stores := map[string]func(t *testing.T) store.Store{
		"memstore": func(*testing.T) store.Store { return memstore.New() },
		"sqlite": func(t *testing.T) store.Store {
			db, err := sqlite.Open(filepath.Join(t.TempDir(), "berth.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			return db
		},
	}
	for name, open := range stores {
		t.Run(name, func(t *testing.T) {
			st := open(t)
			user := &core.User{Email: "quota@example.com", Name: "Q", PasswordHash: "x"}
			if err := st.System().CreateUser(ctx, user); err != nil {
				t.Fatal(err)
			}
			rng := rand.New(rand.NewPCG(3, 4))
			var orgs []store.OrgStore
			var serviceIDs []string
			for _, slug := range []string{"one", "two", "empty"} {
				org := &core.Org{ID: ids.New(ids.Org), Slug: slug, Name: slug}
				if err := st.System().CreateOrg(ctx, org, user.ID, &core.OrgKey{WrappedDEK: []byte(slug), KEKVersion: 1}); err != nil {
					t.Fatal(err)
				}
				os := st.Org(org.ID)
				orgs = append(orgs, os)
				if slug == "empty" {
					continue
				}
				for i := range 7 {
					p := &core.Project{ID: ids.New(ids.Project), Slug: fmt.Sprintf("p%d", i), Name: "P"}
					if _, err := os.CreateProject(ctx, p); err != nil {
						t.Fatal(err)
					}
					// Some projects stay without services or previews.
					for j := range rng.IntN(6) {
						s := &core.Service{ID: ids.New(ids.Service), ProjectID: p.ID, Slug: fmt.Sprintf("s%d", j), Name: fmt.Sprintf("s%d", j),
							Source: core.Source{Type: core.SourceImage, Image: "example.com/a"}}
						s.Defaults()
						s.Replicas = rng.IntN(4)
						s.Resources = core.Resources{MemoryMB: rng.IntN(2000), CPUMilli: rng.IntN(2000)}
						switch rng.IntN(6) {
						case 0:
							s.Kind = core.ServiceKindStatic
						case 1:
							s.Autoscale = &core.Autoscale{Min: 1, Max: 1 + rng.IntN(8)}
						case 2:
							s.Platform = core.PlatformValkey
						case 3:
							s.Platform = core.PlatformD2
						case 4:
							s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}
						}
						if err := os.CreateService(ctx, s); err != nil {
							t.Fatal(err)
						}
						serviceIDs = append(serviceIDs, s.ID)
						if rng.IntN(4) == 0 {
							if err := os.SetServicePaused(ctx, s.ID, time.Unix(1000, 0)); err != nil {
								t.Fatal(err)
							}
						}
					}
					for j := range rng.IntN(5) {
						status := []core.EnvStatus{core.EnvActive, core.EnvSleeping, core.EnvPending, core.EnvDeleted, core.EnvArchiving, core.EnvArchived}[rng.IntN(6)]
						if err := os.CreateEnvironment(ctx, &core.Environment{ID: ids.New(ids.Environment), ProjectID: p.ID, Kind: core.EnvPreview, Name: fmt.Sprintf("pr-%d", j),
							PRNumber: j + 1, PRRepoID: int64(100 + i), Status: status}); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			skip := map[string]bool{}
			for i, id := range serviceIDs {
				if i%3 == 0 {
					skip[id] = true
				}
			}
			for i, os := range orgs {
				reads := 0
				guarded := onlyOrgWide{os, t, &reads}
				for _, sk := range []map[string]bool{nil, skip} {
					got, err := usage(ctx, guarded, sk)
					if err != nil {
						t.Fatal(err)
					}
					if want := usageReference(ctx, t, os, sk); got != want {
						t.Fatalf("org %d usage = %+v, want %+v", i, got, want)
					}
				}
				got, err := previewCount(ctx, guarded)
				if err != nil {
					t.Fatal(err)
				}
				if want := previewReference(ctx, t, os); got != want {
					t.Fatalf("org %d previews = %d, want %d", i, got, want)
				}
				if reads != 3 {
					t.Fatalf("org %d: %d reads, want one per accounting call", i, reads)
				}
			}
		})
	}
}
