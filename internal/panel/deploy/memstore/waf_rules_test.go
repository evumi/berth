package memstore

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// The in-memory store serialises UpdateWAFSettings like the SQL stores' transaction, applies the
// legacy defaults and is org-scoped.
func TestUpdateWAFSettings(t *testing.T) {
	ctx := context.Background()
	db := New()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	must(db.System().CreateOrg(ctx, &core.Org{ID: "a"}, "u", nil))
	must(db.System().CreateOrg(ctx, &core.Org{ID: "b"}, "u", nil))
	_, e := db.Org("a").CreateProject(ctx, &core.Project{ID: "pa", Slug: "pa"})
	must(e)
	rule := func(code int) core.WAFRule {
		return core.WAFRule{ID: "wfr", Code: code, Name: "r", Enabled: true, Action: "log", Scope: "all",
			Conditions: []core.WAFCondition{{Field: "method", Op: "in", Values: []string{"GET"}}}}
	}
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := db.Org("a").UpdateWAFSettings(ctx, "pa", func(s *core.WAFSettings) error {
				r := rule(s.NextRuleCode)
				r.ID = "wfr_" + string(rune('a'+s.NextRuleCode-core.WAFRuleCodeMin))
				s.Rules = append(s.Rules, r)
				s.NextRuleCode++
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	got, err := db.Org("a").WAFSettings(ctx, "pa")
	must(err)
	if len(got.Rules) != 10 || got.NextRuleCode != core.WAFRuleCodeMin+10 {
		t.Fatalf("%d rules, next %d", len(got.Rules), got.NextRuleCode)
	}
	if _, err := db.Org("b").UpdateWAFSettings(ctx, "pa", func(*core.WAFSettings) error { t.Fatal("ran"); return nil }); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("other org: %v", err)
	}
	boom := errors.New("boom")
	if _, err := db.Org("a").UpdateWAFSettings(ctx, "pa", func(s *core.WAFSettings) error { s.Rules = nil; return boom }); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if again, _ := db.Org("a").WAFSettings(ctx, "pa"); len(again.Rules) != 10 {
		t.Fatal("a failed update wrote")
	}
}
