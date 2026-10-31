package api

// fakeHTTPSManager stands in for *certs.Manager in tests that need a deterministic error or
// state certs.Manager does not yet produce on this branch point (the zone-matching and shared
// Provider wiring in internal/panel/certs is still in progress elsewhere), or that want to
// avoid driving the real ACME/DNS plumbing just to check the API's own mapping and views.
// Tests that only need the already-implemented behavior (save/test/share/db-certificate) use
// the real certs.Manager instead, as the existing project/platform HTTPS tests do.

import (
	"context"
	"sync"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/store"
)

type fakeHTTPSManager struct {
	mu sync.Mutex

	// store, when set, makes SetDBCertificate persist to PlatformHTTPS.DBCertificate like the
	// real certs.Manager does, so dbCertificateView's "enabled" (read straight from the store)
	// reflects it.
	store store.Store

	saveErr      error
	savedID      string // returned id; "dns_fake" if empty
	testErr      error
	certErr      error
	retryErr     error
	sharedProvs  []store.DNSProvider
	sharedErr    error
	sharesErr    error
	sharesCalled []string // last orgIDs passed to SetProviderShares
	dbCert       *core.Certificate
	dbCertKey    []byte
	dbCertErr    error
	setDBCertErr error
	dbCertSet    *bool // last value passed to SetDBCertificate
	defaultErr   error

	// calls records (method, org) for assertions that care about scoping.
	calls [][2]string
}

func (f *fakeHTTPSManager) record(method, org string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, [2]string{method, org})
}

func (f *fakeHTTPSManager) DomainsChanged() {}

func (f *fakeHTTPSManager) SaveDNSProvider(_ context.Context, org, id, _ string, _ certs.DNSCredentials) (string, error) {
	f.record("SaveDNSProvider", org)
	if f.saveErr != nil {
		return "", f.saveErr
	}
	if id != "" {
		return id, nil
	}
	if f.savedID != "" {
		return f.savedID, nil
	}
	return "dns_fake", nil
}

func (f *fakeHTTPSManager) TestDNSProvider(_ context.Context, org, _ string) error {
	f.record("TestDNSProvider", org)
	return f.testErr
}

func (f *fakeHTTPSManager) RequestCertificatesWithProject(_ context.Context, org, _, _ string, _ []string) error {
	f.record("RequestCertificatesWithProject", org)
	return f.certErr
}

func (f *fakeHTTPSManager) RetryCertificate(_ context.Context, org, _ string) error {
	f.record("RetryCertificate", org)
	return f.retryErr
}

func (f *fakeHTTPSManager) SharedProviders(_ context.Context, org string) ([]store.DNSProvider, error) {
	f.record("SharedProviders", org)
	return f.sharedProvs, f.sharedErr
}

func (f *fakeHTTPSManager) SetProviderShares(_ context.Context, _ string, orgIDs []string) error {
	f.mu.Lock()
	f.sharesCalled = orgIDs
	f.mu.Unlock()
	return f.sharesErr
}

func (f *fakeHTTPSManager) SetPlatformDNSProvider(context.Context, string) error {
	return f.defaultErr
}

func (f *fakeHTTPSManager) DBCertificate(context.Context) (*core.Certificate, []byte, error) {
	return f.dbCert, f.dbCertKey, f.dbCertErr
}

func (f *fakeHTTPSManager) SetDBCertificate(ctx context.Context, enabled bool) error {
	f.mu.Lock()
	f.dbCertSet = &enabled
	st := f.store
	f.mu.Unlock()
	if f.setDBCertErr != nil {
		return f.setDBCertErr
	}
	if st == nil {
		return nil
	}
	cfg, err := st.System().PlatformHTTPS(ctx)
	if err != nil {
		return err
	}
	cfg.DBCertificate = enabled
	return st.System().PutPlatformHTTPS(ctx, cfg)
}

var (
	_ projectHTTPSManager   = (*fakeHTTPSManager)(nil)
	_ sharedProviderManager = (*fakeHTTPSManager)(nil)
	_ dbCertificateManager  = (*fakeHTTPSManager)(nil)
	_ core.CertRequester    = (*fakeHTTPSManager)(nil)
)
