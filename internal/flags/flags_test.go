package flags

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/configdoc"
)

func TestSharedVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "sdk", "testdata", "flag-vectors.json"))
	if err != nil {
		t.Fatalf("read flag-vectors.json: %v", err)
	}
	var vec struct {
		Buckets []struct {
			Input  string `json:"input"`
			Bucket int    `json:"bucket"`
		} `json:"buckets"`
		Cases []struct {
			Name    string      `json:"name"`
			Flag    Flag        `json:"flag"`
			Context EvalContext `json:"context"`
			Expect  struct {
				Enabled bool            `json:"enabled"`
				Variant string          `json:"variant"`
				Value   json.RawMessage `json:"value"`
				Reason  Reason          `json:"reason"`
				RuleID  string          `json:"rule_id"`
			} `json:"expect"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &vec); err != nil {
		t.Fatalf("decode vectors: %v", err)
	}
	for _, b := range vec.Buckets {
		if got := Bucket10000(b.Input); got != b.Bucket {
			t.Errorf("Bucket10000(%q) = %d, want %d", b.Input, got, b.Bucket)
		}
	}
	for _, tc := range vec.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			got := Evaluate(NormalizeFlag(tc.Flag), tc.Context)
			if got.Enabled != tc.Expect.Enabled || got.Variant != tc.Expect.Variant || got.Reason != tc.Expect.Reason || got.RuleID != tc.Expect.RuleID {
				t.Fatalf("got %+v, want %+v", got, tc.Expect)
			}
			gotVal, _ := configdoc.Canonical([]byte(`{"v":`+string(got.Value)+`}`), "v")
			wantVal, _ := configdoc.Canonical([]byte(`{"v":`+string(tc.Expect.Value)+`}`), "v")
			if !bytes.Equal(gotVal, wantVal) {
				t.Fatalf("value = %s, want %s", got.Value, tc.Expect.Value)
			}
		})
	}
}

func TestRampMonotonicityNoArmReshuffle(t *testing.T) {
	base := Flag{
		Key:      "search_ranker",
		Status:   StatusRunning,
		Salt:     "fixed_salt_123456",
		Variants: map[string]int{"fast": 1, "accurate": 2, "hybrid": 1},
	}
	assigned := map[string]string{}
	for _, pct := range []float64{1, 5, 10, 25, 50, 75, 100} {
		f := base
		f.Percentage = pct
		for i := range 2000 {
			sub := fmt.Sprintf("usr_%d", i)
			res := Evaluate(f, EvalContext{Subject: sub})
			if prev, ok := assigned[sub]; ok {
				if res.Variant != prev {
					t.Fatalf("subject %s moved from %q to %q when ramping to %.2f%%", sub, prev, res.Variant, pct)
				}
			} else if res.Enabled {
				assigned[sub] = res.Variant
			}
		}
	}
	if len(assigned) != 2000 {
		t.Fatalf("at 100%% got %d assigned, want 2000", len(assigned))
	}
}

func TestHoldoutGuardrails(t *testing.T) {
	started := Flag{
		Key:             "holdout_exp",
		Status:          StatusRunning,
		Percentage:      20,
		Variants:        map[string]int{"a": 1, "b": 1},
		Salt:            "salt_aaaaaaaa",
		HoldoutRequired: true,
	}
	if err := ValidateFlag(started); err != nil {
		t.Fatalf("valid started holdout flag rejected: %v", err)
	}
	// Raising percentage is allowed.
	raised := started
	raised.Percentage = 50
	if err := ValidateTransition(&started, raised); err != nil {
		t.Fatalf("raising percentage rejected: %v", err)
	}
	cases := []struct {
		name string
		edit func(f *Flag)
	}{
		{"turn off holdout", func(f *Flag) { f.HoldoutRequired = false }},
		{"set internal_variant", func(f *Flag) { f.InternalVariant = "a" }},
		{"complete", func(f *Flag) { f.Status = StatusCompleted }},
		{"percentage 100", func(f *Flag) { f.Percentage = 100 }},
		{"back to off", func(f *Flag) { f.Status = StatusOff }},
		{"lower percentage", func(f *Flag) { f.Percentage = 10 }},
		{"change variants", func(f *Flag) { f.Variants = map[string]int{"a": 2, "b": 1} }},
		{"rotate salt", func(f *Flag) { f.Salt = "salt_bbbbbbbb" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			next := started
			next.Variants = map[string]int{"a": 1, "b": 1}
			tc.edit(&next)
			if err := ValidateTransition(&started, next); err == nil {
				t.Fatalf("expected holdout transition error for %s", tc.name)
			}
		})
	}
	// Deleting a running holdout flag via Canonical must fail.
	if _, _, err := Canonical(Document{}, &Document{Flags: []Flag{started}}); err == nil {
		t.Fatal("expected error deleting running holdout_required flag")
	}
	// Holdout flags forbid 100% or un-sampled rules, and forbid mutating rules/overrides while running.
	fullRule := started
	fullRule.Rules = []Rule{{
		ID:         "all_en",
		Conditions: []Condition{{Attribute: "locale", Op: OpEq, Values: []string{"en"}}},
		Variant:    "a",
	}}
	if err := ValidateTransition(nil, fullRule); err == nil {
		t.Fatal("expected error for holdout rule without percentage < 100")
	}
	pct100 := 100.0
	fullRule.Rules[0].Percentage = &pct100
	if err := ValidateTransition(nil, fullRule); err == nil {
		t.Fatal("expected error for holdout rule with percentage == 100")
	}
	pct50 := 50.0
	fullRule.Rules[0].Percentage = &pct50
	if err := ValidateTransition(nil, fullRule); err != nil {
		t.Fatalf("expected holdout rule with 50%% to be allowed on create: %v", err)
	}
	mutOverrides := started
	mutOverrides.Overrides = map[string]string{"usr_99": "a"}
	if err := ValidateTransition(&started, mutOverrides); err == nil {
		t.Fatal("expected error mutating overrides on running holdout flag")
	}
	mutRules := started
	mutRules.Rules = fullRule.Rules
	if err := ValidateTransition(&started, mutRules); err == nil {
		t.Fatal("expected error mutating rules on running holdout flag")
	}
}

func TestReservedKeysAndEvalBounds(t *testing.T) {
	for _, key := range []string{"evaluate", "versions", "rollback"} {
		if err := ValidateFlag(Flag{Key: key, Status: StatusOff, Salt: "salt_12345678"}); err == nil {
			t.Fatalf("expected reserved flag key %q to be rejected", key)
		}
	}
	tooManySubjects := make([]string, MaxEvalSubjects+1)
	for i := range tooManySubjects {
		tooManySubjects[i] = fmt.Sprintf("u_%d", i)
	}
	if err := ValidateEvalInput(EvalContext{Subjects: tooManySubjects}, nil); err == nil {
		t.Fatal("expected ValidateEvalInput to reject >MaxEvalSubjects")
	}
	tooManyKeys := make([]string, MaxFlags+1)
	for i := range tooManyKeys {
		tooManyKeys[i] = fmt.Sprintf("k_%d", i)
	}
	if err := ValidateEvalInput(EvalContext{Subject: "u_1"}, tooManyKeys); err == nil {
		t.Fatal("expected ValidateEvalInput to reject >MaxFlags keys")
	}
}

func TestScanWarningsIgnoresFlagKeyFieldButWarnsPayloads(t *testing.T) {
	_, canon, err := Canonical(Document{Flags: []Flag{{
		Key:        "search_ranker_exp",
		Status:     StatusRunning,
		Percentage: 50,
		Salt:       "salt_12345678",
	}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if warns := ScanWarnings(canon); len(warns) != 0 {
		t.Fatalf("unexpected warnings for normal long flag key: %+v", warns)
	}

	_, canonSecret, err := Canonical(Document{Flags: []Flag{{
		Key:        "checkout_v2",
		Status:     StatusRunning,
		Percentage: 10,
		Salt:       "salt_12345678",
		Payloads:   map[string]json.RawMessage{"treatment": json.RawMessage(`{"api_key":"x9K2mP7qR4vW8nZ1bC5dF"}`)},
	}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if warns := ScanWarnings(canonSecret); len(warns) == 0 {
		t.Fatal("expected secret warning for payload api_key")
	}
}

func TestClientExposedProjection(t *testing.T) {
	doc := Document{
		Flags: []Flag{
			{Key: "server_only", Status: StatusRunning, Percentage: 100, Salt: "salt_11111111", ClientExposed: false},
			{Key: "ui_banner", Status: StatusRunning, Percentage: 50, Salt: "salt_22222222", InternalVariant: "treatment", ClientExposed: true},
		},
	}
	raw, err := ClientExposedDocument(doc)
	if err != nil {
		t.Fatalf("ClientExposedDocument: %v", err)
	}
	parsed, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(parsed.Flags) != 1 || parsed.Flags[0].Key != "ui_banner" {
		t.Fatalf("got flags %+v, want only ui_banner", parsed.Flags)
	}
	if parsed.Flags[0].InternalVariant != "" {
		t.Fatalf("internal_variant leaked to edge: %q", parsed.Flags[0].InternalVariant)
	}
}

type fakeSource struct {
	mu      sync.Mutex
	tok     string
	snap    Snapshot
	changed chan struct{}
}

func (f *fakeSource) LookupFlags(_ *http.Request, token string) (string, Snapshot, <-chan struct{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if token != f.tok {
		return "", Snapshot{}, nil, configdoc.ErrUnauthorized
	}
	return "env_1", f.snap, f.changed, nil
}

func (f *fakeSource) set(doc Document, ver int64) {
	_, canon, err := Canonical(doc, nil)
	if err != nil {
		panic(err)
	}
	f.mu.Lock()
	f.snap = Snapshot{Version: ver, Digest: Digest(canon), Doc: canon}
	if f.changed != nil {
		close(f.changed)
	}
	f.changed = make(chan struct{})
	f.mu.Unlock()
}

func TestHTTPHandler(t *testing.T) {
	tok, err := configdoc.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	src := &fakeSource{tok: tok, changed: make(chan struct{})}
	src.set(Document{Flags: []Flag{{
		Key:             "new_nav",
		Status:          StatusRunning,
		Percentage:      0,
		Salt:            "salt_12345678",
		Overrides:       map[string]string{"u_vip": "treatment"},
		InternalVariant: "treatment",
	}}}, 1)

	h := &Handler{Source: src, Limiter: &configdoc.Limiter{Rate: 100, Burst: 100}}

	// Unauthorized without token.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/flags", nil))
	if rec.Code != 401 {
		t.Fatalf("no auth: got %d, want 401", rec.Code)
	}

	// GET /v1/flags returns canonical doc + ETag + Berth-Flags-Version.
	req := httptest.NewRequest("GET", "/v1/flags", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Header().Get("Berth-Flags-Version") != "1" {
		t.Fatalf("GET /v1/flags: code=%d ver=%q body=%s", rec.Code, rec.Header().Get("Berth-Flags-Version"), rec.Body.String())
	}
	etag := rec.Header().Get("ETag")

	// 304 when unchanged.
	req = httptest.NewRequest("GET", "/v1/flags", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("If-None-Match", etag)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 304 {
		t.Fatalf("304 check: got %d", rec.Code)
	}

	// GET /v1/flags/{key}
	req = httptest.NewRequest("GET", "/v1/flags/new_nav", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("GET single flag: got %d %s", rec.Code, rec.Body.String())
	}

	// GET /v1/flags/nonexistent with matching ETag MUST return 404, not 304.
	req = httptest.NewRequest("GET", "/v1/flags/nonexistent", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("If-None-Match", etag)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("GET nonexistent flag with matching ETag: got %d, want 404", rec.Code)
	}

	// POST /v1/flags/evaluate rejects >MaxFlags keys with 400.
	manyKeys := make([]string, MaxFlags+1)
	for i := range manyKeys {
		manyKeys[i] = fmt.Sprintf("k_%d", i)
	}
	badEvalBody, _ := json.Marshal(map[string]any{"subject": "u_1", "keys": manyKeys})
	req = httptest.NewRequest("POST", "/v1/flags/evaluate", bytes.NewReader(badEvalBody))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("POST evaluate with too many keys: got %d, want 400", rec.Code)
	}

	// POST /v1/flags/evaluate
	req = httptest.NewRequest("POST", "/v1/flags/evaluate", bytes.NewBufferString(`{"subject":"u_vip","keys":["new_nav","missing"]}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("POST evaluate: got %d %s", rec.Code, rec.Body.String())
	}
	var evalOut evaluateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &evalOut); err != nil {
		t.Fatal(err)
	}
	if !evalOut.Flags["new_nav"].Enabled || evalOut.Flags["new_nav"].Reason != ReasonOverride {
		t.Fatalf("unexpected new_nav eval: %+v", evalOut.Flags["new_nav"])
	}
	if evalOut.Flags["missing"].Enabled || evalOut.Flags["missing"].Reason != ReasonNotFound {
		t.Fatalf("unexpected missing eval: %+v", evalOut.Flags["missing"])
	}

	// Long poll wakes up immediately when flags change.
	done := make(chan int, 1)
	go func() {
		r := httptest.NewRequest("GET", "/v1/flags?wait=5", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		r.Header.Set("If-None-Match", etag)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		done <- w.Code
	}()
	time.Sleep(40 * time.Millisecond)
	src.set(Document{Flags: []Flag{{Key: "new_nav", Status: StatusCompleted, Percentage: 100, Salt: "salt_12345678"}}}, 2)
	select {
	case code := <-done:
		if code != 200 {
			t.Fatalf("long poll woke with %d, want 200", code)
		}
	case <-time.After(time.Second):
		t.Fatal("long poll did not wake on update")
	}
}
