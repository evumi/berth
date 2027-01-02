package api

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type gatewayKeyMaker struct{ fakeDetector }

func (*gatewayKeyMaker) CreateGatewayKey(ctx context.Context, os store.OrgStore, envID, serviceID, by string) (*store.WAFGatewayKey, string, error) {
	k := &store.WAFGatewayKey{ID: "wgk_" + strconv.FormatInt(time.Now().UnixNano(), 36), EnvironmentID: envID, ServiceID: serviceID, Cipher: []byte("sealed"), Nonce: []byte("n"), CreatedBy: by}
	return k, k.ID + ".the-secret", os.CreateWAFGatewayKey(ctx, k)
}

// The value is told once, when the key is made; environments of other projects are not found.
func TestWAFGatewayKeys(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.WAF = &gatewayKeyMaker{}
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/waf/gateway-keys"
	in := map[string]string{"environment_id": w.prod, "service_id": w.svc}
	var k gatewayKeyView
	r := w.owner.must(201, "POST", base, in, &k)
	if !strings.HasSuffix(k.Key, ".the-secret") || k.EnvironmentID != w.prod || r.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("%+v %v", k, r.header)
	}
	if s := string(w.owner.must(200, "GET", base, nil, nil).body); !strings.Contains(s, k.ID) || strings.Contains(s, "the-secret") || strings.Contains(s, "sealed") {
		t.Fatal(s)
	}
	w.owner.must(201, "POST", base, in, nil)
	w.owner.must(409, "POST", base, in, nil)
	var other struct {
		Project core.Project `json:"project"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "Other"}, &other)
	otherBase := "/orgs/" + w.orgA + "/projects/" + other.Project.ID + "/waf/gateway-keys"
	w.owner.must(404, "POST", otherBase, in, nil)
	w.owner.must(404, "DELETE", otherBase+"/"+k.ID, nil, nil)
	w.owner.must(204, "DELETE", base+"/"+k.ID, nil, nil)
	w.owner.must(404, "DELETE", base+"/"+k.ID, nil, nil)
	log, err := h.db.Org(w.orgA).AuditLog(context.Background(), 50, store.AuditCursor{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(log)
	if s := string(b); !strings.Contains(s, "gateway_key_create") || !strings.Contains(s, "gateway_key_delete") || strings.Contains(s, "the-secret") {
		t.Fatal(s)
	}
}
