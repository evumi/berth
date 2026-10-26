//go:build devserver

package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/paneldomain"
	"github.com/evumi/berth/internal/panel/panelurl"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// devResolver answers DNS offline so the panel domain UI can be exercised: names starting
// with "missing." have no records, names starting with "wrong." resolve to an address no node
// has, every other name resolves to --public-ip and the fixture ingress node (tokyo-1).
type devResolver struct{ publicIP string }

func (r devResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	switch {
	case strings.HasPrefix(host, "missing."):
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	case strings.HasPrefix(host, "wrong."):
		return []netip.Addr{netip.MustParseAddr("203.0.113.99")}, nil
	}
	out := []netip.Addr{netip.MustParseAddr("198.51.100.20")}
	if ip, err := netip.ParseAddr(r.publicIP); err == nil {
		out = append(out, ip)
	}
	return out, nil
}

// newDevPanelDomain is the real setting over the devserver's database. There is no certificate
// manager: certificates stay pending until POST /__dev/panel-domain-cert (--dev-fixtures)
// stores one ({"status": "issued"|"failed"}).
func newDevPanelDomain(db *sqlite.DB, addr, publicIP string) (*panelurl.Provider, *paneldomain.Service, error) {
	pu := panelurl.New(panelurl.State{Local: "http://" + addr})
	pd := paneldomain.New(paneldomain.Config{
		Store: db.System(), Provider: pu, Local: "http://" + addr, PublicIP: publicIP,
		GRPCAddress: "127.0.0.1:7001", ACME: true, Resolver: devResolver{publicIP},
		GitHubConfigured: func() bool { return true },
	})
	return pu, pd, pd.Load(context.Background())
}

func devPanelDomainCert(db *sqlite.DB, pd *paneldomain.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Status string `json:"status"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		v, err := pd.Get(r.Context())
		if err != nil || v.Domain == "" {
			http.Error(w, "no panel domain", http.StatusConflict)
			return
		}
		if req.Status == "failed" {
			pd.ReportCert(v.Domain, certs.HostStatus{Status: "failed",
				Error:   "acme: error: 403 :: urn:ietf:params:acme:error:unauthorized :: Invalid response from http://" + v.Domain + "/.well-known/acme-challenge/x: 404",
				RetryAt: time.Now().Add(5 * time.Minute)})
			w.WriteHeader(http.StatusNoContent)
			return
		}
		pem, notAfter := devCertPEM()
		if err := db.System().UpsertCertificate(r.Context(), &core.Certificate{ID: certs.CertID(v.Domain), Domains: []string{v.Domain},
			CertPEM: pem, KeyCipher: []byte{0}, KeyNonce: []byte{0}, NotAfter: notAfter, RenewAfter: notAfter.Add(-30 * 24 * time.Hour)}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		pd.ReportCert(v.Domain, certs.HostStatus{Status: "issued", NotAfter: notAfter})
		w.WriteHeader(http.StatusNoContent)
	}
}

// devCertPEM is a placeholder: nothing serves it, only its presence and expiry matter.
func devCertPEM() ([]byte, time.Time) {
	return []byte("-----BEGIN CERTIFICATE-----\nZGV2\n-----END CERTIFICATE-----\n"), time.Now().Add(90 * 24 * time.Hour).UTC().Truncate(time.Second)
}
