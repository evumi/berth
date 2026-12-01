package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/go-chi/chi/v5"
)

func TestRegistryCredentialAPI(t *testing.T) {
	h := newHarness(t)
	world := setupWorld(t, h)
	ctx := context.Background()
	u, err := h.db.System().UserByEmail(ctx, "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	call := func(org, method, id, body string, want int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, "/registry-credentials/"+id, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		rc := chi.NewRouteContext()
		rc.URLParams.Add("credential", id)
		c := context.WithValue(auth.WithMembership(auth.WithUser(ctx, u), &core.Membership{OrgID: org, UserID: u.ID, Role: core.RoleOwner}), chi.RouteCtxKey, rc)
		r = r.WithContext(c)
		w := httptest.NewRecorder()
		switch method {
		case "POST":
			h.s.createRegistryCredential(w, r)
		case "PUT":
			h.s.updateRegistryCredential(w, r)
		case "DELETE":
			h.s.deleteRegistryCredential(w, r)
		case "GET":
			if id == "" {
				h.s.listRegistryCredentials(w, r)
			} else {
				h.s.getRegistryCredential(w, r)
			}
		}
		if w.Code != want {
			t.Fatalf("%s: got %d want %d: %s", method, w.Code, want, w.Body.String())
		}
		for _, secret := range []string{secretA, secretB} {
			if strings.Contains(w.Body.String(), secret) {
				t.Fatal("password leaked")
			}
		}
		if strings.Contains(w.Body.String(), `"password":`) || strings.Contains(w.Body.String(), `"cipher"`) {
			t.Fatal("secret field returned")
		}
		return w.Body.Bytes()
	}
	body := func(password *string) string {
		m := map[string]any{"name": "ghcr", "server": "GHCR.IO:443", "username": "bot"}
		if password != nil {
			m["password"] = *password
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	p := secretA
	var cred core.RegistryCredential
	if err := json.Unmarshal(call(world.orgA, "POST", "", body(&p), 201), &cred); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(cred.ID, "rcr_") || cred.OrgID != world.orgA || cred.CreatedBy != u.ID || cred.Server != "ghcr.io:443" || cred.Last4 != secrets.Last4(p) {
		t.Fatalf("bad metadata: %+v", cred)
	}
	os := h.db.Org(world.orgA)
	sealed, err := os.RegistryCredentialSecret(ctx, cred.ID)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := h.box.OpenOrgSecret(ctx, world.orgA, registryCredentialPurpose, cred.ID, sealed.Cipher, sealed.Nonce)
	if err != nil || string(plain) != p {
		t.Fatalf("sealed password: %v", err)
	}
	for _, binding := range [][3]string{{"other", registryCredentialPurpose, cred.ID}, {world.orgA, "other", cred.ID}, {world.orgA, registryCredentialPurpose, "other"}} {
		if _, err := h.box.OpenOrgSecret(ctx, binding[0], binding[1], binding[2], sealed.Cipher, sealed.Nonce); err == nil {
			t.Fatal("password not bound to identity")
		}
	}
	call(world.orgA, "POST", "", body(&p), 409)
	call(world.orgA, "GET", cred.ID, "", 200)
	var list struct {
		Items []core.RegistryCredential `json:"items"`
	}
	if err := json.Unmarshal(call(world.orgA, "GET", "", "", 200), &list); err != nil || len(list.Items) != 1 {
		t.Fatalf("list: %v %+v", err, list)
	}
	call(world.orgA, "PUT", cred.ID, body(nil), 200)
	kept, err := os.RegistryCredentialSecret(ctx, cred.ID)
	if err != nil || !bytes.Equal(kept.Cipher, sealed.Cipher) || !bytes.Equal(kept.Nonce, sealed.Nonce) {
		t.Fatal("omitted password changed secret")
	}
	// Changing server without re-entering password is refused to prevent redirecting stored secrets.
	call(world.orgA, "PUT", cred.ID, `{"name":"ghcr","server":"evil.example:443","username":"bot"}`, 422)
	p = secretB
	if err := json.Unmarshal(call(world.orgA, "PUT", cred.ID, body(&p), 200), &cred); err != nil {
		t.Fatal(err)
	}
	rotated, err := os.RegistryCredentialSecret(ctx, cred.ID)
	if err != nil {
		t.Fatal(err)
	}
	plain, err = h.box.OpenOrgSecret(ctx, world.orgA, registryCredentialPurpose, cred.ID, rotated.Cipher, rotated.Nonce)
	if err != nil || string(plain) != p || cred.Last4 != secrets.Last4(p) {
		t.Fatal("rotation failed")
	}
	for _, id := range []string{cred.ID, "missing"} {
		for _, method := range []string{"GET", "PUT", "DELETE"} {
			call("other-org", method, id, body(&p), 404)
		}
	}
	if b := call("other-org", "GET", "", "", 200); !strings.Contains(string(b), `"items":[]`) {
		t.Fatalf("cross-org list: %s", b)
	}
	svc, err := os.Service(ctx, world.svc)
	if err != nil {
		t.Fatal(err)
	}
	svc.Build = core.Build{Executor: core.BuildExecutorActions, Actions: &core.ActionsBuild{RegistryCredentialID: cred.ID}}
	if err := os.UpdateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	call(world.orgA, "DELETE", cred.ID, "", 409)
	svc.Build = core.Build{}
	svc.Source.RegistryCredentialID = cred.ID
	if err := os.UpdateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	call(world.orgA, "DELETE", cred.ID, "", 409)
	svc.Source.RegistryCredentialID = ""
	if err := os.UpdateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	call(world.orgA, "DELETE", cred.ID, "", 204)
	call(world.orgA, "GET", cred.ID, "", 404)
	entries, err := os.AuditLog(ctx, 200, store.AuditCursor{})
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Action, "registry_credential.") {
			count++
			if e.Meta != "" && e.Meta != "null" && e.Meta != "{}" {
				t.Fatalf("audit contains values: %s", e.Meta)
			}
		}
	}
	if count != 4 {
		t.Fatalf("want 4 successful mutation audits, got %d", count)
	}
	for _, secret := range []string{secretA, secretB} {
		if bytes.Contains(h.rawDB(), []byte(secret)) {
			t.Fatal("plaintext stored")
		}
	}
	h.s.d.Secrets = nil
	call(world.orgA, "POST", "", body(&p), 503)
}

