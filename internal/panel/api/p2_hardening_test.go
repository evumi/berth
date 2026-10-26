package api

import (
	"context"
	"errors"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// publicDNS resolves every backup endpoint to a public documentation address, except names
// starting with "internal", which resolve to 10.0.0.5.
func publicDNS(_ context.Context, host string) ([]netip.Addr, error) {
	if strings.HasPrefix(host, "internal") {
		return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
	}
	if host == "" {
		return nil, errors.New("no host")
	}
	return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
}

func countServices(t *testing.T, h *harness, orgID string) int {
	t.Helper()
	ctx := context.Background()
	os := h.db.Org(orgID)
	ps, err := os.Projects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, p := range ps {
		ss, _ := os.Services(ctx, p.ID)
		n += len(ss)
	}
	return n
}

// TestConcurrentCreatesRespectQuota: N parallel creates (plain services and databases) at
// limit-1 leave exactly one new service.
func TestConcurrentCreatesRespectQuota(t *testing.T) {
	h, w, _ := p2Harness(t)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	for _, kind := range []string{"image", "database"} {
		t.Run(kind, func(t *testing.T) {
			have := countServices(t, h, w.orgA)
			if err := h.db.Org(w.orgA).UpdateQuotas(context.Background(), &core.Org{Name: "Acme Inc", MaxServices: have + 1}); err != nil {
				t.Fatal(err)
			}
			const n = 12
			var wg sync.WaitGroup
			var mu sync.Mutex
			codes := map[int]int{}
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					body := map[string]any{"name": kind + "-race-" + string(rune('a'+i)), "source": map[string]any{"type": "image", "image": "nginx:1.27"}}
					if kind == "database" {
						body["source"] = map[string]any{"type": "database", "database_kind": "redis"}
					}
					r := c.do("POST", base, body)
					mu.Lock()
					codes[r.status]++
					mu.Unlock()
				}(i)
			}
			wg.Wait()
			if codes[201] != 1 || codes[429] != n-1 {
				t.Fatalf("statuses %v", codes)
			}
			if got := countServices(t, h, w.orgA); got != have+1 {
				t.Fatalf("services %d, want %d", got, have+1)
			}
		})
	}
}

// TestAuditCursorKeepsTies: entries sharing a timestamp all show up exactly once when paging
// with `next`; the old RFC 3339 `before` still works; a malformed cursor is refused.
func TestAuditCursorKeepsTies(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	ctx := context.Background()
	at := time.Now().Add(time.Hour).UTC() // newest
	want := map[string]bool{}
	for i := 0; i < 7; i++ {
		e := &core.AuditEntry{Action: "tie.test", Target: "x", At: at}
		if err := h.db.Org(w.orgA).Audit(ctx, e); err != nil {
			t.Fatal(err)
		}
		want[e.ID] = true
	}
	seen := map[string]int{}
	before := ""
	for page := 0; page < 20; page++ {
		var l list[core.AuditEntry]
		path := "/orgs/" + w.orgA + "/audit?limit=3"
		if before != "" {
			path += "&before=" + url.QueryEscape(before)
		}
		c.must(200, "GET", path, nil, &l)
		for _, e := range l.Items {
			seen[e.ID]++
		}
		if l.Next == "" {
			break
		}
		if _, err := time.Parse(time.RFC3339Nano, l.Next); err == nil {
			t.Fatalf("next is a bare time: %s", l.Next)
		}
		before = l.Next
	}
	for id := range want {
		if seen[id] != 1 {
			t.Fatalf("entry %s seen %d times (%v)", id, seen[id], seen)
		}
	}
	var l list[core.AuditEntry]
	c.must(200, "GET", "/orgs/"+w.orgA+"/audit?before="+url.QueryEscape(at.Format(time.RFC3339Nano)), nil, &l)
	for _, e := range l.Items {
		if want[e.ID] {
			t.Fatal("time cursor returned an entry at the cursor time")
		}
	}
	for _, bad := range []string{"a1.!!!", "a1." + "eHl6", "yesterday"} {
		if r := c.do("GET", "/orgs/"+w.orgA+"/audit?before="+url.QueryEscape(bad), nil); r.status != 422 {
			t.Fatalf("%q: %d", bad, r.status)
		}
	}
}

func TestBackupTargetInternalEndpointRefused(t *testing.T) {
	_, w, _ := p2Harness(t)
	c := w.owner
	tgt := map[string]any{"endpoint": "https://internal.example.com", "bucket": "acme-backups", "access_key": "AKIA", "secret_key": "s3-very-secret-key-1234"}
	r := c.do("PUT", "/orgs/"+w.orgA+"/backup-target", tgt)
	var e errorBody
	r.json(t, &e)
	if r.status != 422 || e.Error.Code != "storage_unreachable" || e.Error.Message != "backup storage is not reachable" || e.Error.Field != "endpoint" ||
		strings.Contains(string(r.body), "10.0.0.5") {
		t.Fatalf("internal endpoint: %d %s", r.status, r.body)
	}
	for _, ep := range []string{"https://127.0.0.1:9000", "https://169.254.169.254", "https://[fd00::1]"} {
		tgt["endpoint"] = ep
		if r := c.do("PUT", "/orgs/"+w.orgA+"/backup-target", tgt); r.status != 422 || r.errCode() != "storage_unreachable" {
			t.Fatalf("%s: %d %s", ep, r.status, r.body)
		}
	}
}

// TestDatabaseBackupHourMidnight: backup_hour 0 is midnight, out-of-range hours are refused.
func TestDatabaseBackupHourMidnight(t *testing.T) {
	_, w, _ := p2Harness(t)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	var v databaseView
	c.must(201, "POST", base, map[string]any{"name": "midnight", "source": map[string]any{"type": "database", "database_kind": "redis"}, "backup_hour": 0}, &v)
	if v.BackupHour != 0 {
		t.Fatalf("backup_hour %d", v.BackupHour)
	}
	for _, h := range []int{24, -2} {
		if r := c.do("POST", base, map[string]any{"name": "late", "source": map[string]any{"type": "database", "database_kind": "redis"}, "backup_hour": h}); r.status != 422 {
			t.Fatalf("backup_hour %d: %d", h, r.status)
		}
		if r := c.do("PUT", "/orgs/"+w.orgA+"/services/"+v.ID+"/backup-schedule", map[string]any{"hour": h}); r.status != 422 {
			t.Fatalf("schedule %d: %d", h, r.status)
		}
	}
	var sc map[string]any
	c.must(200, "PUT", "/orgs/"+w.orgA+"/services/"+v.ID+"/backup-schedule", map[string]any{"hour": 0}, &sc)
	if sc["hour"] != float64(0) {
		t.Fatalf("schedule %v", sc)
	}
}
