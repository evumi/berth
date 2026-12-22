package otel

import (
	"context"
	"fmt"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/otelstore"
)

// One small envelope naming a map under many paths must not cost one decode per path.
func TestSentryEnvelopeAliasedSourceMapDecodedOnce(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org_sm", Slug: "smorg", Name: "SM"}, "usr_1", nil); err != nil {
		t.Fatal(err)
	}
	proj := &core.Project{ID: "prj_sm", OrgID: "org_sm", Slug: "web", Name: "Web"}
	env, err := st.Org("org_sm").CreateProject(ctx, proj)
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ID: "svc_sm", ProjectID: proj.ID, Slug: "frontend", Name: "Frontend", Kind: core.ServiceHTTP}
	if err := st.Org("org_sm").CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	tel, err := otelstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer tel.Close()
	mgr := New(Config{Store: st, Telemetry: tel, Now: func() time.Time { return now }})

	dsn, err := mgr.CreateOrRotateSentryDSN(ctx, "org_sm", svc.ID, env.ID, "usr_1")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(dsn.DSN)
	if err != nil {
		t.Fatal(err)
	}
	// Nearly 5 MiB of mappings, the largest upload accepted; too large for the cache to keep.
	mappings := strings.Repeat(strings.Repeat("CAAC,", 200)+"CAAC;", (otelstore.MaxSourceMapRawBytes-200)/1005)
	smJSON := `{"version":3,"sources":["src/a.ts"],"names":[],"mappings":"` + mappings + `"}`
	if _, err := mgr.UploadSourceMaps(ctx, "org_sm", svc.ID, "v1", "", "usr_1", []SourceMapUploadFile{{Path: "/x.js", Map: smJSON}}); err != nil {
		t.Fatal(err)
	}

	frames := make([]string, MaxSentryEnvelopeMaps)
	for i := range frames {
		frames[i] = fmt.Sprintf(`{"filename":"d%d/x.js","lineno":1,"colno":2}`, i)
	}
	ev := `{"release":"v1","exception":{"values":[{"type":"E","value":"v","stacktrace":{"frames":[` + strings.Join(frames, ",") + `]}}]}}`
	envelope := []byte(`{"dsn":"` + dsn.DSN + `"}` + "\n" + `{"type":"event"}` + "\n" + ev + "\n")

	ingest := func() (time.Duration, uint64) {
		var a, b runtime.MemStats
		runtime.ReadMemStats(&a)
		start := time.Now()
		if _, err := mgr.IngestSentryPayload(ctx, dsn.ProjectNum, u.User.Username(), envelope, "", true); err != nil {
			t.Fatal(err)
		}
		d := time.Since(start)
		runtime.ReadMemStats(&b)
		return d, (b.TotalAlloc - a.TotalAlloc) >> 20
	}
	firstTime, firstMiB := ingest()
	nextTime, nextMiB := ingest()
	t.Logf("envelope %d bytes: first %v %d MiB, next %v %d MiB", len(envelope), firstTime, firstMiB, nextTime, nextMiB)
	// One decode of this map allocates about 70 MiB.
	if firstMiB > 150 {
		t.Errorf("first envelope allocated %d MiB: the map was decoded more than once", firstMiB)
	}
	if nextMiB > 150 {
		t.Errorf("next envelope allocated %d MiB", nextMiB)
	}

	issues, err := mgr.ServiceErrors(ctx, "org_sm", svc.ID, env.ID, ErrorFilter{})
	if err != nil || len(issues.Items) != 1 {
		t.Fatalf("ServiceErrors: %+v, %v", issues, err)
	}
	det, err := mgr.ErrorDetail(ctx, "org_sm", issues.Items[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(det.SampleStacktrace, "src/a.ts:"); n != len(frames) {
		t.Fatalf("symbolicated %d of %d frames:\n%s", n, len(frames), det.SampleStacktrace)
	}
}
