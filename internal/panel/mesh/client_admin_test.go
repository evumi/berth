package mesh

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// The answers are those of Headscale 0.29.9.
func TestClientAdministration(t *testing.T) {
	ctx := context.Background()
	const first, second = "hskey-api-aaaaaaaaaaaa-one", "hskey-api-bbbbbbbbbbbb-two"
	valid := first
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.RequestURI())
		body, _ := io.ReadAll(r.Body)
		if strings.HasPrefix(r.URL.Path, "/api/") && r.Header.Get("Authorization") != "Bearer "+valid {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "Unauthorized")
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /health":
			_, _ = io.WriteString(w, `{"status":"pass"}`)
		case "GET /version":
			_, _ = io.WriteString(w, `{"version":"v0.29.9"}`)
		case "GET /key":
			_, _ = io.WriteString(w, `{"legacyPublicKey":"","publicKey":"mkey:abc"}`)
		case "GET /api/v1/apikey":
			_, _ = io.WriteString(w, `{"apiKeys":[{"id":"7","prefix":"hskey-api-aaaaaaaaaaaa-***","expiration":"2027-01-02T03:04:05Z"}]}`)
		case "POST /api/v1/apikey":
			var in struct{ Expiration time.Time }
			if err := json.Unmarshal(body, &in); err != nil || in.Expiration.Year() != 2027 {
				t.Errorf("create: %s", body)
			}
			_, _ = io.WriteString(w, `{"apiKey":"`+second+`"}`)
		case "POST /api/v1/apikey/expire":
			if string(body) != `{"id":"7"}` {
				t.Errorf("expire: %s", body)
			}
			_, _ = io.WriteString(w, `{}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL, first, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Healthy(ctx); err != nil {
		t.Fatal(err)
	}
	if v, err := c.Version(ctx); err != nil || v != "v0.29.9" {
		t.Fatalf("version %q, %v", v, err)
	}
	if k, err := c.PublicKey(ctx); err != nil || k != "mkey:abc" {
		t.Fatalf("key %q, %v", k, err)
	}
	keys, err := c.APIKeys(ctx)
	if err != nil || len(keys) != 1 || !keys[0].Names(first) || keys[0].Names(second) {
		t.Fatalf("keys %+v, %v", keys, err)
	}
	made, err := c.CreateAPIKey(ctx, time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC))
	if err != nil || made != second {
		t.Fatalf("created %q, %v", made, err)
	}
	valid = second
	if err := c.ExpireAPIKey(ctx, "7"); err == nil || strings.Contains(err.Error(), first) {
		t.Fatalf("a refused key: %v", err)
	}
	c.SetAPIKey(second)
	if err := c.ExpireAPIKey(ctx, "7"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(calls, "GET /key?v=113") {
		t.Fatalf("calls %v", calls)
	}
}

func TestAPIKeyNames(t *testing.T) {
	for _, c := range []struct {
		prefix, plain string
		want          bool
	}{
		{"hskey-api-aaaaaaaaaaaa-***", "hskey-api-aaaaaaaaaaaa-secret", true},
		{"hskey-api-aaaaaaaaaaaa-***", "hskey-api-aaaaaaaaaaab-secret", false},
		{"***", "anything", false},
		{"", "anything", false},
	} {
		if got := (APIKey{Prefix: c.prefix}).Names(c.plain); got != c.want {
			t.Errorf("%q names %q: %v", c.prefix, c.plain, got)
		}
	}
}
