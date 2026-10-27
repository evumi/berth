package certs

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/letsencrypt/pebble/v2/ca"
	"github.com/letsencrypt/pebble/v2/db"
	"github.com/letsencrypt/pebble/v2/va"
	"github.com/letsencrypt/pebble/v2/wfe"
	"github.com/miekg/dns"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/secrets"
)

// loopbackDNS answers every A query with 127.0.0.1, so pebble's validator reaches the panel's
// challenge handler for any name.
func loopbackDNS(t *testing.T) string {
	t.Helper()
	// pebble's validator queries over TCP.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &dns.Server{Listener: l, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		for _, q := range r.Question {
			if q.Qtype == dns.TypeA {
				m.Answer = append(m.Answer, &dns.A{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.ParseIP("127.0.0.1")})
			}
		}
		_ = w.WriteMsg(m)
	})}
	go func() { _ = srv.ActivateAndServe() }()
	t.Cleanup(func() { _ = srv.Shutdown() })
	return l.Addr().String()
}

// TestPebbleHTTP01 runs a real ACME exchange against an in-process pebble: account
// registration, an order validated over HTTP-01 against ChallengeHandler, issuance, storage
// with the key sealed by the real secrets.Box, domain status, and ARI.
func TestPebbleHTTP01(t *testing.T) {
	t.Setenv("PEBBLE_VA_NOSLEEP", "1")
	t.Setenv("PEBBLE_WFE_NONCEREJECT", "0")
	box, err := secrets.New(bytes.Repeat([]byte{7}, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	var keys Keys = box

	// The panel's challenge endpoint, as Traefik would route it.
	st := memstore.New()
	ch := NewHTTPChallenges(st)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle(ChallengePath, ch)
	hs := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = hs.Serve(lis) }()
	t.Cleanup(func() { _ = hs.Close() })
	httpPort := lis.Addr().(*net.TCPAddr).Port

	logger := log.New(io.Discard, "", 0)
	mem := db.NewMemoryStore()
	authority := ca.New(logger, mem, "", "ecdsa", 0, 1, map[string]ca.Profile{"default": {Description: "default"}})
	validator := va.New(logger, httpPort, 0, false, loopbackDNS(t), mem)
	front := wfe.New(logger, mem, validator, authority, nil, false, false, 0, 0)
	acme := httptest.NewTLSServer(pebbleFinalizationBarrier(front.Handler(), mem))
	t.Cleanup(acme.Close)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: acme.Certificate().Raw})

	dir := t.TempDir()
	cfg := Config{DataDir: dir, Email: "ops@example.org", DirectoryURL: acme.URL + wfe.DirectoryPath, CACertsPEM: caPEM}
	cfg.defaults()
	iss, err := NewLegoIssuer(cfg, keys, ch)
	if err != nil {
		t.Fatal(err)
	}
	routes := &countRoutes{}
	m := newManager(cfg, st, keys, routes, iss, ch)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	d := &core.Domain{ID: "d1", OrgID: "org1", ServiceID: "s1", EnvironmentID: "e1", Hostname: "shop.berth.test", CertStatus: "pending"}
	if err := st.Org("org1").CreateDomain(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	ds, _ := st.Org("org1").Domains(ctx, "s1", "e1")
	if ds[0].CertStatus != "issued" {
		t.Fatalf("domain = %+v", ds[0])
	}
	certs, _ := st.System().Certificates(ctx)
	if len(certs) != 1 || routes.n != 1 {
		t.Fatalf("certs = %d, refreshes = %d", len(certs), routes.n)
	}
	c := certs[0]
	blk, _ := pem.Decode(c.CertPEM)
	leaf, err := x509.ParseCertificate(blk.Bytes)
	if err != nil || leaf.DNSNames[0] != "shop.berth.test" || !leaf.NotAfter.Equal(c.NotAfter) {
		t.Fatalf("leaf = %v, %v", leaf, err)
	}
	if !c.RenewAfter.After(time.Now()) || !c.RenewAfter.Before(c.NotAfter) {
		t.Fatalf("renew_after = %v (not_after %v)", c.RenewAfter, c.NotAfter)
	}
	if bytes.Contains(c.KeyCipher, []byte("PRIVATE KEY")) {
		t.Fatal("certificate key stored in the clear")
	}
	if key, err := keys.OpenCertKey(c.ID, c.KeyCipher, c.KeyNonce); err != nil || !bytes.Contains(key, []byte("PRIVATE KEY")) {
		t.Fatalf("key: %v", err)
	}
	if _, err := keys.OpenCertKey("crt_other", c.KeyCipher, c.KeyNonce); err == nil {
		t.Fatal("sealed key opened under another certificate id")
	}
	// pebble implements ARI.
	if at, ok := iss.RenewAt(ctx, leaf); !ok || at.After(c.NotAfter) {
		t.Fatalf("ARI = %v, %v", at, ok)
	}

	// The account is persisted (0600, key sealed) and reused by a new issuer.
	acct, err := filepath.Glob(filepath.Join(dir, "acme", "account-*.json"))
	if err != nil || len(acct) != 1 {
		t.Fatalf("account files = %v", acct)
	}
	fi, _ := os.Stat(acct[0])
	b, _ := os.ReadFile(acct[0])
	if fi.Mode().Perm() != 0o600 || len(b) == 0 || bytes.Contains(b, []byte("PRIVATE KEY")) {
		t.Fatalf("account file mode %v:\n%s", fi.Mode().Perm(), b)
	}
	iss2, _ := NewLegoIssuer(cfg, keys, ch)
	if _, _, err := iss2.Obtain(ctx, []string{"api.berth.test"}, false); err != nil {
		t.Fatalf("second issuer with the saved account: %v", err)
	}
	if u, _ := iss2.loadUser(); u.Registration == nil || u.Registration.URI != iss.user.Registration.URI {
		t.Fatal("account was not reused")
	}
}

// Pebble 2.10.1's Order takes an RLock and calls orderForDisplay, which takes
// another RLock. If CompleteOrder queues a writer between them, the test CA
// deadlocks. Keep the real ACME exchange but hold its finalize response until
// asynchronous issuance finishes, before the client can poll that order.
func pebbleFinalizationBarrier(next http.Handler, mem *db.MemoryStore) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/finalize-order/") {
			next.ServeHTTP(w, r)
			return
		}
		out := httptest.NewRecorder()
		next.ServeHTTP(out, r)
		if out.Code >= 200 && out.Code < 300 {
			order := mem.GetOrderByID(strings.TrimPrefix(r.URL.Path, "/finalize-order/"))
			if order == nil {
				http.Error(w, "test CA lost the finalized order", http.StatusInternalServerError)
				return
			}
			deadline := time.NewTimer(30 * time.Second)
			defer deadline.Stop()
			tick := time.NewTicker(time.Millisecond)
			defer tick.Stop()
			for {
				order.RLock()
				issued := order.CertificateObject != nil
				order.RUnlock()
				if issued {
					break
				}
				select {
				case <-r.Context().Done():
					return
				case <-deadline.C:
					http.Error(w, "test CA did not finish issuance", http.StatusGatewayTimeout)
					return
				case <-tick.C:
				}
			}
		}
		for name, values := range out.Header() {
			w.Header()[name] = values
		}
		w.WriteHeader(out.Code)
		_, _ = w.Write(out.Body.Bytes())
	})
}
