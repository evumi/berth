package certs

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-acme/lego/v4/challenge/dns01"
)

func TestAWSv4SigningKeyAndCanonicalization(t *testing.T) {
	// Official AWS SigV4 documentation example signing key:
	// secret = "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", date = "20150830", region = "us-east-1", service = "iam"
	kDate := hmacSHA256([]byte("AWS4"+"wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"), "20150830")
	kRegion := hmacSHA256(kDate, "us-east-1")
	kService := hmacSHA256(kRegion, "iam")
	kSigning := hmacSHA256(kService, "aws4_request")
	const wantKey = "c4afb1cc5771d871763a393e44b703571b55cc28424d1a5e86da6ed3c154a4b9"
	if got := hex.EncodeToString(kSigning); got != wantKey {
		t.Fatalf("signing key = %s, want %s", got, wantKey)
	}

	// Query sorting & %20 (never +) encoding.
	q := url.Values{
		"name":     {"a b.example.com."},
		"maxitems": {"100"},
		"type":     {"TXT"},
	}
	if got, want := canonicalAWSQuery(q), "maxitems=100&name=a%20b.example.com.&type=TXT"; got != want {
		t.Fatalf("canonicalAWSQuery = %q, want %q", got, want)
	}

	req, err := http.NewRequest(http.MethodPost, "https://route53.amazonaws.com/2013-04-01/hostedzone/Z123/rrset?maxitems=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("<ChangeResourceRecordSetsRequest/>")
	req.Header.Set("Content-Type", "application/xml")
	fixed := time.Date(2026, 12, 2, 4, 5, 6, 0, time.UTC)
	signAWSv4(req, body, "AKIAEXAMPLE", "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", route53Region, route53Service, fixed)

	if got := req.Header.Get("X-Amz-Date"); got != "20261202T040506Z" {
		t.Fatalf("X-Amz-Date = %q", got)
	}
	if got := req.Header.Get("X-Amz-Content-Sha256"); got != sha256Hex(body) {
		t.Fatalf("X-Amz-Content-Sha256 = %q", got)
	}
	auth := req.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIAEXAMPLE/20261202/us-east-1/route53/aws4_request, SignedHeaders=content-type;host;x-amz-content-sha256;x-amz-date, Signature=") {
		t.Fatalf("unexpected Authorization header: %q", auth)
	}
	// Deterministic signing: re-signing with the same inputs produces the exact same header.
	req2, _ := http.NewRequest(http.MethodPost, "https://route53.amazonaws.com/2013-04-01/hostedzone/Z123/rrset?maxitems=1", nil)
	req2.Header.Set("Content-Type", "application/xml")
	signAWSv4(req2, body, "AKIAEXAMPLE", "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", route53Region, route53Service, fixed)
	if req2.Header.Get("Authorization") != auth {
		t.Fatal("signature is not deterministic")
	}
}

