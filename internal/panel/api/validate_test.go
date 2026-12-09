package api

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestSlugify(t *testing.T) {
	tests := map[string]string{
		"Web Frontend":   "web-frontend",
		"  --API__v2!! ": "api-v2",
		"日本語":            "",
		"a":              "a",
		"This is a very long service name that goes on": "this-is-a-very-long-service-name",
	}
	for in, want := range tests {
		if got := slugify(in); got != want {
			t.Errorf("slugify(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidators(t *testing.T) {
	cases := []struct {
		name string
		fn   func(string) bool
		ok   []string
		bad  []string
	}{
		{"image", validImage,
			[]string{"nginx", "nginx:1.27", "ghcr.io/acme/app:v1", "localhost:5000/x/y", "redis@sha256:" + sha64, "my_org/app-name.v2:latest", "app:" + sha64[:40], "library/abc123"},
			[]string{"", "Nginx", "nginx:", "-x", "a b", "--privileged", "x/../y", "nginx:tag with space",
				"sha256:" + sha64, sha64, "0123456789ab", "a1b2c3", "sha256:abc"}},
		{"repo", validRepoURL,
			[]string{"https://github.com/a/b", "https://gitlab.example.com/g/sub/r.git"},
			[]string{"http://github.com/a/b", "git@github.com:a/b.git", "https://u:p@github.com/a/b", "https://github.com/a/b?x=1", "file:///etc", "https://", "ssh://github.com/a"}},
		{"branch", validBranch,
			[]string{"main", "feature/x-1", "release-1.2"},
			[]string{"-x", "a..b", "a b", "x/", "x.lock", ""}},
		{"relpath", validRelPath,
			[]string{"", "app", "services/api/Dockerfile"},
			[]string{"/abs", "../up", "a/../../b", "a//b", ".", "-flag"}},
		{"mount", validMountPath,
			[]string{"/data", "/var/lib/postgresql/data", "/app/uploads"},
			[]string{"/", "data", "/proc", "/sys/fs", "/var/run/docker.sock", "/etc/passwd", "/a/../b", "/a:/b"}},
		{"hostname", validHostname,
			[]string{"example.com", "a.b.example.co", "xn--bcher-kva.example"},
			[]string{"localhost", "1.2.3.4", "*.example.com", "-a.com", "a..com", "UPPER.com", "a_b.com"}},
		{"varkey", validVarKey,
			[]string{"A", "_X", "DATABASE_URL", "K9", "a", "database__client", "discovery.type", "plugins.security.disabled", "A-B", "a.b"},
			[]string{"", "9A", "BERTH_X", "berth_x", "a b", "a=b", ".a", "-a", "a\x00b", strings.Repeat("a", 129)}},
	}
	for _, c := range cases {
		for _, s := range c.ok {
			if !c.fn(s) {
				t.Errorf("%s: %q rejected", c.name, s)
			}
		}
		for _, s := range c.bad {
			if c.fn(s) {
				t.Errorf("%s: %q accepted", c.name, s)
			}
		}
	}
}

const sha64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestGeneratedHostname(t *testing.T) {
	tests := []struct{ svc, env, org, base, ip, want string }{
		{"web", "production", "acme", "berth.dev", "", "web-production.acme.berth.dev"},
		{"web", "pr-12", "acme", "", "203.0.113.5", "web-pr-12-acme.203.0.113.5.sslip.io"},
		{"a23456789012345678901234567890ab", "production", "o23456789012345678901234567890ab", "", "1.1.1.1",
			"a23456789012345678901234567890ab-production-o234567890123456789.1.1.1.1.sslip.io"}, // first label capped at 63
	}
	for _, tc := range tests {
		got := GeneratedHostname(tc.svc, tc.env, tc.org, tc.base, tc.ip)
		if got != tc.want || !validHostname(got) {
			t.Errorf("GeneratedHostname = %q, want %q", got, tc.want)
		}
	}
}

func TestHints(t *testing.T) {
	base := func() core.Service {
		s := core.Service{Port: 8080, Public: true, Health: core.HealthCheck{Path: "/health"}, Replicas: 2}
		s.Defaults()
		return s
	}
	tests := []struct {
		name string
		mut  func(*core.Service)
		want string
	}{
		{"public no port", func(s *core.Service) { s.Port = 0 }, "public_without_port"},
		{"no health", func(s *core.Service) { s.Health.Path = "" }, "no_health_path"},
		{"stateful", func(s *core.Service) { s.Stateful = true; s.Strategy = core.StrategyRecreate }, "stateful_recreate"},
		{"recreate", func(s *core.Service) { s.Strategy = core.StrategyRecreate }, "recreate_downtime"},
		{"single recreate", func(s *core.Service) { s.Replicas = 1; s.Strategy = core.StrategyRecreate }, "single_replica_recreate"},
		{"single", func(s *core.Service) { s.Replicas = 1 }, "single_replica"},
		{"volumes", func(s *core.Service) { s.Volumes = []core.Volume{{Name: "d", MountPath: "/d"}} }, "volumes_not_stateful"},
		{"drain", func(s *core.Service) { s.DrainSecs = 1 }, "short_drain"},
		{"start timeout", func(s *core.Service) { s.Health.StartTimeoutSecs = 1 }, "start_timeout_too_short"},
	}
	clean := base()
	if hs := Hints(&clean); len(hs) != 0 {
		t.Fatalf("clean service has hints: %+v", hs)
	}
	for _, tc := range tests {
		s := base()
		tc.mut(&s)
		found := false
		for _, h := range Hints(&s) {
			found = found || h.Code == tc.want
			if h.Message == "" || (h.Level != "warn" && h.Level != "info") {
				t.Errorf("bad hint %+v", h)
			}
		}
		if !found {
			t.Errorf("%s: missing %s in %+v", tc.name, tc.want, Hints(&s))
		}
	}
}

func TestErrorMapping(t *testing.T) {
	tests := []struct {
		err    error
		status int
		code   string
	}{
		{core.ErrNotFound, 404, "not_found"},
		{errors.Join(errors.New("x"), core.ErrConflict), 409, "conflict"},
		{core.ErrInvalid, 422, "invalid"},
		{core.ErrForbidden, 403, "forbidden"},
		{core.ErrUnauthorized, 401, "unauthorized"},
		{core.ErrQuotaExceeded, 429, "quota_exceeded"},
		{errors.New("db exploded with secret=abc"), 500, "internal"},
		{&http.MaxBytesError{Limit: 1}, 413, "too_large"},
		{invalid("f", "m"), 422, "invalid"},
	}
	for _, tc := range tests {
		e := mapError(tc.err)
		if e.Status != tc.status || e.Code != tc.code {
			t.Errorf("%v -> %d %s", tc.err, e.Status, e.Code)
		}
		if e.Status == 500 && e.Message != "internal error" {
			t.Errorf("internal error text leaked: %q", e.Message)
		}
	}
}

func TestNormalizeServiceExtraPortsAndOTel(t *testing.T) {
	base := func() core.Service {
		s := core.Service{
			Name:   "collector",
			Slug:   "collector",
			Source: core.Source{Type: core.SourceImage, Image: "nginx:1.27"},
			Port:   3000,
		}
		s.Defaults()
		return s
	}

	// ExtraPorts canonicalized ascending.
	s := base()
	s.ExtraPorts = []int{4318, 4317}
	if err := normalizeService(&s); err != nil {
		t.Fatalf("valid extra_ports rejected: %v", err)
	}
	if len(s.ExtraPorts) != 2 || s.ExtraPorts[0] != 4317 || s.ExtraPorts[1] != 4318 {
		t.Fatalf("extra_ports not sorted: %v", s.ExtraPorts)
	}

	// Platform services reject extra_ports and non-off OTel.
	plat := base()
	plat.Platform = core.PlatformValkey
	plat.ExtraPorts = []int{4317}
	if err := normalizeService(&plat); err == nil {
		t.Fatal("platform service accepted extra_ports")
	}
	plat = base()
	plat.Platform = core.PlatformValkey
	plat.OTel = &core.ServiceOTel{Mode: core.OTelModeAuto}
	if err := normalizeService(&plat); err == nil {
		t.Fatal("platform service accepted otel mode=auto")
	}
	plat.OTel = &core.ServiceOTel{Mode: core.OTelModeOff}
	if err := normalizeService(&plat); err != nil {
		t.Fatalf("platform service rejected otel mode=off: %v", err)
	}
}

func TestNormalizeServiceRunUser(t *testing.T) {
	for user, ok := range map[string]bool{"": true, "1000": true, "1000:1000": true, "node": true, "a b": false, "x;y": false, "1:2:3": false} {
		s := core.Service{Name: "app", Slug: "app", Source: core.Source{Type: core.SourceImage, Image: "nginx:1.27"}, Port: 3000, User: user}
		s.Defaults()
		if err := normalizeService(&s); (err == nil) != ok {
			t.Errorf("user %q: err %v, want ok=%v", user, err, ok)
		}
	}
}

// A new service with a volume and no stop grace gets 30 s; without a volume 10 s; an explicit
// value is kept; a PATCH that leaves the stored value alone never changes it.
func TestServiceStopGraceDefaultByVolumes(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	create := func(name string, extra map[string]any) core.Service {
		body := map[string]any{"name": name, "source": map[string]any{"type": "image", "image": "example/app:1"}, "port": 8080}
		for k, v := range extra {
			body[k] = v
		}
		var svc core.Service
		c.must(201, "POST", base, body, &svc)
		return svc
	}
	vol := []any{map[string]any{"name": "data", "mount_path": "/data"}}
	if s := create("stateful", map[string]any{"volumes": vol}); s.StopGrace != 30 {
		t.Fatalf("volume service stop grace = %d, want 30", s.StopGrace)
	}
	if s := create("plain", nil); s.StopGrace != 10 {
		t.Fatalf("plain service stop grace = %d, want 10", s.StopGrace)
	}
	if s := create("explicit", map[string]any{"volumes": vol, "stop_grace_seconds": 5}); s.StopGrace != 5 {
		t.Fatalf("explicit stop grace = %d, want 5", s.StopGrace)
	}
	// An existing service keeps its 10 s when a volume is added later.
	plain := create("later", nil)
	var got core.Service
	c.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+plain.ID, map[string]any{"volumes": vol}, &got)
	if got.StopGrace != 10 {
		t.Fatalf("existing service stop grace = %d, want 10", got.StopGrace)
	}
}
