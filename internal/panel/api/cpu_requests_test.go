package api

import (
	"github.com/evumi/berth/internal/core"
	"testing"
)

func TestCPUReservationValidationAndPatch(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	path := "/orgs/" + w.orgA + "/services/" + w.svc
	for _, request := range []int{-1, 1001} {
		w.owner.must(422, "PATCH", path, map[string]any{"resources": map[string]int{"cpu_milli": 1000, "cpu_request_milli": request}}, nil)
	}
	var svc core.Service
	w.owner.must(200, "PATCH", path, map[string]any{"resources": map[string]int{"cpu_request_milli": 250}}, &svc)
	if svc.Resources.CPURequestMilli != 250 || svc.Resources.CPUMilli != 1000 {
		t.Fatalf("reservation patch overwrote hard limit: %+v", svc.Resources)
	}
	w.owner.must(422, "PATCH", path, map[string]any{"resources": map[string]int{"cpu_milli": 200}}, nil)
	w.owner.must(200, "PATCH", path, map[string]any{"resources": map[string]int{"cpu_milli": 200, "cpu_request_milli": 50}}, &svc)
	if svc.Resources.CPURequest() != 50 || svc.Resources.CPUMilli != 200 {
		t.Fatalf("resources=%+v", svc.Resources)
	}
	w.owner.must(200, "PATCH", path, map[string]any{"resources": map[string]int{"cpu_request_milli": 0}}, &svc)
	if svc.Resources.CPURequest() != 100 {
		t.Fatal("zero did not restore automatic reservation")
	}
}