func TestRoute53ClientRetryAndErrorSanitization(t *testing.T) {
	oldDelay := route53RetryDelay
	route53RetryDelay = time.Millisecond
	t.Cleanup(func() { route53RetryDelay = oldDelay })

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n < 3 {
			r53Err(w, http.StatusTooManyRequests, "Throttling")
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		fmt.Fprint(w, `<ListHostedZonesResponse xmlns="https://route53.amazonaws.com/doc/2013-04-01/"><HostedZones><HostedZone><Id>/hostedzone/Z1</Id><Name>example.com.</Name><Config><PrivateZone>false</PrivateZone></Config></HostedZone></HostedZones><IsTruncated>false</IsTruncated></ListHostedZonesResponse>`)
	}))
	t.Cleanup(srv.Close)

	oldEP := route53BaseEndpoint
	route53BaseEndpoint = srv.URL
	t.Cleanup(func() { route53BaseEndpoint = oldEP })

	zones, err := route53Zones(context.Background(), DNSCredentials{Kind: "route53", KeyID: fakeKeyID, KeySecret: fakeKeySec})
	if err != nil {
		t.Fatalf("route53Zones failed after retries: %v", err)
	}
	if attempts.Load() != 3 || len(zones) != 1 || zones[0] != "example.com" {
		t.Fatalf("attempts=%d zones=%v", attempts.Load(), zones)
	}

	// InvalidChangeBatch root element parsing and secret exclusion.
	errBatch := parseRoute53Error(400, []byte(`<InvalidChangeBatch xmlns="https://route53.amazonaws.com/doc/2013-04-01/"><Messages><Message>secret `+fakeKeySec+`</Message></Messages></InvalidChangeBatch>`))
	if errBatch.Code != "InvalidChangeBatch" {
		t.Fatalf("code = %q, want InvalidChangeBatch", errBatch.Code)
	}
	if strings.Contains(errBatch.Error(), fakeKeySec) {
		t.Fatalf("secret leaked in error: %v", errBatch)
	}
	errStd := parseRoute53Error(403, []byte(`<ErrorResponse><Error><Code>AccessDenied</Code><Message>leaked `+fakeKeySec+`</Message></Error></ErrorResponse>`))
	if errStd.Code != "AccessDenied" || strings.Contains(errStd.Error(), fakeKeySec) {
		t.Fatalf("bad parsed error: %v", errStd)
	}
}

func TestRoute53ACMEProviderConcurrentTXTAndGetChange(t *testing.T) {
	oldPoll := route53PollInterval
	route53PollInterval = time.Millisecond
	t.Cleanup(func() { route53PollInterval = oldPoll })

	f := newFakeR53(t)
	f.addZone("example.com")

	var getChangeCalls atomic.Int32
	// Wrap fakeR53's handler to also serve GET /2013-04-01/change/C1 (PENDING -> INSYNC).
	wrapped := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/2013-04-01/change/") {
			status := "PENDING"
			if getChangeCalls.Add(1) >= 2 {
				status = "INSYNC"
			}
			w.Header().Set("Content-Type", "text/xml")
			fmt.Fprintf(w, `<GetChangeResponse xmlns="https://route53.amazonaws.com/doc/2013-04-01/"><ChangeInfo><Id>/change/C1</Id><Status>%s</Status></ChangeInfo></GetChangeResponse>`, status)
			return
		}
		f.serve(w, r)
	}))
	t.Cleanup(wrapped.Close)
	route53BaseEndpoint = wrapped.URL

	ctx := context.Background()
	p := newRoute53ACMEProvider(ctx, f.creds(), route53HTTPClient())
	p.challengeInfo = func(domain, keyAuth string) dns01.ChallengeInfo {
		fqdn := "_acme-challenge." + strings.TrimPrefix(domain, "*.") + "."
		return dns01.ChallengeInfo{FQDN: fqdn, EffectiveFQDN: fqdn, Value: keyAuth}
	}

	// Concurrent apex + wildcard challenges share the exact same _acme-challenge.example.com TXT RRset.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		errs <- p.Present("example.com", "tok1", "val-apex")
	}()
	go func() {
		defer wg.Done()
		errs <- p.Present("*.example.com", "tok2", "val-wild")
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Present error: %v", err)
		}
	}
	if getChangeCalls.Load() < 2 {
		t.Fatalf("expected GetChange polling, got %d calls", getChangeCalls.Load())
	}

	vals := f.values("_acme-challenge.example.com", "TXT")
	if len(vals) != 2 {
		t.Fatalf("TXT values after concurrent Present = %v, want 2", vals)
	}

	// Removing one challenge keeps the other.
	if err := p.CleanUp("example.com", "tok1", "val-apex"); err != nil {
		t.Fatalf("CleanUp apex: %v", err)
	}
	vals = f.values("_acme-challenge.example.com", "TXT")
	if len(vals) != 1 || vals[0] != `"val-wild"` {
		t.Fatalf("TXT values after first CleanUp = %v, want [\"val-wild\"]", vals)
	}

	// Removing the second challenge deletes the RRset cleanly.
	if err := p.CleanUp("*.example.com", "tok2", "val-wild"); err != nil {
		t.Fatalf("CleanUp wildcard: %v", err)
	}
	if vals := f.values("_acme-challenge.example.com", "TXT"); len(vals) != 0 {
		t.Fatalf("TXT values after final CleanUp = %v, want empty", vals)
	}
	// Idempotent second cleanup succeeds.
	if err := p.CleanUp("*.example.com", "tok2", "val-wild"); err != nil {
		t.Fatalf("idempotent CleanUp: %v", err)
	}

	// Cancelled order context fails Present without issuing writes.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	pc := newRoute53ACMEProvider(cctx, f.creds(), route53HTTPClient())
	if err := pc.Present("example.com", "t", "v"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Present = %v, want context.Canceled", err)
	}
}

