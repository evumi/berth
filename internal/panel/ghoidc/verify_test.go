package ghoidc

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const testIssuer = "https://token.actions.githubusercontent.com"
const testAudience = "https://panel.example/actions/callback/123"

func privateKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}
func sign(t *testing.T, key any, alg jose.SignatureAlgorithm, kid string, claims any) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", kid).WithHeader("jku", "https://attacker.invalid/keys"))
	if err != nil {
		t.Fatal(err)
	}
	token, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return token
}
func validClaims(now time.Time) map[string]any {
	return map[string]any{
		"iss": testIssuer, "aud": testAudience, "jti": "unique-token",
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
		"repository_id": "987654321012345678", "repository_owner_id": "123",
		"workflow_ref":     "org/repo/.github/workflows/build.yml@refs/heads/main",
		"job_workflow_ref": "org/trusted/.github/workflows/build.yml@abcdef",
		"event_name":       "push", "ref": "refs/heads/main", "run_id": "456", "run_attempt": "2", "runner_environment": "github-hosted",
		"repository": "org/repo", "sha": "c0ffee", "actor": "octocat", "environment": "production",
	}
}
func jwks(keys ...jose.JSONWebKey) string {
	b, err := json.Marshal(jose.JSONWebKeySet{Keys: keys})
	if err != nil {
		panic(err)
	}
	return string(b)
}
func public(key *rsa.PrivateKey, kid string) jose.JSONWebKey {
	return jose.JSONWebKey{Key: &key.PublicKey, KeyID: kid, Algorithm: "RS256", Use: "sig"}
}
func verifier(t *testing.T, url string, now func() time.Time) *Verifier {
	t.Helper()
	v, err := New(Config{Issuer: testIssuer, JWKSURL: url, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestVerify(t *testing.T) {
	key, wrong := privateKey(t), privateKey(t)
	now := time.Unix(1800000000, 0)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		io.WriteString(w, jwks(public(key, "one")))
	}))
	defer server.Close()
	v := verifier(t, server.URL, func() time.Time { return now })
	cases := []struct {
		name   string
		change func(map[string]any)
		ok     bool
	}{
		{"valid", nil, true},
		{"audience array singleton", func(c map[string]any) { c["aud"] = []string{testAudience} }, true},
		{"wrong issuer", func(c map[string]any) { c["iss"] = testIssuer + "/" }, false},
		{"wrong audience", func(c map[string]any) { c["aud"] = testAudience + "/" }, false},
		{"multiple audiences", func(c map[string]any) { c["aud"] = []string{testAudience, "other"} }, false},
		{"no audience", func(c map[string]any) { delete(c, "aud") }, false},
		{"no jti", func(c map[string]any) { delete(c, "jti") }, false},
		{"blank jti", func(c map[string]any) { c["jti"] = " " }, false},
		{"no exp", func(c map[string]any) { delete(c, "exp") }, false},
		{"no nbf", func(c map[string]any) { delete(c, "nbf") }, false},
		{"no iat", func(c map[string]any) { delete(c, "iat") }, false},
		{"expired", func(c map[string]any) {
			c["iat"] = now.Add(-5 * time.Minute).Unix()
			c["nbf"] = c["iat"]
			c["exp"] = now.Add(-61 * time.Second).Unix()
		}, false},
		{"expiry skew boundary", func(c map[string]any) {
			c["iat"] = now.Add(-5 * time.Minute).Unix()
			c["nbf"] = c["iat"]
			c["exp"] = now.Add(-time.Minute).Unix()
		}, false},
		{"expiry within skew", func(c map[string]any) {
			c["iat"] = now.Add(-5 * time.Minute).Unix()
			c["nbf"] = c["iat"]
			c["exp"] = now.Add(-59 * time.Second).Unix()
		}, true},
		{"future iat", func(c map[string]any) { c["iat"] = now.Add(61 * time.Second).Unix() }, false},
		{"future nbf", func(c map[string]any) { c["nbf"] = now.Add(61 * time.Second).Unix() }, false},
		{"future skew boundary", func(c map[string]any) { c["iat"] = now.Add(time.Minute).Unix(); c["nbf"] = c["iat"] }, true},
		{"long lifetime", func(c map[string]any) { c["exp"] = now.Add(10*time.Minute + time.Second).Unix() }, false},
		{"max lifetime", func(c map[string]any) { c["exp"] = now.Add(10 * time.Minute).Unix() }, true},
		{"negative lifetime", func(c map[string]any) { c["exp"] = now.Add(-time.Second).Unix() }, false},
		{"empty lifetime", func(c map[string]any) { c["exp"] = c["iat"] }, false},
		{"nbf after expiry", func(c map[string]any) { c["nbf"] = now.Add(6 * time.Minute).Unix() }, false},
		{"numeric repository id", func(c map[string]any) { c["repository_id"] = 123 }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validClaims(now)
			if tc.change != nil {
				tc.change(c)
			}
			got, err := v.Verify(context.Background(), sign(t, key, jose.RS256, "one", c), testAudience)
			if (err == nil) != tc.ok {
				t.Fatalf("Verify = %v, want success %v", err, tc.ok)
			}
			if err != nil && got != nil {
				t.Fatal("claims returned on failure")
			}
			if tc.ok && (got.RepositoryID != c["repository_id"] || got.RepositoryOwnerID != "123" || got.WorkflowRef != c["workflow_ref"] || got.JobWorkflowRef != c["job_workflow_ref"] || got.EventName != "push" || got.Ref != "refs/heads/main" || got.RunID != "456" || got.RunAttempt != "2" || got.RunnerEnvironment != "github-hosted" || got.ID != "unique-token" ||
				got.Repository != "org/repo" || got.SHA != "c0ffee" || got.Actor != "octocat" || got.Environment != "production") {
				t.Fatalf("claims lost: %+v", got)
			}
		})
	}
	for name, token := range map[string]string{
		"wrong signature": sign(t, wrong, jose.RS256, "one", validClaims(now)),
		"RS512":           sign(t, key, jose.RS512, "one", validClaims(now)),
		"HS256":           sign(t, []byte(strings.Repeat("x", 32)), jose.HS256, "one", validClaims(now)),
		"missing kid":     sign(t, key, jose.RS256, "", validClaims(now)),
		"unknown kid":     sign(t, key, jose.RS256, "other", validClaims(now)),
		"none":            "eyJhbGciOiJub25lIn0.e30.", "malformed": "broken", "large": strings.Repeat("x", maxTokenBytes+1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := v.Verify(context.Background(), token, testAudience); err == nil {
				t.Fatal("accepted invalid token")
			}
		})
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d; token headers or failures caused extra fetches", requests.Load())
	}
}

