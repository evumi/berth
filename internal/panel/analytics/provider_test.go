package analytics

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

type fakeSigner struct{}

func (fakeSigner) ClientAssertion(_ context.Context, clientID, audience string, _ time.Time) (string, error) {
	return "assertion." + clientID + "." + audience, nil
}

func freshProviderEnv(t *testing.T) *testEnv {
	t.Helper()
	e := newTestEnv(t)
	e.org.providers = map[string]*core.AnalyticsProvider{}
	return e
}

func TestRegisterClientSecretBasic(t *testing.T) {
	e := freshProviderEnv(t)
	p, err := e.svc.providerForURL(context.Background(), "org_1", "Acme", e.evu.srv.URL)
	if err != nil {
		t.Fatalf("providerForURL: %v", err)
	}
	if p.ClientID != "cli_new" || p.ClientAuth != "client_secret_basic" || p.InstanceID != "evi_1" {
		t.Fatalf("provider = %+v", p)
	}
	if string(p.ClientSecretCipher) != "ct:secret_new" {
		t.Fatalf("client secret not sealed: %q", p.ClientSecretCipher)
	}
	if len(e.evu.registrations) != 1 {
		t.Fatalf("registrations = %d, want 1", len(e.evu.registrations))
	}
	reg := e.evu.registrations[0]
	if reg["client_name"] != "Berth · Acme" || reg["software_id"] != "evumi-analytics-host" {
		t.Fatalf("registration = %v", reg)
	}
	if uris, _ := reg["redirect_uris"].([]any); len(uris) != 1 || uris[0] != "https://panel.example"+panelCallbackPath {
		t.Fatalf("redirect_uris = %v", reg["redirect_uris"])
	}
	if _, ok := reg["jwks_uri"]; ok {
		t.Fatal("jwks_uri sent for client_secret_basic")
	}
	meta, err := providerMetaOf(p)
	if err != nil || meta.SDKBase != e.evu.srv.URL+"/api/sdk/v1" {
		t.Fatalf("metadata = %+v, %v", meta, err)
	}
}

// External providers register with client_secret_basic whatever discovery advertises: Evumi
// refuses a jwks_uri on the panel's origin at dynamic registration.
func TestRegisterExternalUsesClientSecretBasic(t *testing.T) {
	tests := []struct {
		name    string
		methods []string
		signer  Signer
		wantErr error
	}{
		{name: "private_key_jwt advertised with a signer", methods: []string{"private_key_jwt", "client_secret_basic"}, signer: fakeSigner{}},
		{name: "private_key_jwt advertised without a signer", methods: []string{"private_key_jwt", "client_secret_basic"}},
		{name: "no methods advertised", signer: fakeSigner{}},
		{name: "only private_key_jwt advertised", methods: []string{"private_key_jwt"}, signer: fakeSigner{}, wantErr: ErrProviderUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := freshProviderEnv(t)
			e.evu.authMethods = tt.methods
			e.svc.cfg.Signer = tt.signer
			p, err := e.svc.providerForURL(context.Background(), "org_1", "Acme", e.evu.srv.URL)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) || len(e.evu.registrations) != 0 || len(e.org.providers) != 0 {
					t.Fatalf("err = %v, registrations %d, providers %d", err, len(e.evu.registrations), len(e.org.providers))
				}
				return
			}
			if err != nil {
				t.Fatalf("providerForURL: %v", err)
			}
			if p.ClientAuth != "client_secret_basic" || string(p.ClientSecretCipher) != "ct:secret_new" {
				t.Fatalf("provider = %+v", p)
			}
			reg := e.evu.registrations[0]
			if reg["token_endpoint_auth_method"] != "client_secret_basic" {
				t.Fatalf("registration auth method = %v", reg["token_endpoint_auth_method"])
			}
			if _, ok := reg["jwks_uri"]; ok {
				t.Fatalf("jwks_uri sent: %v", reg)
			}
		})
	}
}

