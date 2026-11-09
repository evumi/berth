package api

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestTemplateRegistryCredentials(t *testing.T) {
	for _, tc := range []struct {
		name       string
		choice     string
		member     bool
		credential bool
		second     bool
		foreign    bool
		server     string
		wantStatus int
		wantLinked bool
		wantDetail string
	}{
		{name: "owner explicitly selects", choice: "explicit", credential: true, wantStatus: 200, wantLinked: true},
		{name: "owner automatically matches", credential: true, wantStatus: 200, wantLinked: true},
		{name: "owner chooses anonymous", choice: "anonymous", credential: true, wantStatus: 200},
		{name: "member selects credential", choice: "explicit", member: true, credential: true, wantStatus: 403, wantDetail: "only owners"},
		// Members could install before automatic matching existed; they still can, anonymously.
		{name: "member automatic match pulls anonymously", member: true, credential: true, wantStatus: 200, wantDetail: "only owners can attach it"},
		{name: "member ambiguous match pulls anonymously", member: true, credential: true, second: true, wantStatus: 200, wantDetail: "only owners can attach it"},
		{name: "owner credential saved with default port matches", credential: true, server: "ghcr.io:443", wantStatus: 200, wantLinked: true},
		{name: "member chooses anonymous", choice: "anonymous", member: true, credential: true, wantStatus: 200},
		{name: "member no saved credential", member: true, wantStatus: 200},
		{name: "multiple matches require choice", credential: true, second: true, wantStatus: 422, wantDetail: "registry_credentials.vaultwarden"},
		{name: "explicit choice resolves multiple matches", choice: "explicit", credential: true, second: true, wantStatus: 200, wantLinked: true},
		{name: "foreign credential is not found", choice: "explicit", credential: true, foreign: true, wantStatus: 404},
		{name: "foreign credential is not automatically matched", credential: true, foreign: true, wantStatus: 200},
		{name: "missing credential is not found", choice: "missing", wantStatus: 404},
		{name: "wrong registry is rejected", choice: "explicit", credential: true, server: "registry.example.com", wantStatus: 422, wantDetail: "registry_credentials.vaultwarden"},
		{name: "unknown service is rejected", choice: "unknown", credential: true, wantStatus: 422, wantDetail: "registry_credentials.unknown"},
		{name: "too many choices", choice: "too_many", wantStatus: 422, wantDetail: "too many image pull credential choices"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, w, _ := p2Harness(t)
			ctx := context.Background()
			credentialOrg := w.orgA
			if tc.foreign {
				var other core.Org
				w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other Registry"}, &other)
				credentialOrg = other.ID
			}
			server := tc.server
			if server == "" {
				server = "ghcr.io"
			}
			var credential core.RegistryCredential
			const pullSecret = "template-pull-secret-never-returned"
			if tc.credential {
				w.owner.must(201, "POST", "/orgs/"+credentialOrg+"/registry-credentials", map[string]string{
					"name": "Template pull", "server": server, "username": "bot", "password": pullSecret,
				}, &credential)
			}
			if tc.second {
				w.owner.must(201, "POST", "/orgs/"+credentialOrg+"/registry-credentials", map[string]string{
					"name": "Another pull", "server": server, "username": "other-bot", "password": "another-pull-secret",
				}, nil)
			}
			body := map[string]any{"variables": map[string]string{"DOMAIN": "https://vault.example.com"}}
			switch tc.choice {
			case "explicit":
				body["registry_credentials"] = map[string]string{"vaultwarden": credential.ID}
			case "anonymous":
				body["registry_credentials"] = map[string]string{"vaultwarden": ""}
			case "missing":
				body["registry_credentials"] = map[string]string{"vaultwarden": "rcr_missing"}
			case "unknown":
				body["registry_credentials"] = map[string]string{"unknown": credential.ID}
			case "too_many":
				choices := make(map[string]string, 65)
				for i := range 65 {
					choices[fmt.Sprintf("service-%d", i)] = ""
				}
				body["registry_credentials"] = choices
			}
			caller := w.owner
			if tc.member {
				caller = h.login("member@example.com", "member password")
			}
			path := "/orgs/" + w.orgA + "/projects/" + w.project + "/templates/vaultwarden"
			os := h.db.Org(w.orgA)
			before, err := os.Services(ctx, w.project)
			if err != nil {
				t.Fatal(err)
			}
			var preview importResult
			r := caller.must(tc.wantStatus, "POST", path+"?dry_run=1", body, &preview)
			if tc.wantDetail != "" && !strings.Contains(string(r.body), tc.wantDetail) {
				t.Fatalf("missing diagnostic %q: %s", tc.wantDetail, r.body)
			}
			if strings.Contains(string(r.body), pullSecret) {
				t.Fatal("preview exposed pull secret")
			}
			after, err := os.Services(ctx, w.project)
			if err != nil || len(after) != len(before) {
				t.Fatalf("preview changed services: before=%d after=%d error=%v", len(before), len(after), err)
			}
			if tc.wantStatus != 200 {
				caller.must(tc.wantStatus, "POST", path, body, nil)
				after, err = os.Services(ctx, w.project)
				if err != nil || len(after) != len(before) {
					t.Fatal("failed install left a service behind")
				}
				return
			}
			wantCredential := ""
			if tc.wantLinked {
				wantCredential = credential.ID
			}
			if len(preview.Planned) != 1 || preview.Planned[0].Service.Source.RegistryCredentialID != wantCredential {
				t.Fatalf("preview did not carry selection: %+v", preview.Planned)
			}
			var created importResult
			r = caller.must(201, "POST", path, body, &created)
			if strings.Contains(string(r.body), pullSecret) || len(created.Services) != 1 {
				t.Fatalf("invalid created result: %s", r.body)
			}
			saved, err := os.Service(ctx, created.Services[0].ID)
			if err != nil || saved.Source.RegistryCredentialID != wantCredential {
				t.Fatalf("selection not saved for subsequent deployments: %v", err)
			}
		})
	}
}
