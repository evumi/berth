package sqlite

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestAppendBuildLogBinaryUTF8AndCap(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "binlog", 77)
	os := db.Org(g.org.ID)
	d := &core.Deployment{ServiceID: g.service.ID, EnvironmentID: g.prod.ID}
	must(t, os.CreateDeployment(ctx, d))

	c1 := []byte("hello 世界\x00\xff\xfe\n")
	c2 := []byte("second chunk \x00🎉 end")
	must(t, os.AppendBuildLog(ctx, d.ID, c1))
	must(t, os.AppendBuildLog(ctx, d.ID, c2))
	got, err := os.BuildLog(ctx, d.ID)
	must(t, err)
	want := append(append([]byte(nil), c1...), c2...)
	if !bytes.Equal(got, want) {
		t.Fatalf("binary/utf8 mismatch:\n got %x\nwant %x", got, want)
	}

	// Oversized single chunk skips old blob and keeps last BuildLogCap bytes.
	big := make([]byte, BuildLogCap+128)
	for i := range big {
		big[i] = byte(i % 251)
	}
	must(t, os.AppendBuildLog(ctx, d.ID, big))
	got, err = os.BuildLog(ctx, d.ID)
	must(t, err)
	if !bytes.Equal(got, big[128:]) {
		t.Fatalf("oversized chunk mismatch: len=%d", len(got))
	}

	// Incremental cap truncation preserves exact byte boundary across multibyte UTF-8.
	tail := []byte("世界TAIL\x00!")
	must(t, os.AppendBuildLog(ctx, d.ID, tail))
	got, err = os.BuildLog(ctx, d.ID)
	must(t, err)
	expectedTail := append(append([]byte(nil), big[128+len(tail):]...), tail...)
	if len(got) != BuildLogCap || !bytes.Equal(got, expectedTail) {
		t.Fatalf("capped append mismatch: len=%d", len(got))
	}
}

func openBenchDB(b *testing.B) (*DB, *core.Org, *core.Project, *core.Environment, *core.Service, *core.Deployment) {
	b.Helper()
	ctx := context.Background()
	db, err := Open(filepath.Join(b.TempDir(), "berth.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })

	user := &core.User{Email: "bench@example.com", Name: "Bench", PasswordHash: "x"}
	if err := db.System().CreateUser(ctx, user); err != nil {
		b.Fatal(err)
	}
	org := &core.Org{Slug: "benchorg", Name: "Bench"}
	if err := db.System().CreateOrg(ctx, org, user.ID, &core.OrgKey{WrappedDEK: []byte("wrapped-bench"), KEKVersion: 1}); err != nil {
		b.Fatal(err)
	}
	os := db.Org(org.ID)
	proj := &core.Project{Slug: "app", Name: "App"}
	env, err := os.CreateProject(ctx, proj)
	if err != nil {
		b.Fatal(err)
	}
	svc := &core.Service{
		ProjectID: proj.ID, Slug: "web", Name: "web", Port: 8080, Public: true,
		Source: core.Source{Type: core.SourceGit, RepoURL: "https://example.com/r.git"},
	}
	svc.Defaults()
	if err := os.CreateService(ctx, svc); err != nil {
		b.Fatal(err)
	}
	dep := &core.Deployment{ServiceID: svc.ID, EnvironmentID: env.ID, Trigger: "manual", Image: "img:1"}
	if err := os.CreateDeployment(ctx, dep); err != nil {
		b.Fatal(err)
	}
	return db, org, proj, env, svc, dep
}

func BenchmarkSQLiteAppendBuildLog(b *testing.B) {
	ctx := context.Background()
	db, org, _, _, _, dep := openBenchDB(b)
	os := db.Org(org.ID)
	chunk := bytes.Repeat([]byte("step build output line 12345678\n"), 64) // 2 KiB

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		if _, err := db.db.ExecContext(ctx, `DELETE FROM build_logs WHERE deployment_id = ?`, dep.ID); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		for range 256 {
			if err := os.AppendBuildLog(ctx, dep.ID, chunk); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func BenchmarkSQLiteAddWAFEvents(b *testing.B) {
	ctx := context.Background()
	db, org, proj, env, svc, _ := openBenchDB(b)
	os := db.Org(org.ID)
	baseTime := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	batch := make([]core.WAFEvent, 500)
	for i := range batch {
		batch[i] = core.WAFEvent{
			OrgID:         org.ID,
			ProjectID:     proj.ID,
			EnvironmentID: env.ID,
			ServiceID:     svc.ID,
			NodeID:        "nod_ing1",
			At:            baseTime.Add(time.Duration(i) * time.Millisecond),
			Action:        "block",
			Method:        "GET",
			Host:          "app.example.com",
			ClientIP:      "203.0.113.42",
			RequestID:     fmt.Sprintf("req_%04d", i),
			Matches:       []core.WAFMatch{{RuleID: 942100}},
		}
	}

	iter := 0
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		iter++
		for i := range batch {
			batch[i].ID = fmt.Sprintf("wev_%06d_%04d", iter, i)
		}
		if err := os.AddWAFEvents(ctx, batch); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSQLitePutMetricsAndLatestNode(b *testing.B) {
	ctx := context.Background()
	db, _, _, _, _, _ := openBenchDB(b)
	sys := db.System()

	const numNodes = 10
	const histRowsPerNode = 120 // 1,200 historical rows total
	baseTime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	nodeIDs := make([]string, numNodes)
	for i := range numNodes {
		id := fmt.Sprintf("nod_%02d", i)
		nodeIDs[i] = id
		if err := sys.UpsertNode(ctx, &core.Node{
			ID: id, Name: id, Status: core.NodeOnline, Worker: true,
			BackendIP: fmt.Sprintf("100.64.0.%d", i+1), CertSerial: fmt.Sprintf("ser_%d", i),
		}); err != nil {
			b.Fatal(err)
		}
	}
	hist := make([]store.NodeMetricPoint, 0, numNodes*histRowsPerNode)
	for m := range histRowsPerNode {
		t := baseTime.Add(time.Duration(m) * time.Minute)
		for _, id := range nodeIDs {
			hist = append(hist, store.NodeMetricPoint{
				NodeID: id, At: t, Detailed: true,
				TotalMB: 16384, UsedMB: 4096 + m, WorkloadsMB: 2048,
				BuildkitMB: 512, IngressMB: 128, AgentMB: 64,
			})
		}
	}
	if err := sys.PutNodeMetrics(ctx, hist); err != nil {
		b.Fatal(err)
	}

	batch := make([]store.NodeMetricPoint, numNodes)
	step := histRowsPerNode
	since := baseTime

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		step++
		at := baseTime.Add(time.Duration(step) * time.Minute)
		for i, id := range nodeIDs {
			batch[i] = store.NodeMetricPoint{
				NodeID: id, At: at, Detailed: true,
				TotalMB: 16384, UsedMB: 4096 + step, WorkloadsMB: 2048,
				BuildkitMB: 512, IngressMB: 128, AgentMB: 64,
			}
		}
		if err := sys.PutNodeMetrics(ctx, batch); err != nil {
			b.Fatal(err)
		}
		latest, err := sys.LatestNodeMetrics(ctx, since)
		if err != nil {
			b.Fatal(err)
		}
		if len(latest) != numNodes {
			b.Fatalf("latest len = %d, want %d", len(latest), numNodes)
		}
	}
}
