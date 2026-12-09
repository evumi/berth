package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/cloudprov"
	"github.com/evumi/berth/internal/panel/cloudprov/fake"
	"github.com/evumi/berth/internal/panel/ghrunner"
	"github.com/evumi/berth/internal/panel/machines"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

type apiFakeNodeCtl struct{}

func (apiFakeNodeCtl) CreateMachineJoinToken(_ context.Context, spec core.JoinToken) (string, error) {
	return "jtok-" + spec.MachineID, nil
}
func (apiFakeNodeCtl) RemoveNode(_ context.Context, _ string) error { return nil }

type apiFakePanelEndpoints struct{}

func (apiFakePanelEndpoints) PanelURL() string      { return "https://panel.berth.test" }
func (apiFakePanelEndpoints) GRPCAddr() string      { return "panel.berth.test:7001" }
func (apiFakePanelEndpoints) CAFingerprint() string { return "cafp1234" }

// inProcessClient drives the full chi router (session cookies, CSRF, RBAC, error mapping)
// via httptest.NewRecorder so it passes cleanly in sandboxed environments without loopback sockets.
type inProcessClient struct {
	t       *testing.T
	h       http.Handler
	cookies []*http.Cookie
}

func (c *inProcessClient) call(method, path string, body any) *httptest.ResponseRecorder {
	c.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			c.t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, "/api/v1"+path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, ck := range c.cookies {
		req.AddCookie(ck)
		if ck.Name == auth.CSRFCookie || ck.Name == auth.HostCSRFCookie {
			req.Header.Set(auth.CSRFHeader, ck.Value)
		}
	}
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	for _, ck := range rec.Result().Cookies() {
		updated := false
		for i, existing := range c.cookies {
			if existing.Name == ck.Name {
				c.cookies[i] = ck
				updated = true
				break
			}
		}
		if !updated {
			c.cookies = append(c.cookies, ck)
		}
	}
	return rec
}

func (c *inProcessClient) must(status int, method, path string, body, out any) {
	c.t.Helper()
	rec := c.call(method, path, body)
	if rec.Code != status {
		c.t.Fatalf("%s %s: status=%d want=%d body=%s", method, path, rec.Code, status, rec.Body.String())
	}
	if out != nil && rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			c.t.Fatalf("%s %s decode: %v body=%s", method, path, err, rec.Body.String())
		}
	}
}

