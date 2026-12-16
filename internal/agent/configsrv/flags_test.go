package configsrv

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/flags"
)

func TestFlagsEndpointAndLongPoll(t *testing.T) {
	ctx := context.Background()
	port := freePort(t)
	dk := &fakeDocker{nets: map[string]Net{
		"berth-env_a": {Name: "berth-env_a", Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
	}}
	s := New(Config{Port: port, Docker: dk})
	defer s.Close()
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	tokA, _ := configdoc.NewToken()
	tokOther, _ := configdoc.NewToken()

	_, fdoc1, err := flags.Canonical(flags.Document{Flags: []flags.Flag{{
		Key:        "checkout_v2",
		Status:     flags.StatusRunning,
		Percentage: 0,
		Salt:       "salt_1234567890ab",
		Overrides:  map[string]string{"u_beta": "treatment"},
	}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ec := envCfg("env_a", `{"x":1}`, 1, th(tokA, time.Time{}))
	ec.FlagsVersion = 1
	ec.FlagsDigest = flags.Digest(fdoc1)
	ec.FlagsDocument = fdoc1
	if err := s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{ec}}); err != nil {
		t.Fatal(err)
	}

	base := "http://127.0.0.1:" + strconv.Itoa(port)
	do := func(method, path, tok string, body []byte, inm string) *http.Response {
		t.Helper()
		var rdr *bytes.Reader
		if body != nil {
			rdr = bytes.NewReader(body)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req, err := http.NewRequest(method, base+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if inm != "" {
			req.Header.Set("If-None-Match", inm)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// Wrong token rejected.
	res := do("GET", "/v1/flags", tokOther, nil, "")
	res.Body.Close()
	if res.StatusCode != 401 {
		t.Fatalf("wrong token got %d, want 401", res.StatusCode)
	}

	// GET /v1/flags returns version 1 + ETag.
	res = do("GET", "/v1/flags", tokA, nil, "")
	etag := res.Header.Get("ETag")
	ver := res.Header.Get("Berth-Flags-Version")
	res.Body.Close()
	if res.StatusCode != 200 || ver != "1" || etag == "" {
		t.Fatalf("GET /v1/flags: status=%d ver=%q etag=%q", res.StatusCode, ver, etag)
	}

	// POST /v1/flags/evaluate evaluates in memory on the node agent.
	res = do("POST", "/v1/flags/evaluate", tokA, []byte(`{"subject":"u_beta"}`), "")
	var evalOut struct {
		Version int64                   `json:"version"`
		Flags   map[string]flags.Result `json:"flags"`
	}
	if err := json.NewDecoder(res.Body).Decode(&evalOut); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || evalOut.Version != 1 || !evalOut.Flags["checkout_v2"].Enabled || evalOut.Flags["checkout_v2"].Reason != flags.ReasonOverride {
		t.Fatalf("evaluate: status=%d out=%+v", res.StatusCode, evalOut)
	}

	// Long poll wakes when flags update (and NOT on config-only update).
	woke := make(chan string, 1)
	go func() {
		r := do("GET", "/v1/flags?wait=5", tokA, nil, etag)
		defer r.Body.Close()
		woke <- r.Header.Get("Berth-Flags-Version")
	}()
	time.Sleep(40 * time.Millisecond)

	_, fdoc2, _ := flags.Canonical(flags.Document{Flags: []flags.Flag{{
		Key:        "checkout_v2",
		Status:     flags.StatusCompleted,
		Percentage: 100,
		Salt:       "salt_1234567890ab",
	}}}, nil)
	ec2 := envCfg("env_a", `{"x":1}`, 1, th(tokA, time.Time{}))
	ec2.FlagsVersion = 2
	ec2.FlagsDigest = flags.Digest(fdoc2)
	ec2.FlagsDocument = fdoc2
	if err := s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{ec2}}); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-woke:
		if v != "2" {
			t.Fatalf("woke version = %q, want 2", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("flags long poll did not wake on push")
	}

	// Empty FlagsDocument with non-zero FlagsVersion or FlagsDigest is rejected (M7).
	bad := envCfg("env_a", `{"x":1}`, 1, th(tokA, time.Time{}))
	bad.FlagsVersion = 3
	bad.FlagsDigest = ""
	bad.FlagsDocument = nil
	if err := s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{bad}}); err == nil {
		t.Fatal("expected error when FlagsDocument is empty with non-zero FlagsVersion")
	}
}
