package wafengine

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/corazawaf/coraza/v3"
	"github.com/evumi/berth/internal/core"
)

func withID(p core.WAFProfile, id string) core.WAFProfile {
	p.ID = strings.Repeat(id, 64)
	return p
}

// W2: the profile id hashes every field, so block, timeout and client IP changes made new ids.
// They must not compile a new CRS instance; fields that do change the rules must.
func TestConfigureCompilesOncePerCompileKey(t *testing.T) {
	orig := compile
	defer func() { compile = orig }()
	compiles := 0
	compile = func(p core.WAFProfile) (coraza.WAF, error) { compiles++; return orig(p) }

	base := testProfile()
	e := New("test", 2)
	configure := func(ps ...core.WAFProfile) {
		t.Helper()
		if failed, err := e.Configure(context.Background(), ps); err != nil || len(failed) != 0 {
			t.Fatal(err, failed)
		}
	}
	configure(base)
	if compiles != 1 {
		t.Fatalf("first profile: %d compiles", compiles)
	}

	logMode := withID(base, "1")
	logMode.Block = false
	slow := withID(base, "2")
	slow.TimeoutMS = 200
	closed := withID(base, "3")
	closed.FailClosed = true
	cf := withID(base, "4")
	cf.ClientIP = core.WAFClientIP{Mode: "custom", Header: "X-Real-IP", TrustedCIDRs: []string{"203.0.113.0/24"}}
	// All five ids are new; none changes what compile reads.
	configure(base, logMode, slow, closed, cf)
	if compiles != 1 {
		t.Fatalf("block/timeout/fail mode/client IP: %d compiles, want 1", compiles)
	}
	// The reused rules still behave per profile: the log-mode profile must not block.
	if got := (*e.tab.Load())[logMode.ID].profile.Block; got {
		t.Fatal("log-mode profile took the block setting of the profile it shares rules with")
	}
	if got := (*e.tab.Load())[slow.ID].profile.TimeoutMS; got != 200 {
		t.Fatalf("timeout = %d", got)
	}

	// A fresh engine given a new set also compiles once for a set that differs only in those.
	e2 := New("test", 2)
	compiles = 0
	if _, err := e2.Configure(context.Background(), []core.WAFProfile{base, logMode, slow, closed, cf}); err != nil {
		t.Fatal(err)
	}
	if compiles != 1 {
		t.Fatalf("one configure with five profiles: %d compiles, want 1", compiles)
	}

	// Each field compile does read gets its own instance.
	compiles = 0
	paranoia := withID(base, "5")
	paranoia.Paranoia = 2
	threshold := withID(base, "6")
	threshold.AnomalyThreshold = 9
	body := withID(base, "7")
	body.BodyLimitKB = 64
	resp := withID(base, "8")
	resp.ResponseHeaders = true
	compat := withID(base, "9")
	compat.APICompat = true
	excl := withID(base, "a")
	excl.Exclusions = []core.WAFExclusion{{RuleID: 941100}}
	configure(base, paranoia, threshold, body, resp, compat, excl)
	if compiles != 6 {
		t.Fatalf("%d compiles for six distinct compile inputs, want 6 (the base is already compiled)", compiles)
	}

	// A removed profile's rules are dropped; one re-added later compiles again.
	compiles = 0
	configure(base)
	configure(base, compat)
	if compiles != 1 {
		t.Fatalf("re-adding a dropped profile: %d compiles, want 1", compiles)
	}
}

// Reusing compiled rules must not skip validation of the fields the key leaves out.
func TestReusedRulesStillValidateTheProfile(t *testing.T) {
	base := testProfile()
	bad := withID(base, "1")
	bad.TimeoutMS = 1 // below the minimum; not part of the compile key
	e := New("test", 2)
	failed, err := e.Configure(context.Background(), []core.WAFProfile{base, bad})
	if err != nil || len(failed) != 1 || failed[0].ProfileID != bad.ID {
		t.Fatalf("failed=%+v err=%v", failed, err)
	}
}

// compileKey must ignore exactly the fields compile ignores. When a field is added to
// core.WAFProfile this fails until it is listed on one side, and the check below proves that
// every field on the "compiled" side does change the key.
func TestCompileKeyCoversProfileFields(t *testing.T) {
	compiled := map[string]bool{"Paranoia": true, "AnomalyThreshold": true, "BodyLimitKB": true, "ResponseHeaders": true, "APICompat": true, "SSRF": true, "Exclusions": true, "APIRoutes": true}
	// Rules are judged by the edge and stripped before the engine is configured.
	ignored := map[string]bool{"ID": true, "Block": true, "FailClosed": true, "TimeoutMS": true, "ClientIP": true, "Rules": true}
	typ := reflect.TypeOf(core.WAFProfile{})
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		if compiled[name] == ignored[name] {
			t.Fatalf("core.WAFProfile.%s is not classified: does compile read it? Update compileKey and this test", name)
		}
	}
	base := testProfile()
	key := compileKey(base)
	mutate := map[string]func(*core.WAFProfile){
		"Paranoia": func(p *core.WAFProfile) { p.Paranoia = 3 }, "AnomalyThreshold": func(p *core.WAFProfile) { p.AnomalyThreshold = 7 },
		"BodyLimitKB": func(p *core.WAFProfile) { p.BodyLimitKB = 1 }, "ResponseHeaders": func(p *core.WAFProfile) { p.ResponseHeaders = true },
		"APICompat": func(p *core.WAFProfile) { p.APICompat = true }, "Exclusions": func(p *core.WAFProfile) { p.Exclusions = []core.WAFExclusion{{RuleID: 920420}} },
		"APIRoutes": func(p *core.WAFProfile) { p.APIRoutes = []core.WAFAPIRoute{eventRoute} },
		"SSRF":      func(p *core.WAFProfile) { p.SSRF = core.WAFSSRFBlock },
		"ID":        func(p *core.WAFProfile) { p.ID = "x" }, "Block": func(p *core.WAFProfile) { p.Block = !p.Block },
		"FailClosed": func(p *core.WAFProfile) { p.FailClosed = !p.FailClosed }, "TimeoutMS": func(p *core.WAFProfile) { p.TimeoutMS = 99 },
		"ClientIP": func(p *core.WAFProfile) { p.ClientIP.TrustedCIDRs = []string{"198.51.100.0/24"} },
	}
	for name, f := range mutate {
		p := base
		f(&p)
		if changed := compileKey(p) != key; changed != compiled[name] {
			t.Errorf("%s: key changed=%v, want %v", name, changed, compiled[name])
		}
	}
}

// A profile that validates but does not compile says why: on real hosts an unwritable temp
// directory in the plugin's chroot showed up only as "invalid profile".
func TestConfigureReportsCompileError(t *testing.T) {
	old := compile
	compile = func(core.WAFProfile) (coraza.WAF, error) {
		return nil, errors.New("create file: open /tmp/checkfsfile123:\n read-only file system")
	}
	defer func() { compile = old }()
	p := testProfile()
	failed, err := New("test", 1).Configure(context.Background(), []core.WAFProfile{p})
	if err != nil || len(failed) != 1 || failed[0].Reason != "compile failed: create file: open /tmp/checkfsfile123: read-only file system" {
		t.Fatalf("failed=%+v err=%v", failed, err)
	}
}
