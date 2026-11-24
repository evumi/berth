package sqlite

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func wafTestRule(code int, name string) core.WAFRule {
	return core.WAFRule{ID: fmt.Sprintf("wfr_%d", code), Code: code, Name: name, Enabled: true, Action: "block", Scope: "all",
		Conditions: []core.WAFCondition{{Field: "path", Op: "under", Values: []string{"/wp-admin"}}},
		Preset:     &core.WAFRulePreset{ID: "wordpress-probes", Version: 1}}
}

// Rules live inside the project's settings JSON: no table of their own, so the same test covers
// the SQLite BLOB and the Postgres BYTEA column.
func TestWAFRulesPersistAndLegacySettingsStillLoad(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "wafrules", 444)
	s := db.Org(g.org.ID)

	v := core.DefaultWAFSettings()
	v.Rules = []core.WAFRule{wafTestRule(970000, "one"), wafTestRule(970004, "two")}
	v.NextRuleCode = 970005
	v.APICompat = true
	must(t, s.PutWAFSettings(ctx, g.project.ID, v))
	got, err := s.WAFSettings(ctx, g.project.ID)
	must(t, err)
	if len(got.Rules) != 2 || got.Rules[1].Code != 970004 || got.NextRuleCode != 970005 || !got.APICompat ||
		got.Rules[0].Preset == nil || got.Rules[0].Preset.ID != "wordpress-probes" || got.Rules[0].Conditions[0].Values[0] != "/wp-admin" {
		t.Fatalf("round trip %+v", got)
	}

	// Invalid rule sets are refused at the store, not only by the API.
	for name, edit := range map[string]func(*core.WAFSettings){
		"code not below next": func(s *core.WAFSettings) { s.NextRuleCode = 970004 },
		"duplicate code":      func(s *core.WAFSettings) { s.Rules[1].Code = 970000 },
		"bad condition":       func(s *core.WAFSettings) { s.Rules[0].Conditions[0].Op = "regex" },
		"code out of range":   func(s *core.WAFSettings) { s.Rules[0].Code = 960000 },
	} {
		bad := *got
		bad.Rules = slices.Clone(got.Rules)
		bad.Rules[0].Conditions = slices.Clone(got.Rules[0].Conditions)
		edit(&bad)
		if err := s.PutWAFSettings(ctx, g.project.ID, bad); !errors.Is(err, core.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if again, _ := s.WAFSettings(ctx, g.project.ID); len(again.Rules) != 2 {
		t.Fatal("a refused write changed the stored rules")
	}

	// Settings written before custom rules existed (no rules, no next code, no api_compat).
	legacy := []byte(`{"production":{"enabled":true,"mode":"block","paranoia":2,"fail_mode":"inherit","response_headers":false},"previews":{"enabled":false,"mode":"log","paranoia":1,"fail_mode":"inherit","response_headers":false},"anomaly_threshold":5,"body_limit_kb":128,"allow_repo_config":false,"exclusions":[]}`)
	if _, err := db.q.ExecContext(ctx, `UPDATE project_waf SET settings = ? WHERE project_id = ?`, legacy, g.project.ID); err != nil {
		t.Fatal(err)
	}
	old, err := s.WAFSettings(ctx, g.project.ID)
	must(t, err)
	if old.Rules == nil || len(old.Rules) != 0 || old.NextRuleCode != core.WAFRuleCodeMin || old.APICompat || !old.Production.Enabled || old.Production.Mode != "block" {
		t.Fatalf("legacy settings %+v", old)
	}
	// And such a project can be updated: the first rule gets the first code.
	out, err := s.UpdateWAFSettings(ctx, g.project.ID, func(w *core.WAFSettings) error {
		w.Rules = append(w.Rules, wafTestRule(w.NextRuleCode, "first"))
		w.NextRuleCode++
		return nil
	})
	must(t, err)
	if out.Rules[0].Code != 970000 || out.NextRuleCode != 970001 {
		t.Fatalf("%+v", out)
	}
}

func TestUpdateWAFSettingsIsAtomic(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "wafatomic", 445)
	s := db.Org(g.org.ID)

	// Concurrent writers never hand out the same code or lose each other's rule.
	const n = 12
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.UpdateWAFSettings(ctx, g.project.ID, func(w *core.WAFSettings) error {
				w.Rules = append(w.Rules, wafTestRule(w.NextRuleCode, "r"))
				w.NextRuleCode++
				return nil
			})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.WAFSettings(ctx, g.project.ID)
	must(t, err)
	codes := map[int]bool{}
	for _, r := range got.Rules {
		codes[r.Code] = true
	}
	if len(got.Rules) != n || len(codes) != n || got.NextRuleCode != core.WAFRuleCodeMin+n {
		t.Fatalf("%d rules, %d distinct codes, next %d", len(got.Rules), len(codes), got.NextRuleCode)
	}

	// An error from fn, or an invalid result, writes nothing.
	boom := errors.New("boom")
	if _, err := s.UpdateWAFSettings(ctx, g.project.ID, func(w *core.WAFSettings) error { w.Rules = nil; return boom }); !errors.Is(err, boom) {
		t.Fatalf("%v", err)
	}
	if _, err := s.UpdateWAFSettings(ctx, g.project.ID, func(w *core.WAFSettings) error { w.AnomalyThreshold = 0; return nil }); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("%v", err)
	}
	again, _ := s.WAFSettings(ctx, g.project.ID)
	if len(again.Rules) != n || again.AnomalyThreshold != 5 {
		t.Fatalf("a failed update wrote: %+v", again)
	}
	if _, err := s.UpdateWAFSettings(ctx, "prj_missing", func(*core.WAFSettings) error { return nil }); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("%v", err)
	}
}
