package edge

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// Body buffering is shared by the node: one organization's slow uploads must leave room for the
// requests of the others.
func TestSlowUploadsLeaveBufferingRoomForOtherOrgs(t *testing.T) {
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	s := core.DefaultWAFSettings()
	s.Production.Enabled, s.Production.FailMode = true, "closed"
	b, _ := json.Marshal(core.EffectiveWAF(p, s, core.EnvProduction, nil))
	srv := New(Config{WAF: &budgetWAF{budgets: map[int]time.Duration{}}})
	if err := srv.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{
		{Host: "a.example.com", OrgId: "org_a", WafProfileJson: b},
		{Host: "b.example.com", OrgId: "org_b", WafProfileJson: b},
	}}); err != nil {
		t.Fatal(err)
	}
	a, other := srv.tab.Load().hosts["a.example.com"], srv.tab.Load().hosts["b.example.com"]

	var writers []*io.PipeWriter
	var wg sync.WaitGroup
	var refused sync.WaitGroup
	refused.Add(2 * wafBufferingMax)
	for range 2 * wafBufferingMax {
		pr, pw := io.Pipe()
		writers = append(writers, pw)
		wg.Go(func() {
			defer refused.Done()
			srv.inspectWAF(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "http://a.example.com/upload", pr), a, "slow")
		})
	}
	defer wg.Wait()
	defer func() {
		for _, w := range writers {
			_ = w.Close()
		}
	}()
	// Every upload has either been refused or is waiting for its body.
	deadline := time.Now().Add(4 * time.Second)
	for settled := int64(0); settled < 2*wafBufferingMax; {
		settled = srv.wafBuffering.Load() + int64(srv.WAFQueue().RejectedBuffering)
		if time.Now().After(deadline) {
			t.Fatalf("only %d uploads settled", settled)
		}
		time.Sleep(5 * time.Millisecond)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://b.example.com/form", strings.NewReader("x=1"))
	if !srv.inspectWAF(rec, req, other, "other") {
		t.Fatalf("another organization's request was refused: %d", rec.Code)
	}
}