func TestProviderForURLReusesExisting(t *testing.T) {
	e := freshProviderEnv(t)
	first, err := e.svc.providerForURL(context.Background(), "org_1", "Acme", e.evu.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.svc.providerForURL(context.Background(), "org_1", "Acme", e.evu.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID || len(e.evu.registrations) != 1 {
		t.Fatalf("second call registered again: ids %s %s, registrations %d", first.ID, second.ID, len(e.evu.registrations))
	}
}

func TestDiscoveryRejections(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(e *testEnv)
		target func(e *testEnv) string
		want   error
	}{
		{
			name:  "no dynamic registration",
			setup: func(e *testEnv) { e.evu.dynamic = false },
			want:  ErrProviderUnavailable,
		},
		{
			name:  "unsupported sdk version",
			setup: func(e *testEnv) { e.evu.versions = []string{"2.0"} },
			want:  ErrUnsupportedVersion,
		},
		{
			name:  "app_url names another origin",
			setup: func(e *testEnv) { e.evu.appURL = "https://evil.example" },
			want:  ErrProviderUnavailable,
		},
		{
			name: "token endpoint on another origin",
			setup: func(e *testEnv) {
				e.evu.metaOverride = map[string]string{"token_endpoint": "https://evil.example/token"}
			},
			want: ErrProviderUnavailable,
		},
		{
			name: "revocation endpoint on another origin",
			setup: func(e *testEnv) {
				e.evu.metaOverride = map[string]string{"revocation_endpoint": "https://evil.example/revoke"}
			},
			want: ErrProviderUnavailable,
		},
		{
			name: "authorization endpoint on another origin",
			setup: func(e *testEnv) {
				e.evu.metaOverride = map[string]string{"authorization_endpoint": "https://evil.example/authorize"}
			},
			want: ErrProviderUnavailable,
		},
		{
			name: "registration endpoint on another origin",
			setup: func(e *testEnv) {
				e.evu.metaOverride = map[string]string{"registration_endpoint": "https://evil.example/register"}
			},
			want: ErrProviderUnavailable,
		},
		{
			name: "sdk base on another origin",
			setup: func(e *testEnv) {
				e.evu.metaOverride = map[string]string{"sdk_base": "https://evil.example/api/sdk/v1"}
			},
			want: ErrProviderUnavailable,
		},
		{
			name:  "issuer on another origin",
			setup: func(e *testEnv) { e.evu.metaOverride = map[string]string{"issuer": "https://evil.example"} },
			want:  ErrProviderUnavailable,
		},
		{
			name:   "address is not https",
			target: func(e *testEnv) string { return "http://" + e.evu.srv.Listener.Addr().String() },
			want:   core.ErrInvalid,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := freshProviderEnv(t)
			if tt.setup != nil {
				tt.setup(e)
			}
			target := e.evu.srv.URL
			if tt.target != nil {
				target = tt.target(e)
			}
			_, err := e.svc.providerForURL(context.Background(), "org_1", "Acme", target)
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			if len(e.org.providers) != 0 {
				t.Fatal("provider stored after a failed discovery")
			}
		})
	}
}

// A discovery document can claim any public instance ID. It must not take over the managed row
// of that instance (or an external row at another address), whose connections' tokens would
// then go to the new origin.
func TestProviderForURLRefusesInstanceTakeover(t *testing.T) {
	tests := []struct {
		name     string
		existing core.AnalyticsProvider
	}{
		{
			name: "managed instance",
			existing: core.AnalyticsProvider{ID: "anp_m", OrgID: "org_1", Kind: core.AnalyticsManaged, AppURL: "https://evumi.acme.test",
				InstanceID: "evi_1", ClientID: "berth-org_1-evi_1", ClientAuth: "private_key_jwt", Status: core.AnalyticsProviderActive,
				MetadataJSON: `{"token_endpoint":"https://evumi.acme.test/as/token"}`},
		},
		{
			name: "external instance at another address",
			existing: core.AnalyticsProvider{ID: "anp_x", OrgID: "org_1", Kind: core.AnalyticsExternal, AppURL: "https://evumi.other.test",
				InstanceID: "evi_1", ClientID: "cli_x", ClientAuth: "client_secret_basic", Status: core.AnalyticsProviderActive,
				ClientSecretCipher: []byte("ct:x"), MetadataJSON: `{"token_endpoint":"https://evumi.other.test/as/token"}`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := freshProviderEnv(t)
			before := tt.existing
			e.org.providers[before.ID] = &tt.existing
			_, err := e.svc.providerForURL(context.Background(), "org_1", "Acme", e.evu.srv.URL)
			if !errors.Is(err, ErrProviderConflict) {
				t.Fatalf("err = %v, want ErrProviderConflict", err)
			}
			if len(e.evu.registrations) != 0 {
				t.Fatal("registered a client at the claimed origin")
			}
			if len(e.org.providers) != 1 {
				t.Fatalf("providers = %d, want 1", len(e.org.providers))
			}
			got := e.org.providers[before.ID]
			if got.Kind != before.Kind || got.AppURL != before.AppURL || got.ClientID != before.ClientID ||
				got.ClientAuth != before.ClientAuth || got.MetadataJSON != before.MetadataJSON {
				t.Fatalf("stored row changed: %+v", got)
			}
		})
	}
}