func TestCacheRotationAndExpiry(t *testing.T) {
	key, rotated := privateKey(t), privateKey(t)
	var clock atomic.Int64
	clock.Store(1800000000)
	now := func() time.Time { return time.Unix(clock.Load(), 0) }
	var body atomic.Value
	body.Store(jwks(public(key, "one")))
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); io.WriteString(w, body.Load().(string)) }))
	defer server.Close()
	v := verifier(t, server.URL, now)
	check := func(key *rsa.PrivateKey, kid string, ok bool) {
		t.Helper()
		_, err := v.Verify(context.Background(), sign(t, key, jose.RS256, kid, validClaims(now())), testAudience)
		if (err == nil) != ok {
			t.Fatalf("kid %s: %v, want success %v", kid, err, ok)
		}
	}
	check(key, "one", true)
	body.Store(jwks(public(rotated, "two")))
	check(rotated, "two", false)
	clock.Add(60)
	check(rotated, "two", true)
	check(key, "one", false)
	// New misses share one refresh budget, regardless of their kid.
	for range 20 {
		check(key, "missing", false)
	}
	if requests.Load() != 2 {
		t.Fatal("refresh was not throttled")
	}
	clock.Add(3599)
	body.Store("broken")
	check(rotated, "two", true)
	clock.Add(1)
	check(rotated, "two", false)
	check(rotated, "two", false)
	if requests.Load() != 3 {
		t.Fatalf("requests = %d", requests.Load())
	}
	clock.Add(60)
	body.Store(jwks(public(rotated, "two")))
	check(rotated, "two", true)
}