func TestCloudComputeAndRunnerAPI(t *testing.T) {
	dir := t.TempDir()
	db, err := sqlite.Open(filepath.Join(dir, "api.db"))
	must(t, err)
	defer db.Close()

	kek := make([]byte, 32)
	for i := range kek {
		kek[i] = byte(i + 3)
	}
	box, err := secrets.New(kek, db.System())
	must(t, err)

	fp := fake.New(cloudprov.Capabilities{BillingUnit: core.BillingSecond, SupportsSpot: true})
	reg := cloudprov.NewRegistry()
	reg.Register(core.CloudProviderFake, fp.Factory())

	machMgr, err := machines.New(machines.Config{
		Store:    db,
		Secrets:  box,
		Registry: reg,
		Nodes:    apiFakeNodeCtl{},
		Panel:    apiFakePanelEndpoints{},
		PanelID:  "pnl-api01",
	})
	must(t, err)
	runnerMgr, err := ghrunner.New(ghrunner.Config{
		Store:    db,
		Machines: machMgr,
	})
	must(t, err)

	handler := New(Deps{
		Store:    db,
		Secrets:  box,
		Machines: machMgr,
		Runners:  runnerMgr,
	})

	// Bootstrap platform owner via POST /setup, then add a non-admin member.
	admin := &inProcessClient{t: t, h: handler}
	var setupResp struct {
		Org core.Org `json:"org"`
	}
	admin.must(201, "POST", "/setup", map[string]any{
		"email":    "admin@example.com",
		"password": "admin-password-1234",
		"name":     "Admin",
		"org_name": "Acme Inc",
		"org_slug": "acmeinc",
	}, &setupResp)
	orgID := setupResp.Org.ID

	memberHash, err := auth.HashPassword("member-password-1234")
	must(t, err)
	must(t, db.System().CreateUser(context.Background(), &core.User{
		Email:        "member@example.com",
		Name:         "Member",
		PasswordHash: memberHash,
	}))
	admin.must(201, "POST", "/orgs/"+orgID+"/members", map[string]any{
		"email": "member@example.com",
		"role":  "member",
	}, nil)
	member := &inProcessClient{t: t, h: handler}
	member.must(200, "POST", "/auth/login", map[string]any{
		"email":    "member@example.com",
		"password": "member-password-1234",
	}, nil)

	// Non-admin cannot access platform cloud compute routes.
	member.must(403, "GET", "/platform/cloud-providers", nil, nil)
	member.must(403, "GET", "/platform/machine-pools", nil, nil)
	member.must(403, "GET", "/platform/machines", nil, nil)
	member.must(403, "PUT", "/platform/machines/kill-switch", map[string]any{"paused": true}, nil)

	// Admin creates a cloud provider: response must hide plaintext credentials (last4 only!).
	var provResp map[string]any
	admin.must(201, "POST", "/platform/cloud-providers", map[string]any{
		"name":        "fake-gcp",
		"kind":        "fake",
		"credentials": "secret-service-account-token-7788",
	}, &provResp)
	rawBytes, _ := json.Marshal(provResp)
	if strings.Contains(string(rawBytes), "secret-service-account") {
		t.Fatalf("cloud provider API leaked credentials: %s", string(rawBytes))
	}
	if provResp["credentials_last4"] != "7788" {
		t.Fatalf("expected credentials_last4=7788, got %+v", provResp)
	}
	provID := provResp["id"].(string)

	admin.must(200, "POST", "/platform/cloud-providers/"+provID+"/validate", nil, nil)

	// Create pool + manual provision + one-time bootstrap exchange.
	var pool core.MachinePool
	admin.must(201, "POST", "/platform/machine-pools", map[string]any{
		"name":           "elastic-builders",
		"provider_id":    provID,
		"bootstrap_mode": "berth_node",
		"roles":          map[string]bool{"builder": true},
		"region":         "us-central1",
		"instance_type":  "e2-standard-4",
		"max_instances":  2,
		"enabled":        true,
	}, &pool)

	var inst core.MachineInstance
	admin.must(201, "POST", "/platform/machines", map[string]any{"pool_id": pool.ID}, &inst)
	if inst.State != core.MachineBooting {
		t.Fatalf("expected booting machine, got %+v", inst)
	}

	// Extract BOOT_TOKEN from cloud-init user_data and hit internal bootstrap exchange endpoint (no session/CSRF!).
	var bootTok string
	for _, line := range strings.Split(fp.UserData[inst.ProviderInstanceID], "\n") {
		if strings.HasPrefix(line, "BOOT_TOKEN='") {
			bootTok = strings.TrimSuffix(strings.TrimPrefix(line, "BOOT_TOKEN='"), "'")
		}
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/bootstrap/exchange", bytes.NewReader([]byte(`{"token":"`+bootTok+`"}`)))
	req.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"join_token":"jtok-`) {
		t.Fatalf("bootstrap exchange failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("bootstrap exchange missing Cache-Control: no-store, got %q", cc)
	}
	// Replay must fail with 404.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/internal/bootstrap/exchange", bytes.NewReader([]byte(`{"token":"`+bootTok+`"}`)))
	req2.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("bootstrap replay must be 404, got %d", rec2.Code)
	}

	// Kill switch pauses scaling and terminates active elastic machines.
	var ksResp map[string]any
	admin.must(200, "PUT", "/platform/machines/kill-switch", map[string]any{
		"paused":        true,
		"reason":        "maintenance",
		"terminate_all": true,
	}, &ksResp)
	if ksResp["terminated_machines"].(float64) != 1 {
		t.Fatalf("expected 1 terminated machine, got %+v", ksResp)
	}
	admin.must(409, "POST", "/platform/machines", map[string]any{"pool_id": pool.ID}, nil)

	// PATCH /nodes/{node}: dedicated_ci must be rejected if worker=true or ingress=true!
	ctx := context.Background()
	must(t, db.System().UpsertNode(ctx, &core.Node{ID: "nod_ci1", Name: "ci1", Status: core.NodeOnline, Worker: true}))
	admin.must(422, "PATCH", "/nodes/nod_ci1", map[string]any{"dedicated_ci": true}, nil)
	var updatedNode core.Node
	admin.must(200, "PATCH", "/nodes/nod_ci1", map[string]any{"worker": false, "dedicated_ci": true, "cost_tier": 0}, &updatedNode)
	if updatedNode.Worker || !updatedNode.DedicatedCI || !updatedNode.Runner {
		t.Fatalf("expected dedicated_ci node with runner=true worker=false, got %+v", updatedNode)
	}

	// Org-scoped Runner Profiles CRUD & RBAC.
	var prof core.RunnerProfile
	admin.must(201, "POST", "/orgs/"+orgID+"/runner-profiles", map[string]any{
		"name":           "free-first",
		"match_labels":   []string{"self-hosted", "berth"},
		"pool_ids":       []string{pool.ID},
		"execution_mode": "auto",
		"enabled":        true,
	}, &prof)
	member.must(403, "POST", "/orgs/"+orgID+"/runner-profiles", map[string]any{"name": "x", "match_labels": []string{"x"}}, nil)
	member.must(200, "GET", "/orgs/"+orgID+"/runner-profiles", nil, nil)
	member.must(200, "GET", "/orgs/"+orgID+"/runner-jobs", nil, nil)
	admin.must(204, "DELETE", "/orgs/"+orgID+"/runner-profiles/"+prof.ID, nil, nil)
}