func TestPanelHasNoAWSSDKDependency(t *testing.T) {
	cmd := exec.Command("go", "list", "-buildvcs=false", "-f", `{{range .Deps}}{{.}}{{"\n"}}{{end}}`, "github.com/evumi/berth/cmd/berth-panel")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list failed: %v\n%s", err, out)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "github.com/aws/aws-sdk-go-v2") || strings.HasPrefix(line, "github.com/aws/smithy-go") {
			t.Errorf("berth-panel unexpectedly depends on %s", line)
		}
	}
}

func TestRoute53DedicatedChallengeZoneThrottlingAndIDValidation(t *testing.T) {
	oldDelay := route53RetryDelay
	oldPoll := route53PollInterval
	route53RetryDelay = time.Millisecond
	route53PollInterval = time.Millisecond
	t.Cleanup(func() {
		route53RetryDelay = oldDelay
		route53PollInterval = oldPoll
	})

	// Dedicated hosted zone matching the full challenge FQDN (_acme-challenge.app.example.com).
	f := newFakeR53(t)
	f.addZone("_acme-challenge.app.example.com")

	var throttled atomic.Int32
	wrapped := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/hostedzonesbyname") && throttled.Add(1) == 1 {
			r53Err(w, http.StatusTooManyRequests, "ThrottlingException")
			return
		}
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/2013-04-01/change/") {
			w.Header().Set("Content-Type", "text/xml")
			fmt.Fprint(w, `<GetChangeResponse xmlns="https://route53.amazonaws.com/doc/2013-04-01/"><ChangeInfo><Id>/change/C1</Id><Status>INSYNC</Status></ChangeInfo></GetChangeResponse>`)
			return
		}
		f.serve(w, r)
	}))
	t.Cleanup(wrapped.Close)
	route53BaseEndpoint = wrapped.URL

	p := newRoute53ACMEProvider(context.Background(), f.creds(), route53HTTPClient())
	p.challengeInfo = func(domain, keyAuth string) dns01.ChallengeInfo {
		fqdn := "_acme-challenge." + strings.TrimPrefix(domain, "*.") + "."
		return dns01.ChallengeInfo{FQDN: fqdn, EffectiveFQDN: fqdn, Value: keyAuth}
	}
	if err := p.Present("app.example.com", "tok", "val-dedicated"); err != nil {
		t.Fatalf("Present against dedicated challenge zone failed: %v", err)
	}
	if vals := f.values("_acme-challenge.app.example.com", "TXT"); len(vals) != 1 || vals[0] != `"val-dedicated"` {
		t.Fatalf("TXT values = %v", vals)
	}
	if err := p.CleanUp("app.example.com", "tok", "val-dedicated"); err != nil {
		t.Fatalf("CleanUp failed: %v", err)
	}

	// ID validation rejects path traversal and unexpected characters.
	for _, bad := range []string{"", "../other", "Z123/foo", "Z123?x=1", "Z 123"} {
		if validRoute53ID(bad) {
			t.Errorf("validRoute53ID(%q) = true, want false", bad)
		}
	}
	for _, good := range []string{"Z0123456789ABCDEF", "C12345_ABC-9"} {
		if !validRoute53ID(good) {
			t.Errorf("validRoute53ID(%q) = false, want true", good)
		}
	}
}
