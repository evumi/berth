package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/registrycheck"
)

// fakeRegistryServer answers the anonymous token flow: public repositories get a manifest,
// anything else is refused at the manifest.
func fakeRegistryServer(t *testing.T, private bool) (*httptest.Server, string) {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/":
			w.Header().Set("Www-Authenticate", `Bearer realm="`+srv.URL+`/token",service="fake"`)
			w.WriteHeader(401)
		case r.URL.Path == "/token":
			_, _ = w.Write([]byte(`{"token":"anon"}`))
		case private:
			w.WriteHeader(401)
		default:
			w.WriteHeader(200)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, strings.TrimPrefix(srv.URL, "https://")
}

func checkerFor(srv *httptest.Server) *registrycheck.Checker {
	c := srv.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return registrycheck.NewWith(c, 2*time.Second)
}

type registryCheckBody struct {
	Host          string `json:"host"`
	Public        any    `json:"public"`
	HasCredential bool   `json:"has_credential"`
	Reason        string `json:"reason"`
}

func TestRegistryCheck(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	pub, pubHost := fakeRegistryServer(t, false)
	priv, privHost := fakeRegistryServer(t, true)
	check := func(c *client, org, image string) registryCheckBody {
		var out registryCheckBody
		c.must(200, "POST", "/orgs/"+org+"/registry/check", map[string]string{"image": image}, &out)
		return out
	}
	member := h.login("member@example.com", "member password")

	// Public registry image, no credential saved.
	h.s.d.RegistryChecker = checkerFor(pub)
	if got := check(member, w.orgA, pubHost+"/acme/app:1"); got.Public != true || got.Host != pubHost || got.HasCredential {
		t.Fatalf("public: %+v", got)
	}
	// Private image: false, and false for this org until it saves a credential for the host.
	h.s.d.RegistryChecker = checkerFor(priv)
	if got := check(member, w.orgA, privHost+"/acme/app:1"); got.Public != false || got.HasCredential {
		t.Fatalf("private: %+v", got)
	}

	// Another org's credential for the host never counts.
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other Check"}, &other)
	w.owner.must(201, "POST", "/orgs/"+other.ID+"/registry-credentials", map[string]string{
		"name": "private", "server": privHost, "username": "bot", "password": "other-org-secret"}, nil)
	if got := check(member, w.orgA, privHost+"/acme/app:1"); got.HasCredential {
		t.Fatalf("another org's credential counted: %+v", got)
	}
	if got := check(w.owner, other.ID, privHost+"/acme/app:1"); !got.HasCredential || got.Public != false {
		t.Fatalf("own credential not seen: %+v", got)
	}

	// This org's credential counts, for any member, without being returned.
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/registry-credentials", map[string]string{
		"name": "private", "server": strings.ToUpper(privHost), "username": "bot", "password": "this-org-secret"}, nil)
	got := check(member, w.orgA, privHost+"/acme/app:1")
	if !got.HasCredential || got.Public != false {
		t.Fatalf("credential not seen: %+v", got)
	}
	raw := member.must(200, "POST", "/orgs/"+w.orgA+"/registry/check", map[string]string{"image": privHost + "/acme/app:1"}, nil)
	if strings.Contains(string(raw.body), "secret") || raw.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("response %s / %v", raw.body, raw.header)
	}
}

func TestRegistryCheckRefusesInternalHostsAndBadInput(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	member := h.login("member@example.com", "member password")
	// The default checker has the SSRF guard: loopback, private and link-local hosts are
	// "unknown", and a credential saved for that host is still reported.
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/registry-credentials", map[string]string{
		"name": "local", "server": "127.0.0.1:5000", "username": "u", "password": "p"}, nil)
	for _, image := range []string{"127.0.0.1:5000/a/b:1", "localhost:5000/a/b", "10.1.2.3/a/b", "169.254.169.254/a/b"} {
		var out registryCheckBody
		member.must(200, "POST", "/orgs/"+w.orgA+"/registry/check", map[string]string{"image": image}, &out)
		if out.Public != "unknown" || out.Reason != registrycheck.ReasonBlocked {
			t.Errorf("%s: %+v", image, out)
		}
		if image == "127.0.0.1:5000/a/b:1" && !out.HasCredential {
			t.Errorf("%s: credential not reported", image)
		}
	}
	member.must(422, "POST", "/orgs/"+w.orgA+"/registry/check", map[string]string{"image": ""}, nil)
	member.must(422, "POST", "/orgs/"+w.orgA+"/registry/check", map[string]string{"image": "not a ref"}, nil)
	member.must(422, "POST", "/orgs/"+w.orgA+"/registry/check", map[string]string{"image": "Foo/Bar:"}, nil)
	// Another org's id is not found for someone who is not in it.
	member.must(404, "POST", "/orgs/org_missing/registry/check", map[string]string{"image": "ghcr.io/a/b"}, nil)
}

type slowChecker struct{ n int }

func (c *slowChecker) Check(context.Context, string) (registrycheck.Result, error) {
	c.n++
	return registrycheck.Result{Host: "ghcr.io", Public: registrycheck.Private}, nil
}

func TestRegistryCheckIsRateLimited(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	chk := &slowChecker{}
	h.s.d.RegistryChecker = chk
	member := h.login("member@example.com", "member password")
	for range registryChecksPerMinute {
		member.must(200, "POST", "/orgs/"+w.orgA+"/registry/check", map[string]string{"image": "ghcr.io/a/b"}, nil)
	}
	r := member.must(429, "POST", "/orgs/"+w.orgA+"/registry/check", map[string]string{"image": "ghcr.io/a/b"}, nil)
	if r.header.Get("Retry-After") == "" || chk.n != registryChecksPerMinute {
		t.Fatalf("retry-after %q, checks %d", r.header.Get("Retry-After"), chk.n)
	}
	// The limit is per user: the owner still has room.
	w.owner.must(200, "POST", "/orgs/"+w.orgA+"/registry/check", map[string]string{"image": "ghcr.io/a/b"}, nil)
}
