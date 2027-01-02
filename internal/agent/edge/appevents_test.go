package edge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/signing"
)

var (
	keyA  = core.WAFEventKey{ID: "wek_a", Secret: strings.Repeat("a1", 32)}
	keyA2 = core.WAFEventKey{ID: "wek_a2", Secret: strings.Repeat("a2", 32)}
	keyB  = core.WAFEventKey{ID: "wek_b", Secret: strings.Repeat("b1", 32)}
)

// withKeys puts the keys into the host's profile, as the panel does.
func withKeys(h detHost, keys ...core.WAFEventKey) detHost {
	inner := h.mod
	h.mod = func(eh *agentpb.EdgeHost) {
		var p core.WAFDetectionProfile
		_ = json.Unmarshal(eh.WafDetectionJson, &p)
		p.EventKeys = keys
		eh.WafDetectionJson, _ = json.Marshal(p)
		if inner != nil {
			inner(eh)
		}
	}
	return h
}

func (f *detFixture) event(id string, mod func(*core.WAFAppEvent)) core.WAFAppEvent {
	ev := core.WAFAppEvent{ID: id, At: f.clk.Now(), Type: "signup_abuse", ClientIP: attacker, Severity: "high"}
	if mod != nil {
		mod(&ev)
	}
	return ev
}

func signed(k core.WAFEventKey, at time.Time, body string) string {
	return signing.HeaderValue([]byte(k.Secret), at, []byte(body)) + ",k=" + k.ID
}

func (f *detFixture) post(host, header, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "http://"+host+core.WAFEventsPath, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:40000"
	r.Header.Set("X-Forwarded-For", "198.51.100.9")
	r.Header.Set(signing.Header, header)
	w := httptest.NewRecorder()
	f.srv.ServeHTTP(w, r)
	return w
}

func (f *detFixture) tell(host string, k core.WAFEventKey, evs ...core.WAFAppEvent) *httptest.ResponseRecorder {
	b, _ := json.Marshal(evs)
	return f.post(host, signed(k, f.clk.Now(), string(b)), string(b))
}

func (f *detFixture) wantCode(w *httptest.ResponseRecorder, code int, text string) {
	f.t.Helper()
	if w.Code != code || !strings.Contains(w.Body.String(), text) {
		f.t.Fatalf("%d %s, want %d with %q", w.Code, w.Body, code, text)
	}
}

func appSignal(ds []core.WAFDetection) (*core.WAFDetection, *core.WAFDetectionSignal) {
	for i := range ds {
		for j := range ds[i].Signals {
			if ds[i].Signals[j].Kind == core.WAFSignalApp {
				return &ds[i], &ds[i].Signals[j]
			}
		}
	}
	return nil, nil
}

func TestAppEventRaisesItsClient(t *testing.T) {
	f := newDetFixture(t, Config{}, withKeys(detHost{rateHost: hostA, project: "prj_a", policy: enforce}, keyA, keyA2))
	f.wantCode(f.tell(hostA.host, keyA, f.event("e1", nil), f.event("e2", nil)), 202, `{"accepted":2,"ignored":0}`)
	f.wantCode(f.tell(hostA.host, keyA2, f.event("e3", func(e *core.WAFAppEvent) { e.Type, e.Severity = "invite_limit", "medium" })), 202, `"accepted":1`)
	d, sig := appSignal(f.reports())
	if d == nil || d.Client != attacker || d.EnvironmentID != hostA.env || d.ServiceID != hostA.svc || d.Requests != 0 || sig.Count != 3 || sig.Points != 30 || !slices.Equal(sig.Types, []string{"signup_abuse", "invite_limit"}) {
		t.Fatalf("%+v %+v", d, sig)
	}
	// One JSON object does as well as a list.
	b, _ := json.Marshal(f.event("e4", nil))
	f.wantCode(f.post(hostA.host, signed(keyA, f.clk.Now(), string(b)), string(b)), 202, `"accepted":1`)
}

