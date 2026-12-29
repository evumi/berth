package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelengine"
	"github.com/evumi/berth/internal/otelwire"
)

// engineTracer hands spans to a real engine with the headers the agent's plugin manager sends.
func engineTracer(t *testing.T, eng *otelengine.Engine) *batchRecordingEdgeTracer {
	return &batchRecordingEdgeTracer{onIngest: func(p *core.OTelRUMProfile, rid, berthID string, body []byte) {
		r := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		for k, v := range map[string]string{
			otelwire.HeaderOrgID: p.OrgID, otelwire.HeaderProjectID: p.ProjectID, otelwire.HeaderEnvID: p.EnvironmentID,
			otelwire.HeaderServiceID: p.ServiceID, otelwire.HeaderServiceName: p.ServiceName,
			otelwire.HeaderInstanceID: "berth-edge", otelwire.HeaderNodeID: "node_1",
			otelwire.HeaderRequestID: rid, otelwire.HeaderBerthID: berthID,
		} {
			if v != "" {
				r.Header.Set(k, v)
			}
		}
		w := httptest.NewRecorder()
		eng.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Errorf("ingest: %d %s", w.Code, w.Body)
		}
	}}
}

func TestBatchedEdgeSpansKeepTheirRequestIDs(t *testing.T) {
	eng := otelengine.New(context.Background(), otelengine.Config{Version: "v1"})
	defer eng.Close()
	eng.ApplyConfig(otelwire.PluginConfig{NodeID: "node_1", Orgs: []otelwire.OrgConfig{{OrgID: "org_1", Services: []otelwire.ServicePolicy{
		{ServiceID: "svc_1", EnvironmentID: "env_1", ServiceName: "web", StoreNormalRatio: 1, Enabled: true},
	}}}})
	ratio := 1.0
	profile, err := json.Marshal(core.OTelRUMProfile{EdgeTracing: true, TracesSamplerRatio: &ratio,
		OrgID: "org_1", ProjectID: "prj_1", EnvironmentID: "env_1", ServiceID: "svc_1", ServiceName: "web"})
	if err != nil {
		t.Fatal(err)
	}
	f := newFixtureCfg(t, htmlApp(), func(h *agentpb.EdgeHost) {
		h.Protected, h.Toolbar = false, false
		h.OrgId, h.EnvId, h.ServiceId = "org_1", "env_1", "svc_1"
		h.OtelRumJson = profile
	}, func(c *Config) { c.OTel, c.Now = engineTracer(t, eng), time.Now })
	const requests = 10
	for range requests {
		f.do(http.MethodGet, "/", nil, nil)
	}
	ids := map[string]bool{}
	traces := 0
	for deadline := time.Now().Add(5 * time.Second); traces < requests && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		for _, tr := range eng.DrainBatch(1 << 20).Traces {
			traces++
			if tr.RequestID != "" {
				ids[tr.RequestID] = true
			}
		}
	}
	if traces != requests || len(ids) != requests {
		t.Fatalf("%d requests gave %d traces with %d request ids", requests, traces, len(ids))
	}
}

type stalledTracer struct{ batchRecordingEdgeTracer }

func (*stalledTracer) IngestEdgeSpan(ctx context.Context, _ *core.OTelRUMProfile, _, _ string, _ []byte) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestStalledTracerDelaysNoOther(t *testing.T) {
	st := newOTelRUMState(time.Now)
	defer st.close()
	defer st.edgeCancel() // do not wait for the stalled sends
	arrived := make(chan struct{}, 1)
	healthy := &batchRecordingEdgeTracer{onIngest: func(*core.OTelRUMProfile, string, string, []byte) { arrived <- struct{}{} }}
	span := func(tracer OTelEdgeTracer, n int) edgeSpanEntry {
		return edgeSpanEntry{tracer: tracer, profile: &core.OTelRUMProfile{OrgID: "org_1", ServiceID: "svc_1", DeploymentID: fmt.Sprint("dep_", n)},
			host: fmt.Sprintf("app%d.example.com", n), traceID: randHex(16), spanID: randHex(8), method: http.MethodGet, path: "/", status: http.StatusOK}
	}
	stalled := &stalledTracer{}
	for n := range 2 * edgeSpanSendersPerTracer {
		if !st.enqueueEdgeSpan(span(stalled, n)) {
			t.Fatal("span refused")
		}
	}
	if !st.enqueueEdgeSpan(span(healthy, 100)) {
		t.Fatal("span refused")
	}
	select {
	case <-arrived:
	case <-time.After(2 * time.Second):
		t.Fatal("the healthy tracer waited for the stalled one")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if got := st.edgeSends[stalled].senders; got != edgeSpanSendersPerTracer {
		t.Fatalf("%d sends to the stalled tracer at once, want %d", got, edgeSpanSendersPerTracer)
	}
}
