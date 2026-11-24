package deploy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

func TestClassifyPullError(t *testing.T) {
	for _, tc := range []struct {
		name, msg string
		want      pullFailure
	}{
		{"docker denied", `pull ghcr.io/acme/app:1: Error response from daemon: Head "https://ghcr.io/v2/acme/app/manifests/1": denied`, pullDenied},
		{"docker unauthorized", `pull ghcr.io/acme/app:1: Error response from daemon: unauthorized: authentication required`, pullDenied},
		{"docker hub access denied", `pull acme/app:1: Error response from daemon: pull access denied for acme/app, repository does not exist or may require 'docker login': denied: requested access to the resource is denied`, pullDenied},
		{"docker scope", `denied: permission_denied: The token provided does not match expected scopes.`, pullDenied},
		{"docker 401", `error from registry: received unexpected HTTP status: 401 Unauthorized`, pullDenied},
		{"podman 401", `Error: initializing source docker://ghcr.io/acme/app:1: reading manifest 1 in ghcr.io/acme/app: unauthorized: authentication required`, pullDenied},
		{"podman 403", `initializing source docker://ghcr.io/acme/app:1: Requesting bearer token: invalid status code from registry 403 (Forbidden)`, pullDenied},
		{"podman 401 status", `Requesting bearer token: invalid status code from registry 401 (Unauthorized)`, pullDenied},
		{"bad password", `Error response from daemon: Get "https://registry.example.com/v2/": unauthorized: incorrect username or password`, pullDenied},
		{"docker manifest unknown", `pull ghcr.io/acme/app:1: Error response from daemon: manifest unknown`, pullNotFound},
		{"docker manifest not found", `Error response from daemon: manifest for ghcr.io/acme/app:1 not found: manifest unknown: manifest unknown`, pullNotFound},
		{"podman manifest unknown", `Error: initializing source docker://ghcr.io/acme/app:1: reading manifest 1 in ghcr.io/acme/app: manifest unknown`, pullNotFound},
		{"podman 404", `Requesting bearer token: invalid status code from registry 404 (Not Found)`, pullNotFound},
		{"name unknown", `name unknown: repository name not known to registry`, pullNotFound},
		{"os permission denied is not the registry", `permission denied while trying to connect to the Docker daemon socket`, pullOther},
		{"no such host", `Get "https://ghcr.io/v2/": dial tcp: lookup ghcr.io: no such host`, pullOther},
		{"rate limit", `toomanyrequests: You have reached your pull rate limit`, pullOther},
		{"node missing", `node nod_x not found`, pullOther},
		{"digest with 401 inside", `pull x@sha256:aa401bb: connection reset`, pullOther},
		{"empty", ``, pullOther},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyPullError(tc.msg); got != tc.want {
				t.Fatalf("classifyPullError(%q) = %d, want %d", tc.msg, got, tc.want)
			}
		})
	}
}