func TestAppEventsNeedAValidSignature(t *testing.T) {
	a := withKeys(detHost{rateHost: hostA, project: "prj_a", policy: enforce}, keyA)
	b := withKeys(detHost{rateHost: hostB, project: "prj_b", policy: enforce}, keyB)
	plain := detHost{rateHost: rateHost{"c.example", "org_a", "env_c", "svc_c"}, project: "prj_a", policy: enforce}
	f := newDetFixture(t, Config{}, a, b, plain)
	f.clk.Advance(20 * time.Minute)
	now := f.clk.Now()
	raw, _ := json.Marshal(f.event("e1", nil))
	body := string(raw)
	good := signed(keyA, now, body)
	forged := core.WAFEventKey{ID: keyA.ID, Secret: keyB.Secret}
	for name, c := range map[string]struct {
		host, header, body, want string
		code                     int
	}{
		"none":                     {hostA.host, "", body, "bad_signature", 401},
		"no key id":                {hostA.host, signing.HeaderValue([]byte(keyA.Secret), now, []byte(body)), body, "bad_signature", 401},
		"another secret":           {hostA.host, signed(forged, now, body), body, "bad_signature", 401},
		"changed body":             {hostA.host, good, strings.Replace(body, attacker, "198.51.100.1", 1), "bad_signature", 401},
		"another environment":      {hostB.host, good, body, "bad_signature", 401},
		"key of another":           {hostA.host, signed(keyB, now, body), body, "bad_signature", 401},
		"late":                     {hostA.host, signed(keyA, now.Add(-6*time.Minute), body), body, "stale_signature", 401},
		"from the future":          {hostA.host, signed(keyA, now.Add(6*time.Minute), body), body, "stale_signature", 401},
		"environment without keys": {plain.host, good, body, "", 404},
		"not a time":               {hostA.host, strings.Replace(good, "t=", "t=x", 1), body, "bad_signature", 401},
	} {
		if w := f.post(c.host, c.header, c.body); w.Code != c.code || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if r := f.srv.DetectionReport(); r != nil {
		t.Fatalf("a refused event counted: %+v", r)
	}
	if n := f.srv.detect.tracked(); n != 0 {
		t.Fatalf("%d clients recorded", n)
	}
	r := httptest.NewRequest(http.MethodGet, "http://"+hostA.host+core.WAFEventsPath, nil)
	w := httptest.NewRecorder()
	if f.srv.ServeHTTP(w, r); w.Code != 405 {
		t.Errorf("GET: %d", w.Code)
	}
}

func TestAppEventForm(t *testing.T) {
	f := newDetFixture(t, Config{}, withKeys(detHost{rateHost: hostA, project: "prj_a", policy: enforce}, keyA))
	ok, _ := json.Marshal(f.event("e1", nil))
	many := make([]core.WAFAppEvent, core.WAFMaxEventsPerRequest+1)
	for i := range many {
		many[i] = f.event(fmt.Sprint(i), nil)
	}
	over, _ := json.Marshal(many)
	with := func(old, new string) string { return strings.Replace(string(ok), old, new, 1) }
	for name, c := range map[string]struct {
		body, want string
		code       int
	}{
		"account data":  {with(`"id"`, `"email":"a@example.com","id"`), "email", 400},
		"other project": {with(`"id"`, `"project_id":"prj_b","id"`), "project_id", 400},
		"type":          {with("signup_abuse", "other"), "type", 400},
		"severity":      {with(`"high"`, `"fatal"`), "severity", 400},
		"address":       {with(attacker, "nobody"), "client_ip", 400},
		"count":         {with(`"severity"`, `"count":101,"severity"`), "count", 400},
		"id":            {with(`"e1"`, `"a b"`), "id", 400},
		"two values":    {string(ok) + "{}", "one JSON value", 400},
		"none":          {"[]", "1-50", 400},
		"not json":      {"hello", "", 400},
		"too many":      {string(over), "1-50", 400},
		"too large":     {`["` + strings.Repeat("x", core.WAFMaxEventBody) + `"]`, "too_large", 413},
	} {
		w := f.post(hostA.host, signed(keyA, f.clk.Now(), c.body), c.body)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if f.srv.DetectionReport() != nil {
		t.Error("a malformed event counted")
	}
}

func TestAppEventReplay(t *testing.T) {
	f := newDetFixture(t, Config{StateFile: t.TempDir() + "/edge.json"}, withKeys(detHost{rateHost: hostA, project: "prj_a", policy: enforce}, keyA))
	raw, _ := json.Marshal(f.event("e1", nil))
	body, header := string(raw), signed(keyA, f.clk.Now(), string(raw))
	counted := func() uint64 { return f.srv.detect.events.results[appEventCounted].Load() }
	for range 5 {
		f.wantCode(f.post(hostA.host, header, body), 202, `"accepted":1`)
		f.clk.Advance(time.Minute)
	}
	f.srv.detect.sweep()
	f.wantCode(f.post(hostA.host, header, body), 202, "accepted") // the last second it is valid
	f.clk.Advance(time.Second)
	f.srv.detect.sweep()
	f.wantCode(f.post(hostA.host, header, body), 401, "stale_signature")
	// Signed again by the application, the same old event still does not count twice.
	f.wantCode(f.post(hostA.host, signed(keyA, f.clk.Now(), body), body), 202, `"ignored":1`)
	if counted() != 1 {
		t.Fatalf("counted %d times", counted())
	}

	// A restarted agent has forgotten the IDs, so it refuses what was signed before it started.
	raw, _ = json.Marshal(f.event("e2", nil))
	body, header = string(raw), signed(keyA, f.clk.Now(), string(raw))
	f.wantCode(f.post(hostA.host, header, body), 202, "accepted")
	f.clk.Advance(2 * time.Second)
	f.srv = New(Config{Now: f.clk.Now, Transport: handlerTransport{apiApp}})
	f.apply(withKeys(detHost{rateHost: hostA, project: "prj_a", policy: enforce}, keyA))
	f.wantCode(f.post(hostA.host, header, body), 401, "stale_signature")
	if counted() != 0 {
		t.Fatal("a replay counted after a restart")
	}
}

// However low the settings are, an application's word alone never bans, nor with a probe or two
// next to it; with enough that the edge saw itself it does.
func TestAppEventsAloneNeverBan(t *testing.T) {
	low := func(p *core.WAFDetectionPolicy) {
		enforce(p)
		p.ObserveScore, p.LimitScore, p.BanScore, p.MinSignals = 1, 2, 3, 1
	}
	for name, policy := range map[string]func(*core.WAFDetectionPolicy){"defaults": enforce, "lowest": low} {
		f := newDetFixture(t, Config{}, withKeys(detHost{rateHost: hostA, project: "prj_a", policy: policy}, keyA))
		for i := range 40 {
			f.wantCode(f.tell(hostA.host, keyA, f.event(fmt.Sprint("e", i), func(e *core.WAFAppEvent) { e.Count = 100; e.Type = core.WAFAppEventTypes()[i%6] })), 202, "accepted")
			f.clk.Advance(time.Second)
		}
		if banned(f, hostA.host, attacker) {
			t.Fatalf("%s: banned on the application's word alone", name)
		}
		for range 3 {
			f.send(call{host: hostA.host, client: attacker, path: "/.env"})
		}
		if banned(f, hostA.host, attacker) {
			t.Fatalf("%s: banned for three probes", name)
		}
		f.send(call{host: hostA.host, client: attacker, path: "/.env"})
		if !banned(f, hostA.host, attacker) {
			t.Fatalf("%s: not banned although the edge saw a scan too", name)
		}
	}
}

func TestAppEventsThatCountForNothing(t *testing.T) {
	policy := func(p *core.WAFDetectionPolicy) {
		enforce(p)
		p.AllowIPs, p.AppEventsOff = []string{"198.51.100.0/24"}, []string{"login_failure"}
	}
	f := newDetFixture(t, Config{}, withKeys(detHost{rateHost: hostA, project: "prj_a", policy: policy}, keyA))
	f.clk.Advance(20 * time.Minute)
	for name, mod := range map[string]func(*core.WAFAppEvent){
		"allowed":    func(e *core.WAFAppEvent) { e.ClientIP = "198.51.100.7" },
		"private":    func(e *core.WAFAppEvent) { e.ClientIP = "10.0.0.8" },
		"cloudflare": func(e *core.WAFAppEvent) { e.ClientIP = "173.245.48.9" },
		"type off":   func(e *core.WAFAppEvent) { e.Type = "login_failure" },
		"old":        func(e *core.WAFAppEvent) { e.At = e.At.Add(-time.Hour) },
	} {
		if w := f.tell(hostA.host, keyA, f.event(strings.ReplaceAll(name, " ", "_"), mod)); w.Code != 202 || !strings.Contains(w.Body.String(), `"accepted":0,"ignored":1`) {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if f.srv.DetectionReport() != nil || f.srv.detect.tracked() != 0 {
		t.Error("an ignored event left something behind")
	}
}

// Observing never touches the client, and the endpoint is there behind a preview's sign-in.
func TestAppEventsObserveAndBehindTheGate(t *testing.T) {
	h := withKeys(detHost{rateHost: hostA, project: "prj_a", mod: func(h *agentpb.EdgeHost) { h.Protected = true }}, keyA)
	f := newDetFixture(t, Config{}, h)
	for i := range 20 {
		f.wantCode(f.tell(hostA.host, keyA, f.event(fmt.Sprint(i), nil)), 202, "accepted")
	}
	d, _ := appSignal(f.reports())
	if d == nil || !d.Shadow || d.Level != core.WAFLevelLimit || f.srv.detect.limited.Load() != 0 {
		t.Fatalf("%+v", d)
	}
}

func TestAppEventLimits(t *testing.T) {
	f := newDetFixture(t, Config{}, withKeys(detHost{rateHost: hostA, project: "prj_a"}, keyA, keyA2))
	n := 0
	batch := func(size int) []core.WAFAppEvent {
		evs := make([]core.WAFAppEvent, size)
		for i := range evs {
			n++
			evs[i] = f.event(fmt.Sprint("e", n), nil)
		}
		return evs
	}
	f.wantCode(f.tell(hostA.host, keyA, batch(50)...), 202, "accepted")
	f.wantCode(f.tell(hostA.host, keyA, batch(50)...), 202, "accepted")
	w := f.tell(hostA.host, keyA, batch(1)...)
	f.wantCode(w, 429, "rate_limited")
	if w.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
	f.wantCode(f.tell(hostA.host, keyA2, batch(1)...), 202, "accepted") // its own allowance
	f.clk.Advance(time.Second)
	f.wantCode(f.tell(hostA.host, keyA, batch(20)...), 202, "accepted")
	f.wantCode(f.tell(hostA.host, keyA, batch(1)...), 429, "rate_limited")

	// With no room to remember IDs, events are refused rather than left open to replay.
	env := f.srv.detect.events.envs[hostA.org+"/"+hostA.env]
	for i := uint64(0); len(env.seen) < core.WAFEventIDsPerEnv; i++ {
		env.seen[i] = f.clk.Now().Add(3 * time.Minute).Unix()
	}
	f.clk.Advance(time.Minute)
	f.wantCode(f.tell(hostA.host, keyA, batch(1)...), 429, "rate_limited")
	f.clk.Advance(3 * time.Minute)
	f.wantCode(f.tell(hostA.host, keyA, batch(1)...), 202, "accepted")
	f.clk.Advance(time.Hour)
	f.srv.detect.sweep()
	if len(f.srv.detect.events.envs) != 0 {
		t.Error("idle environments are kept")
	}
}

func TestAppEventsFromAnotherNode(t *testing.T) {
	host := withKeys(detHost{rateHost: hostA, project: "prj_a", policy: enforce}, keyA)
	one, two := newDetFixture(t, Config{}, host), newDetFixture(t, Config{}, host, detHost{rateHost: hostB, project: "prj_b", policy: enforce})
	two.clk = one.clk
	two.srv = New(Config{Now: one.clk.Now, Transport: handlerTransport{apiApp}})
	two.apply(host, detHost{rateHost: hostB, project: "prj_b", policy: enforce})
	raw, _ := json.Marshal([]core.WAFAppEvent{one.event("e1", nil)})
	body, header := string(raw), signed(keyA, one.clk.Now(), string(raw))
	one.wantCode(one.post(hostA.host, header, body), 202, "accepted")
	r := one.srv.DetectionReport()
	if r == nil || len(r.Events) != 1 || r.Events[0].EnvironmentID != hostA.env {
		t.Fatalf("%+v", r)
	}
	one.srv.ReturnDetectionReport(r) // could not be sent
	if r = one.srv.DetectionReport(); len(r.Events) != 1 {
		t.Fatalf("lost: %+v", r)
	}
	if again := one.srv.DetectionReport(); again != nil && len(again.Events) != 0 {
		t.Fatal("sent twice")
	}
	counted := func() uint64 { return two.srv.detect.events.results[appEventCounted].Load() }
	pass, _ := json.Marshal(r.Events)
	for range 2 {
		if err := two.srv.ApplyAppEvents(pass); err != nil {
			t.Fatal(err)
		}
	}
	two.wantCode(two.post(hostA.host, header, body), 202, "accepted") // replayed to the other node
	if counted() != 1 {
		t.Fatalf("counted %d times", counted())
	}
	if r := two.srv.DetectionReport(); r != nil && len(r.Events) != 0 {
		t.Fatal("an event goes round in circles")
	}
	// An event naming a host that is another organization's does nothing there.
	bad := r.Events[0]
	bad.Host, bad.Event.ID = hostB.host, "e2"
	pass, _ = json.Marshal([]core.WAFAppEventReport{bad})
	if err := two.srv.ApplyAppEvents(pass); err != nil || counted() != 1 {
		t.Fatalf("%v, counted %d", err, counted())
	}
}