func TestConcurrentFetch(t *testing.T) {
	key := privateKey(t)
	now := time.Unix(1800000000, 0)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		io.WriteString(w, jwks(public(key, "one")))
	}))
	defer server.Close()
	v := verifier(t, server.URL, func() time.Time { return now })
	token := sign(t, key, jose.RS256, "one", validClaims(now))
	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() {
			if _, err := v.Verify(context.Background(), token, testAudience); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if requests.Load() != 1 {
		t.Fatalf("requests = %d", requests.Load())
	}
}

func TestBadJWKS(t *testing.T) {
	key := privateKey(t)
	now := time.Unix(1800000000, 0)
	encryption, otherAlg := public(key, "one"), public(key, "one")
	encryption.Use = "enc"
	otherAlg.Algorithm = "RS512"
	for name, body := range map[string]string{
		"malformed": "{", "trailing JSON": "{\"keys\":[]}{}", "empty": `{"keys":[]}`,
		"too large":  strings.Repeat(" ", maxJWKSBytes+1),
		"duplicate":  jwks(public(key, "one"), public(key, "one")),
		"encryption": jwks(encryption), "wrong algorithm": jwks(otherAlg),
		"symmetric": jwks(jose.JSONWebKey{Key: []byte("secret"), KeyID: "one"}),
		"private":   jwks(jose.JSONWebKey{Key: key, KeyID: "one"}),
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
			defer server.Close()
			v := verifier(t, server.URL, func() time.Time { return now })
			if _, err := v.Verify(context.Background(), sign(t, key, jose.RS256, "one", validClaims(now)), testAudience); err == nil {
				t.Fatal("accepted bad JWKS")
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHTTPFailuresAndContext(t *testing.T) {
	key := privateKey(t)
	now := time.Unix(1800000000, 0)
	token := sign(t, key, jose.RS256, "one", validClaims(now))
	for _, status := range []int{http.StatusFound, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var redirects atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				redirects.Add(1)
				io.WriteString(w, jwks(public(key, "one")))
			}))
			defer target.Close()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", target.URL)
				w.WriteHeader(status)
			}))
			defer server.Close()
			v := verifier(t, server.URL, func() time.Time { return now })
			if _, err := v.Verify(context.Background(), token, testAudience); err == nil {
				t.Fatal("accepted HTTP failure")
			}
			if redirects.Load() != 0 {
				t.Fatal("followed redirect")
			}
		})
	}
	t.Run("fetch deadline", func(t *testing.T) {
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			deadline, ok := r.Context().Deadline()
			if !ok || time.Until(deadline) > fetchTimeout {
				t.Error("missing bounded context")
			}
			return nil, errors.New("transport failure")
		})}
		v, err := New(Config{Issuer: testIssuer, JWKSURL: "https://trusted.example/keys", Client: client, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = v.Verify(context.Background(), token, testAudience); err == nil {
			t.Fatal("accepted failed fetch")
		}
	})
	t.Run("cancellation", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
		defer server.Close()
		v := verifier(t, server.URL, func() time.Time { return now })
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if _, err := v.Verify(ctx, token, testAudience); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v", err)
		}
		v.gate <- struct{}{}
		defer func() { <-v.gate }()
		if _, err := v.Verify(ctx, token, testAudience); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("queued error = %v", err)
		}
	})
}

func TestConfig(t *testing.T) {
	for _, cfg := range []Config{{}, {Issuer: testIssuer}, {Issuer: testIssuer, JWKSURL: "file:///keys"}, {Issuer: testIssuer, JWKSURL: "https://user:pass@example.com/keys"}} {
		if _, err := New(cfg); err == nil {
			t.Fatalf("accepted config %+v", cfg)
		}
	}
}