func TestRegistryPullError(t *testing.T) {
	denied := errors.New(`pull ghcr.io/acme/app:1: Error response from daemon: Head "https://ghcr.io/v2/acme/app/manifests/1": denied`)
	for _, tc := range []struct {
		name, image string
		used        bool
		err         error
		want        []string
		not         []string
	}{
		{"ghcr no credential", "ghcr.io/acme/app:1", false, denied,
			[]string{"the registry ghcr.io refused access", "no registry credential was used for ghcr.io", "classic personal access token with read:packages", "Settings → Registry credentials", "Registry said: pull ghcr.io/acme/app:1"}, []string{"was not accepted"}},
		{"ghcr with credential", "ghcr.io/acme/app:1", true, denied,
			[]string{"the registry ghcr.io refused access", "the credential Berth sent for ghcr.io was not accepted", "read:packages", "SAML SSO"}, []string{"no registry credential was used"}},
		{"other host", "registry.example.com/acme/app:1", false, errors.New("unauthorized: authentication required"),
			[]string{"the registry registry.example.com refused access", "add a credential for registry.example.com", "Settings → Registry credentials"}, []string{"read:packages"}},
		{"docker hub", "acme/app:1", false, errors.New("pull access denied for acme/app"),
			[]string{"the registry docker.io refused access"}, nil},
		{"not found", "ghcr.io/acme/app:1", false, errors.New("manifest unknown"),
			[]string{"the registry ghcr.io did not find the image", "read:packages"}, nil},
		{"not a registry refusal", "ghcr.io/acme/app:1", false, errors.New("no such host"),
			[]string{"could not pull ghcr.io/acme/app:1 on node n1: no such host"}, []string{"refused access", "Registry credentials"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := registryPullError(context.Background(), tc.image, "n1", tc.used, tc.err).Error()
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("message %q lacks %q", got, w)
				}
			}
			for _, w := range tc.not {
				if strings.Contains(got, w) {
					t.Errorf("message %q has %q", got, w)
				}
			}
			if !errors.Is(registryPullError(context.Background(), tc.image, "n1", tc.used, tc.err), tc.err) {
				t.Error("the engine error is not wrapped")
			}
		})
	}
	t.Run("cancelled context keeps the plain wording", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if got := registryPullError(ctx, "ghcr.io/a/b:1", "n1", false, denied).Error(); strings.Contains(got, "refused access") {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("long engine text is cut", func(t *testing.T) {
		got := registryPullError(context.Background(), "ghcr.io/a/b:1", "n1", false, errors.New("denied "+strings.Repeat("x", 2000))).Error()
		if len(got) > 1200 {
			t.Fatalf("message is %d bytes", len(got))
		}
	})
}

// A registry that refuses the pull gives the deployment an error that names the registry and
// says whether a credential was used, and the timeline says the same. The password never
// appears in either.
func TestDeployPullRefusedExplainsRegistry(t *testing.T) {
	for _, withCred := range []bool{false, true} {
		name := "no credential"
		if withCred {
			name = "with credential"
		}
		t.Run(name, func(t *testing.T) {
			e := newSQLiteEnv(t)
			os := e.st.Org(e.org)
			credID := ""
			if withCred {
				cred := &core.RegistryCredential{ID: "rcr_gh", Name: "gh", Server: "ghcr.io", Username: "bot"}
				box := e.secrets.(*secrets.Box)
				cipher, nonce, err := box.SealOrgSecret(t.Context(), e.org, "registry-credential", cred.ID, []byte("ghp_topsecret"))
				if err != nil {
					t.Fatal(err)
				}
				if err = os.CreateRegistryCredential(t.Context(), cred, store.SealedSecret{Cipher: cipher, Nonce: nonce}); err != nil {
					t.Fatal(err)
				}
				credID = cred.ID
			}
			e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
				if p := m.GetPull(); p != nil {
					return nil, errors.New("pull " + p.GetImage() + ": Error response from daemon: Head \"https://ghcr.io/v2/acme/private/manifests/v1\": denied (ghp_topsecret)"), true
				}
				return nil, nil, false
			})
			e.service("svc_gh", func(s *core.Service) {
				s.Source = core.Source{Type: core.SourceImage, Image: "ghcr.io/acme/private:v1", RegistryCredentialID: credID}
			})
			d := e.wait(e.queue("svc_gh", nil).ID, core.DeployFailed)
			// The failure event is written just after the status: wait for it rather than race it.
			timeline := e.events(d.ID)
			for deadline := time.Now().Add(2 * time.Second); !strings.Contains(timeline, "refused access") && time.Now().Before(deadline); {
				time.Sleep(10 * time.Millisecond)
				timeline = e.events(d.ID)
			}
			for _, got := range []string{d.Error, timeline} {
				for _, w := range []string{"the registry ghcr.io refused access", "read:packages", "Settings → Registry credentials"} {
					if !strings.Contains(got, w) {
						t.Errorf("%q lacks %q", got, w)
					}
				}
				// Without a saved credential the run knows no secret to redact; the fixture's
				// engine text is not one.
				if withCred && strings.Contains(got, "ghp_topsecret") {
					t.Errorf("credential leaked: %q", got)
				}
				if withCred == strings.Contains(got, "no registry credential was used") {
					t.Errorf("credential wording wrong for withCred=%v: %q", withCred, got)
				}
			}
		})
	}
}
