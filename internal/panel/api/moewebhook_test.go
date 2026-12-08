package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

type rejectingWebhookMoe struct {
	MoeManager
	calls int
}

func (m *rejectingWebhookMoe) Execute(context.Context, string, string, json.RawMessage) (json.RawMessage, error) {
	m.calls++
	return nil, core.ErrInvalid
}

// Session privileges must never substitute for a webhook's signature.
func TestScriptWebhookRequiresSignature(t *testing.T) {
	moe := &rejectingWebhookMoe{}
	h := newHarness(t, func(d *Deps) { d.Moe = moe })
	w := setupWorld(t, h)
	ctx := context.Background()
	hook := &core.ScriptWebhook{ID: "jwh_auth", ProjectID: w.project, ServiceID: w.svc2, EnvironmentID: w.prod}
	var err error
	hook.SecretCipher, hook.SecretNonce, err = h.box.SealOrgSecret(ctx, w.orgA, "script-webhook", hook.ID, []byte(strings.Repeat("k", 32)))
	must(t, err)
	must(t, h.db.Org(w.orgA).CreateScriptWebhook(ctx, hook))
	for _, signedIn := range []bool{false, true} {
		for _, signature := range []string{"", "sha256=" + strings.Repeat("0", 64)} {
			c := h.client()
			if signedIn {
				c = w.owner
			}
			req, err := http.NewRequest("POST", h.srv.URL+apiPrefix+"/script-webhooks/"+w.orgA+"/"+hook.ID, strings.NewReader(`{"event":"deploy"}`))
			must(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Berth-Timestamp", strconv.FormatInt(time.Now().Unix(), 10))
			req.Header.Set("X-Berth-Signature", signature)
			res, err := c.hc.Do(req)
			must(t, err)
			res.Body.Close()
			if res.StatusCode != http.StatusUnauthorized {
				t.Fatalf("signedIn=%v signature=%q: status %d", signedIn, signature, res.StatusCode)
			}
		}
	}
	if moe.calls != 0 {
		t.Fatal("unsigned webhook executed JavaScript")
	}
}

type staticMoe struct {
	MoeManager
	out string
}

func (m staticMoe) Execute(context.Context, string, string, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(m.out), nil
}

func signedScriptWebhook(t *testing.T, h *harness, org, id, secret, body string) *http.Response {
	t.Helper()
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "." + body))
	req, err := http.NewRequest("POST", h.srv.URL+apiPrefix+"/script-webhooks/"+org+"/"+id, strings.NewReader(body))
	must(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Berth-Timestamp", timestamp)
	req.Header.Set("X-Berth-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	res, err := h.client().hc.Do(req)
	must(t, err)
	return res
}

// Listing exposes metadata only, revocation stops the endpoint, and an ignored
// provider event is acknowledged without creating a deployment.
func TestScriptWebhookListRevokeIgnore(t *testing.T) {
	h := newHarness(t, func(d *Deps) { d.Moe = staticMoe{out: `{"event":"ignore"}`} })
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	secret := strings.Repeat("k", 32)
	hook := &core.ScriptWebhook{ID: "jwh_list", ProjectID: w.project, ServiceID: w.svc2, EnvironmentID: w.prod, CreatedAt: time.Now()}
	var err error
	hook.SecretCipher, hook.SecretNonce, err = h.box.SealOrgSecret(ctx, w.orgA, "script-webhook", hook.ID, []byte(secret))
	must(t, err)
	must(t, os.CreateScriptWebhook(ctx, hook))
	source := "export default () => ({event:'ignore'})"
	sum := sha256.Sum256([]byte(source))
	version := &core.ScriptVersion{ID: "jsv_ignore", ProjectID: w.project, Kind: "webhook", Name: "ignore", Source: source, SHA256: hex.EncodeToString(sum[:])}
	must(t, os.CreateScriptVersion(ctx, version))
	must(t, os.PutScriptBinding(ctx, core.ScriptBinding{ProjectID: w.project, Kind: "webhook", VersionID: version.ID}))

	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/scripts/webhooks"
	r := w.owner.must(200, "GET", base, nil, nil)
	if strings.Contains(string(r.body), "cipher") || strings.Contains(string(r.body), "nonce") || !strings.Contains(string(r.body), `"path":"/api/v1/script-webhooks/`+w.orgA+`/jwh_list"`) {
		t.Fatalf("list body %s", r.body)
	}

	before, err := os.Deployments(ctx, w.svc2, w.prod, 100)
	must(t, err)
	res := signedScriptWebhook(t, h, w.orgA, hook.ID, secret, `{"zen":"ping"}`)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("ignored event status %d", res.StatusCode)
	}
	after, err := os.Deployments(ctx, w.svc2, w.prod, 100)
	must(t, err)
	if len(after) != len(before) {
		t.Fatal("ignored event created a deployment")
	}

	w.owner.must(404, "DELETE", "/orgs/"+w.orgA+"/projects/prj_other/scripts/webhooks/"+hook.ID, nil, nil)
	w.owner.must(204, "DELETE", base+"/"+hook.ID, nil, nil)
	res = signedScriptWebhook(t, h, w.orgA, hook.ID, secret, `{"zen":"again"}`)
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("revoked webhook status %d", res.StatusCode)
	}
}

// Forged requests must not consume the per-hook delivery quota before HMAC verification.
func TestScriptWebhookForgedRequestsDoNotExhaustHookQuota(t *testing.T) {
	h := newHarness(t, func(d *Deps) { d.Moe = staticMoe{out: `{"event":"ignore"}`} })
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	secret := strings.Repeat("k", 32)
	hook := &core.ScriptWebhook{ID: "jwh_quota", ProjectID: w.project, ServiceID: w.svc2, EnvironmentID: w.prod, CreatedAt: time.Now()}
	var err error
	hook.SecretCipher, hook.SecretNonce, err = h.box.SealOrgSecret(ctx, w.orgA, "script-webhook", hook.ID, []byte(secret))
	must(t, err)
	must(t, os.CreateScriptWebhook(ctx, hook))
	source := "export default () => ({event:'ignore'})"
	sum := sha256.Sum256([]byte(source))
	version := &core.ScriptVersion{ID: "jsv_quota", ProjectID: w.project, Kind: "webhook", Name: "quota", Source: source, SHA256: hex.EncodeToString(sum[:])}
	must(t, os.CreateScriptVersion(ctx, version))
	must(t, os.PutScriptBinding(ctx, core.ScriptBinding{ProjectID: w.project, Kind: "webhook", VersionID: version.ID}))

	// Send 35 forged deliveries (> per-hook limit of 30, < per-IP limit of 120).
	for i := range 35 {
		req, err := http.NewRequest("POST", h.srv.URL+apiPrefix+"/script-webhooks/"+w.orgA+"/"+hook.ID, strings.NewReader(`{"bad":true}`))
		must(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Berth-Timestamp", strconv.FormatInt(time.Now().Unix(), 10))
		req.Header.Set("X-Berth-Signature", "sha256="+strings.Repeat("0", 64))
		res, err := h.client().hc.Do(req)
		must(t, err)
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("forged delivery %d status %d, want 401", i, res.StatusCode)
		}
	}

	// A legitimate signed delivery must still succeed.
	res := signedScriptWebhook(t, h, w.orgA, hook.ID, secret, `{"zen":"valid"}`)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("valid signed webhook after forged flood: status %d, want 200", res.StatusCode)
	}
}
