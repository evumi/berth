package sqlite

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// retainedImagesReference is the window query over every deployment that was replaced.
const retainedImagesReference = `SELECT DISTINCT image FROM (
	SELECT org_id, id, image, status,
		ROW_NUMBER() OVER (PARTITION BY org_id, service_id, environment_id
			ORDER BY CASE WHEN status = 'superseded' AND image != '' THEN 0 ELSE 1 END,
			created_at DESC, rowid DESC) AS rn
	FROM deployments) AS d
	WHERE image != '' AND (
		status NOT IN ('live','failed','rolled_back','superseded','cancelled')
		OR status = 'live'
		OR (status = 'superseded' AND rn <= ?)
		OR EXISTS (SELECT 1 FROM instances i WHERE i.org_id = d.org_id AND i.deployment_id = d.id
			AND i.state IN ('starting','healthy','draining')))
	ORDER BY image`

func TestRetainedImagesMatchesWindowQuery(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	rng := rand.New(rand.NewPCG(7, 8))
	statuses := []core.DeployStatus{core.DeployQueued, core.DeployDispatching, core.DeployWaitingRunner, core.DeployBuilding,
		core.DeployArtifactReady, core.DeployStaging, core.DeployStarting, core.DeployHealthy, core.DeploySwitching,
		core.DeployLive, core.DeployFailed, core.DeployRolledBack, core.DeploySuperseded, core.DeployCancelled}
	states := []core.InstanceState{core.InstanceStarting, core.InstanceHealthy, core.InstanceDraining, core.InstanceStopped, core.InstanceFailed}
	n := 0
	for o, name := range []string{"alpha", "beta"} {
		g := buildGraph(t, db, name, int64(o+1))
		os := db.Org(g.org.ID)
		services := []*core.Service{g.service}
		for i := range 3 {
			s := &core.Service{ProjectID: g.project.ID, Slug: fmt.Sprintf("s%d", i), Name: fmt.Sprintf("s%d", i),
				Source: core.Source{Type: core.SourceImage, Image: "example.com/a"}}
			s.Defaults()
			must(t, os.CreateService(ctx, s))
			services = append(services, s)
		}
		for _, svc := range services {
			for _, env := range []string{g.prod.ID, g.preview.ID} {
				// Uneven histories, mostly superseded, some scopes empty.
				for range rng.IntN(4) * rng.IntN(20) {
					n++
					status := statuses[rng.IntN(len(statuses))]
					if rng.IntN(2) == 0 {
						status = core.DeploySuperseded
					}
					// Images repeat across scopes (rollbacks) and are sometimes missing.
					image := fmt.Sprintf("registry.example.com/app:%03d", rng.IntN(400))
					if rng.IntN(8) == 0 {
						image = ""
					}
					id := fmt.Sprintf("dep_seed_%05d", n)
					// Few distinct timestamps, so insertion order has to break ties.
					_, err := db.q.ExecContext(ctx, `INSERT INTO deployments(id,org_id,project_id,service_id,environment_id,status,image,created_at)
						VALUES (?,?,?,?,?,?,?,?)`, id, g.org.ID, g.project.ID, svc.ID, env, status, image, rng.IntN(6))
					must(t, err)
					if rng.IntN(10) == 0 {
						must(t, os.CreateInstance(ctx, &core.Instance{DeploymentID: id, NodeID: "nod_x", State: states[rng.IntN(len(states))]}))
					}
				}
			}
		}
	}
	for _, keep := range []int{-1, 0, 1, 2, 5, 1000} {
		rows, err := db.q.QueryContext(ctx, retainedImagesReference, max(keep, 0))
		must(t, err)
		var want []string
		for rows.Next() {
			var s string
			must(t, rows.Scan(&s))
			want = append(want, s)
		}
		must(t, rows.Err())
		rows.Close()
		got, err := db.System().RetainedImages(ctx, keep)
		must(t, err)
		if len(want) == 0 || !slices.Equal(got, want) {
			t.Fatalf("keep %d: got %v\nwant %v", keep, got, want)
		}
	}
}

func TestRetainedImagesReadsRollbackTargetsFromIndex(t *testing.T) {
	skipPG(t)
	db := openTest(t)
	plan := explain(t, db, retainedRollbackImages, 3)
	all := strings.Join(plan, "\n")
	if !strings.Contains(all, "USING INDEX deployments_org (org_id=? AND service_id=? AND environment_id=?)") {
		t.Fatalf("not read per service:\n%s", all)
	}
	for _, step := range plan {
		if step == "SCAN d" || strings.HasPrefix(step, "SCAN deployments") || strings.HasPrefix(step, "SCAN d ") {
			t.Fatalf("reads every deployment:\n%s", all)
		}
	}
}
