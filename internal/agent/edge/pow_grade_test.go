package edge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const gradeIP = "203.0.113.10" // powDo's

// gradeServer has detection on the host. set puts a client at a level as if it had been scored.
func gradeServer(t *testing.T, now *time.Time, am core.AttackModeProfile, mode string) (srv *Server, set func(ip string, level int)) {
	t.Helper()
	srv = New(Config{
		Now: func() time.Time { return *now },
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			status := http.StatusOK
			if strings.HasPrefix(r.URL.Path, "/.") {
				status = http.StatusNotFound
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"text/html"}}, Body: io.NopCloser(strings.NewReader("app")), Request: r}, nil
		}),
	})
	p := core.DefaultWAFDetection()
	p.Mode = mode
	det, _ := json.Marshal(core.WAFDetectionProfile{WAFDetectionPolicy: p, ProjectID: "prj_1"})
	raw, _ := json.Marshal(am)
	if err := srv.Apply(&agentpb.ApplyEdge{Version: "1", PowKey: bytes.Repeat([]byte{0x44}, 32), Hosts: []*agentpb.EdgeHost{{
		Host: powTestHost, OrgId: "org_1", EnvId: "env_1", ServiceId: "svc_1", AttackModeJson: raw, WafDetectionJson: det,
		Backends: []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9999", Weight: 1}}}}}); err != nil {
		t.Fatal(err)
	}
	h := srv.tab.Load().hosts[powTestHost].detect
	if h == nil {
		t.Fatal("no detection on the host")
	}
	return srv, func(ip string, level int) {
		k := detKey{h.scope, core.WAFBanPrefix(netip.MustParseAddr(ip)).Addr()}
		rec := &detRecord{seen: minuteOf(*now), signal: minuteOf(*now), level: int8(min(level, 2))}
		switch level {
		case 2:
			rec.limitUntil = now.Add(detLimitHold)
		case 3:
			rec.level, rec.quietUntil = 0, now.Add(time.Hour)
		}
		sh := srv.detect.shard(k)
		sh.mu.Lock()
		if sh.records[k] == nil {
			sh.n.Add(1)
			h.scope.records.Add(1)
		}
		sh.records[k] = rec
		sh.mu.Unlock()
	}
}

func graded(adaptive string) core.AttackModeProfile {
	return core.AttackModeProfile{Difficulty: 16, TTLSeconds: 1800, Adaptive: adaptive, V2: true}
}

func checkCountsOf(srv *Server) map[string]uint64 {
	out := map[string]uint64{}
	for _, d := range srv.DrainCheckDeltas() {
		for k, n := range d.GetCounts() {
			out[k] += n
		}
	}
	return out
}

func clearanceFor(t *testing.T, srv *Server, now time.Time, diff int, ip string) []*http.Cookie {
	t.Helper()
	rec := httptest.NewRecorder()
	keys := srv.powKeysOf(srv.tab.Load())
	setPoWClearance(rec, keys, now, now, 30*time.Minute, diff, powBinds(powTestHost, ip, powTestUA, true)[0], true, true)
	return rec.Result().Cookies()
}

func TestGradedCheckByStanding(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	const free = 0
	for _, tc := range []struct {
		adaptive, mode string
		level          int
		page, api      int // the difficulty asked for; -1 for a request that is refused
		pageKind       string
	}{
		{"on", "observe", 0, free, free, ""},
		{"on", "observe", 1, 14, free, core.CheckLight},
		{"on", "observe", 2, 16, -1, core.CheckFull},
		{"on", "observe", 3, 18, -1, core.CheckFull},
		{"on", "enforce", 1, 14, free, core.CheckLight},
		{"on", "enforce", 2, 16, -1, core.CheckFull},
		{"on", "enforce", 3, free, free, ""}, // the ban is not there any more: lifted
		{"observe", "observe", 1, free, free, core.CheckWouldLight},
		{"observe", "observe", 2, free, free, core.CheckWouldFull},
		{"observe", "observe", 3, free, free, core.CheckWouldFull},
	} {
		name := fmt.Sprintf("%s/%s/%d", tc.adaptive, tc.mode, tc.level)
		srv, set := gradeServer(t, &now, graded(tc.adaptive), tc.mode)
		if tc.level > 0 {
			set(gradeIP, tc.level)
		}
		page := powDo(srv, http.MethodGet, "/", "", nil)
		if tc.page == free && page.Code != http.StatusOK || tc.page != free && !strings.Contains(page.Body.String(), fmt.Sprintf("var DIFF=%d;", tc.page)) {
			t.Errorf("%s: page %d, want difficulty %d", name, page.Code, tc.page)
		}
		got := checkCountsOf(srv)
		if want := uint64(len(tc.adaptive) / len("observe")); got[core.CheckObserved] != want {
			t.Errorf("%s: %d observed, want %d", name, got[core.CheckObserved], want)
		}
		delete(got, core.CheckObserved)
		if got[core.CheckPages] != 1 || tc.pageKind != "" && got[tc.pageKind] != 1 || tc.pageKind == "" && len(got) != 1 {
			t.Errorf("%s: counted %v", name, got)
		}
		api := powDo(srv, http.MethodPost, "/api", "", nil, "Accept", "application/json")
		if (api.Code == http.StatusTooManyRequests) != (tc.api == -1) {
			t.Errorf("%s: api %d", name, api.Code)
		}
		want := ""
		if tc.level >= 2 && tc.adaptive == "observe" {
			want = core.CheckWouldRefuse
		} else if tc.api == -1 {
			want = core.CheckRefused
		}
		if got := checkCountsOf(srv); want != "" && got[want] != 1 || want == "" && len(got) != 0 {
			t.Errorf("%s: the api request counted %v", name, got)
		}
	}
}

func TestGradedClearanceIsGoodForItsDifficulty(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	srv, set := gradeServer(t, &now, graded("on"), "observe")
	set(gradeIP, 1)
	page := powDo(srv, http.MethodGet, "/", "", nil)
	m := powChallengeRE.FindStringSubmatch(page.Body.String())
	if len(m) != 2 {
		t.Fatalf("no page: %d", page.Code)
	}
	body, _ := json.Marshal(map[string]any{"challenge": m[1], "nonce": solveChallengeForTest(m[1], 14)})
	ok := powDo(srv, http.MethodPost, powVerifyPath, string(body), nil)
	if ok.Code != http.StatusOK {
		t.Fatalf("a light answer was refused: %s", ok.Body)
	}
	light := ok.Result().Cookies()
	if c := powDo(srv, http.MethodGet, "/", "", light).Code; c != http.StatusOK {
		t.Errorf("light clearance, watched client: %d", c)
	}
	set(gradeIP, 2)
	if c := powDo(srv, http.MethodGet, "/", "", light).Code; c != http.StatusTooManyRequests {
		t.Errorf("light clearance, limited client: %d", c)
	}
	if c := powDo(srv, http.MethodPost, "/api", "", light, "Accept", "application/json").Code; c != http.StatusTooManyRequests {
		t.Errorf("light clearance, limited client's request: %d", c)
	}
	full := clearanceFor(t, srv, now, 16, gradeIP)
	if c := powDo(srv, http.MethodPost, "/api", "", full, "Accept", "application/json").Code; c != http.StatusOK {
		t.Errorf("full clearance, limited client's request: %d", c)
	}
	set(gradeIP, 3)
	if c := powDo(srv, http.MethodGet, "/", "", full).Code; c != http.StatusTooManyRequests {
		t.Errorf("full clearance, a client that would be banned: %d", c)
	}
	if got := checkCountsOf(srv); got[core.CheckPassedLight] != 1 || got[core.CheckFailed] != 0 {
		t.Errorf("counted %v", got)
	}
}

func TestPassingDoesNotLiftTheLimit(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	srv, set := gradeServer(t, &now, graded("on"), "enforce")
	set(gradeIP, 2)
	full := clearanceFor(t, srv, now, 16, gradeIP)
	limited := 0
	for range core.DefaultWAFDetection().LimitRPM + 5 {
		if powDo(srv, http.MethodGet, "/", "", full).Code == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited != 5 {
		t.Errorf("%d requests over the limit were refused, want 5", limited)
	}
}

// What observe only counts must not ask a visitor again who has passed the check of "always".
func TestObserveNeverAsks(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	p := graded("observe")
	p.AutoTriggerRPS = core.AttackModeMinAutoTriggerRPS
	srv, set := gradeServer(t, &now, p, "observe")
	for range core.AttackModeMinAutoTriggerRPS + 1 {
		powDo(srv, http.MethodGet, "/", "", nil)
	}
	set(gradeIP, 3)
	if c := powDo(srv, http.MethodGet, "/", "", clearanceFor(t, srv, now, 16, gradeIP)).Code; c != http.StatusOK {
		t.Errorf("status %d", c)
	}
}

func TestPoWBindsToTheIPv6Network(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	p := graded("")
	p.Enabled = true
	srv, _ := gradeServer(t, &now, p, "observe")
	keys := srv.powKeysOf(srv.tab.Load())
	token := func(ip string, v2 bool) string {
		rec := httptest.NewRecorder()
		setPoWClearance(rec, keys, now, now, time.Hour, 16, powBinds(powTestHost, ip, powTestUA, v2)[0], v2, true)
		return rec.Result().Cookies()[0].Value
	}
	for _, tc := range []struct {
		name, from, to string
		v2, ok         bool
	}{
		{"same /64", "2001:db8:1:2::1", "2001:db8:1:2:aaaa::9", true, true},
		{"other /64", "2001:db8:1:2::1", "2001:db8:1:3::1", true, false},
		{"old token, same address", "2001:db8:1:2::1", "2001:db8:1:2::1", false, true},
		{"old token, other address", "2001:db8:1:2::1", "2001:db8:1:2::2", false, false},
		{"IPv4", "203.0.113.1", "203.0.113.2", true, false},
		{"mapped IPv4", "203.0.113.1", "::ffff:203.0.113.1", true, true},
	} {
		// Nodes with and without v2 take each other's.
		for _, reader := range []bool{true, false} {
			if _, ok := powReadClearance(token(tc.from, tc.v2), keys, now, powBinds(powTestHost, tc.to, powTestUA, reader)); ok != tc.ok {
				t.Errorf("%s (reader v2 %v): %v", tc.name, reader, ok)
			}
		}
	}
}

func TestPoWClearanceRenewal(t *testing.T) {
	start := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	now := start
	p := graded("")
	p.Enabled = true
	srv, _ := gradeServer(t, &now, p, "observe")
	cookies := clearanceFor(t, srv, start, 16, gradeIP)
	renewed := func(header ...string) *http.Cookie {
		rec := powDo(srv, http.MethodGet, "/", "", cookies, header...)
		if rec.Code != http.StatusOK {
			t.Fatalf("at %s: %d", now.Sub(start), rec.Code)
		}
		for _, c := range rec.Result().Cookies() {
			if strings.HasSuffix(c.Name, powBase) {
				return c
			}
		}
		return nil
	}
	now = start.Add(10 * time.Minute)
	if renewed() != nil {
		t.Error("renewed in the first half")
	}
	now = start.Add(20 * time.Minute)
	if renewed("Accept", "image/png", "Sec-Fetch-Dest", "image") != nil {
		t.Error("renewed with a file")
	}
	if renewed("Accept", "application/json", "Sec-Fetch-Dest", "empty") == nil {
		t.Error("not renewed with a script's request")
	}
	last := time.Time{}
	for c := renewed(); c != nil; c = renewed() {
		cookies = []*http.Cookie{{Name: c.Name, Value: c.Value}}
		last = now.Add(time.Duration(c.MaxAge) * time.Second)
		now = now.Add(16 * time.Minute)
		if now.Sub(start) > 25*time.Hour {
			t.Fatal("renewed for longer than a day")
		}
	}
	if !last.Equal(start.Add(powClearanceMax)) {
		t.Errorf("the last one ends after %s, want a day", last.Sub(start))
	}
}

// A renewed cookie goes to its visitor only: the edge's cache must not keep it with the page.
func TestRenewedClearanceStaysOutOfTheCache(t *testing.T) {
	app := publicApp("public, max-age=86400")
	app.set("Content-Type", "text/html")
	f := cacheFixture(t, app, func(h *agentpb.EdgeHost) {
		h.AttackModeJson = []byte(`{"enabled":true,"difficulty":14,"ttl_seconds":1800,"v2":true}`)
	})
	keys := f.edge.powKeysOf(f.edge.tab.Load())
	cookieAt := func(passed time.Time) map[string]string {
		rec := httptest.NewRecorder()
		setPoWClearance(rec, keys, passed, passed, 30*time.Minute, 14, powBindingHash(host, "127.0.0.1", "x"), true, false)
		c := rec.Result().Cookies()[0]
		return map[string]string{"Accept": "text/html", "User-Agent": "x", "Cookie": c.Name + "=" + c.Value}
	}
	first, _ := f.get("/", cookieAt(f.clock().Add(-20*time.Minute)))
	if first.Header.Get(CacheHeader) != cacheBypass || len(first.Cookies()) != 1 {
		t.Fatalf("first: %d %s, cookies %v", first.StatusCode, first.Header.Get(CacheHeader), first.Cookies())
	}
	for _, want := range []string{cacheMiss, cacheHit} {
		r, _ := f.get("/", cookieAt(f.clock()))
		if r.Header.Get(CacheHeader) != want || len(r.Cookies()) != 0 {
			t.Errorf("want %s: %d %s, cookies %v", want, r.StatusCode, r.Header.Get(CacheHeader), r.Cookies())
		}
	}
	// Renewing works on what comes out of the cache, too.
	r, _ := f.get("/", cookieAt(f.clock().Add(-20*time.Minute)))
	if r.Header.Get(CacheHeader) != cacheHit || len(r.Cookies()) != 1 {
		t.Errorf("renewal on a hit: %s, cookies %v", r.Header.Get(CacheHeader), r.Cookies())
	}
}

func TestPoWPagesPerMinute(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	srv, set := gradeServer(t, &now, graded("on"), "observe")
	set(gradeIP, 1)
	pages := 0
	for range powPagesPerMinute + 5 {
		if powChallengeRE.MatchString(powDo(srv, http.MethodGet, "/", "", nil).Body.String()) {
			pages++
		}
	}
	if pages != powPagesPerMinute {
		t.Errorf("%d pages in a minute", pages)
	}
	now = now.Add(time.Minute)
	if !powChallengeRE.MatchString(powDo(srv, http.MethodGet, "/", "", nil).Body.String()) {
		t.Error("no page in the next minute")
	}
}

// One missing page makes a record, but no suspect: everybody behind that address still gets the page.
func TestPoWPagesAreNotLimitedWithoutAStanding(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	p := graded("")
	p.Enabled = true
	srv, _ := gradeServer(t, &now, p, "observe")
	full := clearanceFor(t, srv, now, 16, gradeIP)
	if c := powDo(srv, http.MethodGet, "/.missing", "", full).Code; c != http.StatusNotFound {
		t.Fatalf("missing page: %d", c)
	}
	h := srv.tab.Load().hosts[powTestHost].detect
	if h.scope.records.Load() != 1 {
		t.Fatal("no record to test with")
	}
	for i := range powPagesPerMinute + 5 {
		if !powChallengeRE.MatchString(powDo(srv, http.MethodGet, "/", "", nil).Body.String()) {
			t.Fatalf("visitor %d got no page", i+1)
		}
	}
}

// With detection off nobody could have been asked: such page views are no evidence for "on".
func TestObservedNeedsDetection(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	srv, _ := gradeServer(t, &now, graded("observe"), "observe")
	h := srv.tab.Load().hosts[powTestHost]
	for _, want := range []uint64{1, 0} {
		powDo(srv, http.MethodGet, "/", "", nil)
		if got := checkCountsOf(srv); got[core.CheckPages] != 1 || got[core.CheckObserved] != want {
			t.Errorf("want %d observed, counted %v", want, got)
		}
		h.detect = nil // what "off" decodes to
	}
}

func TestPoWLetsPreflightsThrough(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	p := graded("")
	p.Enabled = true
	srv, _ := gradeServer(t, &now, p, "observe")
	if c := powDo(srv, http.MethodOptions, "/api", "", nil, "Access-Control-Request-Method", "POST").Code; c != http.StatusOK {
		t.Errorf("preflight: %d", c)
	}
	if c := powDo(srv, http.MethodOptions, "/api", "", nil).Code; c != http.StatusTooManyRequests {
		t.Errorf("other OPTIONS: %d", c)
	}
}

func TestAdaptiveNeedsEveryNode(t *testing.T) {
	for raw, want := range map[string]string{
		`{"adaptive":"on"}`:                               "none",
		`{"adaptive":"on","v2":true}`:                     "on",
		`{"adaptive":"later","v2":true}`:                  "none",
		`{"adaptive":"later","v2":true,"enabled":true}`:   "",
		`{"adaptive":"observe","v2":true,"enabled":true}`: "observe",
	} {
		p, err := decodeAttackMode([]byte(raw))
		if err != nil || (p == nil) != (want == "none") || p != nil && p.Adaptive != want {
			t.Errorf("%s: %+v %v", raw, p, err)
		}
	}
}

func TestCheckDeltas(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 59, 0, 0, time.UTC)
	srv, _ := gradeServer(t, &now, graded("on"), "observe")
	powDo(srv, http.MethodGet, "/", "", nil)
	lost := srv.DrainCheckDeltas()
	if len(lost) != 1 || lost[0].GetOrgId() != "org_1" || lost[0].GetEnvironmentId() != "env_1" || lost[0].GetCounts()[core.CheckPages] != 1 {
		t.Fatalf("deltas = %v", lost)
	}
	srv.RequeueCheckDeltas(lost)
	now = now.Add(2 * time.Minute) // the next hour
	powDo(srv, http.MethodGet, "/", "", nil)
	srv.RequeueCheckDeltas(srv.DrainCheckDeltas())
	got := map[int64]uint64{}
	for _, d := range srv.DrainCheckDeltas() {
		got[d.GetHourUnix()] += d.GetCounts()[core.CheckPages]
	}
	h := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC).Unix()
	if len(got) != 2 || got[h] != 1 || got[h+3600] != 1 {
		t.Errorf("by hour: %v", got)
	}
	if len(core.CheckKinds()) != checkKinds {
		t.Error("the kinds do not match their indexes")
	}
	powDo(srv, http.MethodGet, "/", "", nil)
	if err := srv.Apply(&agentpb.ApplyEdge{Version: "2"}); err != nil {
		t.Fatal(err)
	}
	if got := checkCountsOf(srv); got[core.CheckPages] != 1 {
		t.Errorf("counts of a host that is gone: %v", got)
	}
	if err := srv.Apply(&agentpb.ApplyEdge{Version: "3"}); err != nil {
		t.Fatal(err)
	}
	if n := len(srv.checks.envs); n != 0 {
		t.Errorf("%d environments are still held", n)
	}
}

// A scan from its first request on, scored by detection itself: the check gets harder with it, and
// turning the scanner's requests away does not keep detection from banning it.
func TestScanMeetsHarderChecks(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want string
	}{
		{"observe", "200 14 16 18"},
		{"enforce", "200 14 16 403"},
	} {
		now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
		srv, set := gradeServer(t, &now, graded("on"), tc.mode)
		var seen []string
		look := func() {
			page := powDo(srv, http.MethodGet, "/", "", nil)
			got := fmt.Sprint(page.Code)
			for _, d := range []int{14, 16, 18} {
				if strings.Contains(page.Body.String(), fmt.Sprintf("var DIFF=%d;", d)) {
					got = fmt.Sprint(d)
				}
			}
			if len(seen) == 0 || seen[len(seen)-1] != got {
				seen = append(seen, got)
			}
		}
		look()
		for i := range 60 {
			powDo(srv, http.MethodGet, fmt.Sprintf("/.env.%d", i), "", nil, "Accept", "*/*")
			now = now.Add(7 * time.Second)
			look()
		}
		if got := strings.Join(seen, " "); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.mode, got, tc.want)
		}
		if tc.mode == "observe" {
			set(gradeIP, 2)
			before := srv.detect.signals[detProbe].Load()
			for _, p := range []string{"/", "/wp-login.php", "/missing"} {
				powDo(srv, http.MethodGet, p, "", nil)
			}
			if n := srv.detect.signals[detProbe].Load() - before; n != 0 {
				t.Errorf("%d ordinary refused requests counted against the client", n)
			}
		}
		// Somebody else is not asked anything.
		r := httptest.NewRequest(http.MethodGet, "http://"+powTestHost+"/", nil)
		r.RemoteAddr = "198.51.100.77:1234"
		r.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: another visitor got %d", tc.mode, rec.Code)
		}
	}
}
