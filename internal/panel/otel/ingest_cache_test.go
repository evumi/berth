package otel

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/panel/store"
)

type countingOrgStore struct {
	store.OrgStore
	org         *core.Org
	services    map[string]*core.Service
	deployments map[string]*core.Deployment
	svcCalls    atomic.Int64
	depCalls    atomic.Int64
}

func (c *countingOrgStore) Get(context.Context) (*core.Org, error) {
	return c.org, nil
}

func (c *countingOrgStore) Service(_ context.Context, id string) (*core.Service, error) {
	c.svcCalls.Add(1)
	if s, ok := c.services[id]; ok {
		return s, nil
	}
	return nil, core.ErrNotFound
}

func (c *countingOrgStore) Deployment(_ context.Context, id string) (*core.Deployment, error) {
	c.depCalls.Add(1)
	if d, ok := c.deployments[id]; ok {
		return d, nil
	}
	return nil, core.ErrNotFound
}

type countingRootStore struct {
	store.Store
	orgs map[string]*countingOrgStore
}

func (s *countingRootStore) Org(orgID string) store.OrgStore { return s.orgs[orgID] }
func (s *countingRootStore) System() store.SystemStore       { return &countingSysStore{} }

type countingSysStore struct{ store.SystemStore }

func (*countingSysStore) SystemSetting(context.Context, string) ([]byte, error) {
	return nil, core.ErrNotFound
}

func gzipBatch(t *testing.T, b otelwire.UplinkBatch) []byte {
	t.Helper()
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestIngestOrgScopedMetadataCacheAndTTL(t *testing.T) {
	ctx := context.Background()
	cur := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

	orgA := &countingOrgStore{
		org: &core.Org{ID: "org_a", Slug: "org-a"},
		services: map[string]*core.Service{
			"svc_1": {ID: "svc_1", ProjectID: "prj_a"},
		},
		deployments: map[string]*core.Deployment{
			"dep_1": {ID: "dep_1", CommitSHA: "aaa111", CreatedAt: cur.Add(-time.Hour)},
		},
	}
	orgB := &countingOrgStore{
		org: &core.Org{ID: "org_b", Slug: "org-b"},
		services: map[string]*core.Service{
			"svc_1": {ID: "svc_1", ProjectID: "prj_b"}, // same service ID, different org!
		},
		deployments: map[string]*core.Deployment{
			"dep_1": {ID: "dep_1", CommitSHA: "bbb222", CreatedAt: cur.Add(-2 * time.Hour)},
		},
	}

	ft := newFakeTelemetry()
	mgr := New(Config{
		Store:     &countingRootStore{orgs: map[string]*countingOrgStore{"org_a": orgA, "org_b": orgB}},
		Telemetry: ft,
		Now:       func() time.Time { return cur },
	})

	send := func(batchID, orgID string) {
		t.Helper()
		payload := gzipBatch(t, otelwire.UplinkBatch{
			Traces: []otelwire.TraceBundle{{
				OrgID: orgID, ServiceID: "svc_1", EnvironmentID: "env_1", DeploymentID: "dep_1",
				TraceID: "11111111111111111111111111111111", StartedAtNS: cur.UnixNano(), DurationUS: 1000,
			}},
		})
		ack := mgr.HandleBatch(ctx, "nod_1", &agentpb.OtelTelemetryBatch{BatchId: batchID, GzipPayload: payload})
		if !ack.GetAccepted() {
			t.Fatalf("batch %s rejected", batchID)
		}
	}

	// Send 5 batches for org_a within TTL: only 1 Service() and 1 Deployment() lookup total.
	for i := range 5 {
		send("b-a-"+string(rune('0'+i)), "org_a")
	}
	if orgA.svcCalls.Load() != 1 || orgA.depCalls.Load() != 1 {
		t.Fatalf("orgA calls = (svc=%d, dep=%d), want (1, 1)", orgA.svcCalls.Load(), orgA.depCalls.Load())
	}

	// Send batch for org_b with identical IDs: must NOT reuse org_a's cache!
	send("b-b-0", "org_b")
	if orgB.svcCalls.Load() != 1 || orgB.depCalls.Load() != 1 {
		t.Fatalf("orgB calls = (svc=%d, dep=%d), want (1, 1)", orgB.svcCalls.Load(), orgB.depCalls.Load())
	}
	ft.mu.Lock()
	lastTrace := ft.traces[len(ft.traces)-1]
	ft.mu.Unlock()
	if lastTrace.ProjectID != "prj_b" || lastTrace.CommitSHA != "bbb222" {
		t.Fatalf("org_b trace leaked org_a metadata: %+v", lastTrace)
	}

	// Advance past 60s TTL: cache expires and re-fetches once.
	cur = cur.Add(61 * time.Second)
	send("b-a-after-ttl", "org_a")
	if orgA.svcCalls.Load() != 2 || orgA.depCalls.Load() != 2 {
		t.Fatalf("orgA calls after TTL = (svc=%d, dep=%d), want (2, 2)", orgA.svcCalls.Load(), orgA.depCalls.Load())
	}
}