func TestRegistryCredentialValidation(t *testing.T) {
	for _, server := range []string{"ghcr.io", "localhost:5000", "localhost", "registry.internal", "registry:5000", "127.0.0.1:443", "[::1]:5000", "[2001:db8::1]"} {
		if !validRegistryServer(server) {
			t.Errorf("rejected %q", server)
		}
	}
	for _, server := range []string{"", "https://ghcr.io", "ghcr.io/", "user@ghcr.io", "ghcr.io?x", "ghcr.io#x", "ghcr.io:0", "ghcr.io:65536", "ghcr.io:", "ghcr.io:abc", "ghcr.io:+443", "a..b", "-bad.io", "bad_.io", "a b", "ghcr.io\\evil", "[bad]", "::1", "host\x00", "acme", "registry"} {
		if validRegistryServer(server) {
			t.Errorf("accepted %q", server)
		}
	}
	for _, tc := range []struct {
		name, body, contentType string
		status                  int
	}{
		{"valid", `{"name":"x","server":"ghcr.io","username":"bot","password":"secret"}`, "application/json", 200},
		{"missing password", `{"name":"x","server":"ghcr.io","username":"bot"}`, "application/json", 422},
		{"empty password", `{"name":"x","server":"ghcr.io","username":"bot","password":""}`, "application/json", 422},
		{"name limit", `{"name":"` + strings.Repeat("n", 65) + `","server":"ghcr.io","username":"bot","password":"s"}`, "application/json", 422},
		{"username limit", `{"name":"x","server":"ghcr.io","username":"` + strings.Repeat("u", 257) + `","password":"s"}`, "application/json", 422},
		{"control", `{"name":"x\nq","server":"ghcr.io","username":"bot","password":"s"}`, "application/json", 422},
		{"trailing", `{} {}`, "application/json", 422},
		{"oversized", strings.Repeat(" ", registryCredentialBodyLimit+1), "application/json", 413},
		{"content type", `{}`, "text/plain", 415},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			r.Header.Set("Content-Type", tc.contentType)
			_, err := decodeRegistryCredential(httptest.NewRecorder(), r, true)
			status := 200
			if err != nil {
				status = mapError(err).Status
			}
			if status != tc.status {
				t.Fatalf("got %d want %d: %v", status, tc.status, err)
			}
		})
	}
}
