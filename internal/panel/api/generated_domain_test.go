package api

import (
	"context"
	"sync"
	"testing"
)

// Concurrent deployment requests must not give a service two generated hostnames in one
// environment (the second used to get a random-suffixed name after the hostname collision).
func TestEnsureGeneratedDomainConcurrent(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	svc, err := os.Service(ctx, w.svc)
	if err != nil {
		t.Fatal(err)
	}
	env, err := os.Environment(ctx, w.preview)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = h.s.ensureGeneratedDomain(ctx, os, svc, env)
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("ensureGeneratedDomain: %v", err)
		}
	}
	ds, _ := os.Domains(ctx, svc.ID, env.ID)
	n := 0
	for _, d := range ds {
		if d.Generated {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d generated domains: %+v", n, ds)
	}
}
