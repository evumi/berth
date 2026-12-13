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

// publicDNS resolves every backup endpoint to a public routable address, except names
// starting with "internal", which resolve to 10.0.0.5.
func publicDNS(_ context.Context, host string) ([]netip.Addr, error) {
	if strings.HasPrefix(host, "internal") {
		return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
	}
	if host == "" {
		return nil, errors.New("no host")
	}
	return []netip.Addr{netip.MustParseAddr("93.184.215.14")}, nil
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
			for i := range n {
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
	for range 7 {
		e := &core.AuditEntry{Action: "tie.test", Target: "x", At: at}
		if err := h.db.Org(w.orgA).Audit(ctx, e); err != nil {
			t.Fatal(err)
		}
		want[e.ID] = true
	}
	seen := map[string]int{}
	before := ""
	for range 20 {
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

func configureScheduleTarget(c *client, orgID string) {
	c.must(200, "PUT", "/orgs/"+orgID+"/backup-target", map[string]any{
		"endpoint": "https://s3.example.com", "bucket": "acme-backups", "access_key": "AKIA", "secret_key": "fake-backup-key",
	}, nil)
}

func TestBackupScheduleRequiresTarget(t *testing.T) {
	h, w, _ := p2Harness(t)
	c := w.owner
	org := "/orgs/" + w.orgA
	base := org + "/projects/" + w.project + "/services"
	source := map[string]any{"type": "database", "database_kind": "redis"}
	var other core.Org
	c.must(201, "POST", "/orgs", map[string]any{"name": "Other"}, &other)
	configureScheduleTarget(c, other.ID)
	reject := func(method, path string, body map[string]any, field string) {
		t.Helper()
		r := c.must(422, method, path, body, nil)
		if r.errCode() != "invalid" || r.errField() != field || !strings.Contains(string(r.body), "configure a backup target") {
			t.Fatalf("missing target for %s: %s", field, r.body)
		}
	}
	before := countServices(t, h, w.orgA)
	reject("POST", base, map[string]any{"name": "db", "source": source, "backup_hour": 0}, "backup_hour")
	reject("POST", base, map[string]any{"name": "db", "source": source, "backup_hour": -1,
		"backup_schedule": map[string]any{"frequency": "daily", "hour": 4}}, "backup_schedule.enabled")
	if countServices(t, h, w.orgA) != before {
		t.Fatal("rejected schedule left a database behind")
	}
	c.must(201, "POST", base, map[string]any{"name": "paused", "source": source, "backup_hour": -1}, nil)

	// The full form wins over the legacy hour. A disabled schedule can be saved
	// and previewed without storage, retaining the intended time and timezone.
	var db databaseView
	c.must(201, "POST", base, map[string]any{"name": "db", "source": source, "backup_hour": 6,
		"backup_schedule": map[string]any{"enabled": false, "frequency": "daily", "hour": 8, "timezone": "Asia/Shanghai"}}, &db)
	if db.BackupHour != -1 || db.BackupSchedule.Enabled || db.BackupSchedule.Hour != 8 || len(db.BackupSchedule.NextRuns) != 0 {
		t.Fatalf("disabled schedule: %+v", db.BackupSchedule)
	}
	c.must(200, "POST", org+"/backup-schedule/preview", map[string]any{"frequency": "daily", "hour": 8}, nil)
	svc := org + "/services/" + db.ID
	put := svc + "/backup-schedule"
	reject("PUT", put, map[string]any{"hour": 0}, "hour")
	reject("PUT", put, map[string]any{"frequency": "daily", "enabled": true}, "schedule.enabled")
	reject("PUT", put, map[string]any{"frequency": "hourly", "every_hours": 6}, "schedule.enabled")
	c.must(200, "PUT", put, map[string]any{"enabled": false, "frequency": "weekly", "weekdays": []int{1}, "hour": 7, "timezone": "Asia/Shanghai"}, nil)

	configureScheduleTarget(c, w.orgA)
	// A project engineer may schedule a backup without reading org credentials.
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	must(t, os.UpdateMember(ctx, w.member, core.RoleEng, core.ScopeSelectedProjects))
	must(t, os.PutProjectMembership(ctx, &core.ProjectMembership{ProjectID: w.project, UserID: w.member, Role: core.RoleEng}))
	eng := h.login("member@example.com", "member password")
	eng.must(403, "GET", org+"/backup-target", nil, nil)
	checkTarget := func(want bool) {
		t.Helper()
		var settings struct {
			Configured *bool `json:"target_configured"`
		}
		r := eng.must(200, "GET", svc+"/backup-settings", nil, &settings)
		if settings.Configured == nil || *settings.Configured != want || strings.Contains(string(r.body), "acme-backups") {
			t.Fatalf("project backup settings should expose only target availability (%t)", want)
		}
	}
	checkTarget(true)
	eng.must(200, "PUT", put, map[string]any{"hour": 9}, nil)
	c.must(204, "DELETE", org+"/backup-target", nil, nil)
	checkTarget(false)
	reject("PUT", put, map[string]any{"hour": 10}, "hour")
	var links databaseView
	c.must(200, "GET", svc+"/links", nil, &links)
	if !links.BackupSchedule.Enabled || links.BackupHour != 9 || links.BackupSchedule.Frequency != "weekly" || links.BackupSchedule.Timezone != "Asia/Shanghai" {
		t.Fatalf("existing schedule changed after target removal: %+v", links.BackupSchedule)
	}
	var paused backupScheduleResponse
	eng.must(200, "PUT", put, map[string]any{"hour": -1}, &paused)
	if paused.Hour != -1 || paused.Schedule.Enabled || paused.Schedule.Hour != 9 || paused.Schedule.Frequency != "weekly" {
		t.Fatalf("pause without target: %+v", paused)
	}
}

// TestDatabaseBackupHourMidnight: backup_hour 0 is midnight, out-of-range hours are refused.
func TestDatabaseBackupHourMidnight(t *testing.T) {
	_, w, _ := p2Harness(t)
	configureScheduleTarget(w.owner, w.orgA)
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

// TestBackupScheduleAPI: schedules beyond daily, legacy {hour} bodies, validation with field
// names, the preview, and the views that show the schedule.
func TestBackupScheduleAPI(t *testing.T) {
	_, w, _ := p2Harness(t)
	configureScheduleTarget(w.owner, w.orgA)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	var v databaseView
	c.must(201, "POST", base, map[string]any{"name": "weekly", "source": map[string]any{"type": "database", "database_kind": "redis"},
		"backup_schedule": map[string]any{"enabled": true, "frequency": "weekly", "weekdays": []int{1}, "hour": 3, "timezone": "Asia/Shanghai"}}, &v)
	if s := v.BackupSchedule; !s.Enabled || s.Frequency != "weekly" || s.Timezone != "Asia/Shanghai" || len(s.NextRuns) != 5 || s.NextRuns[0].Weekday() != time.Monday ||
		s.NextRuns[0].Hour() != 3 || v.BackupHour != 3 {
		t.Fatalf("created %+v (hour %d)", s, v.BackupHour)
	}
	r := c.do("POST", base, map[string]any{"name": "bad", "source": map[string]any{"type": "database", "database_kind": "redis"},
		"backup_schedule": map[string]any{"enabled": true, "frequency": "monthly", "month_day": 30}})
	if r.status != 422 || !strings.Contains(string(r.body), `"field":"backup_schedule.month_day"`) {
		t.Fatalf("bad create: %d %s", r.status, r.body)
	}
	put := "/orgs/" + w.orgA + "/services/" + v.ID + "/backup-schedule"
	var got backupScheduleResponse
	c.must(200, "PUT", put, map[string]any{"frequency": "monthly", "month_day": -1, "hour": 23, "minute": 30, "timezone": "UTC",
		"retention": map[string]any{"keep_for": 3, "unit": "months"}}, &got)
	if s := got.Schedule; !s.Enabled || s.MonthDay != -1 || s.Retention.KeepFor != 3 || got.Hour != 23 || len(s.NextRuns) != 5 {
		t.Fatalf("monthly %+v", got)
	}
	for _, n := range got.Schedule.NextRuns {
		if n.AddDate(0, 0, 1).Day() != 1 {
			t.Fatalf("not the last day: %v", n)
		}
	}
	for _, bad := range []struct {
		body  map[string]any
		field string
	}{
		{map[string]any{"frequency": "fortnightly"}, "schedule.frequency"},
		{map[string]any{"frequency": "hourly", "every_hours": 5}, "schedule.every_hours"},
		{map[string]any{"frequency": "weekly", "weekdays": []int{}}, "schedule.weekdays"},
		{map[string]any{"frequency": "daily", "hour": 24}, "schedule.hour"},
		{map[string]any{"frequency": "daily", "timezone": "Not/AZone"}, "schedule.timezone"},
		{map[string]any{"frequency": "cron", "cron": "*/5 * * * *"}, "schedule.cron"},
		{map[string]any{"frequency": "daily", "retention": map[string]any{"keep_last": 2, "keep_for": 2, "unit": "days"}}, "schedule.retention"},
	} {
		r := c.do("PUT", put, bad.body)
		if r.status != 422 || !strings.Contains(string(r.body), `"field":"`+bad.field+`"`) {
			t.Fatalf("%v: %d %s", bad.body, r.status, r.body)
		}
	}
	// Disabling keeps the settings; the links view shows both shapes.
	c.must(200, "PUT", put, map[string]any{"enabled": false, "frequency": "hourly", "every_hours": 6, "minute": 5}, &got)
	if got.Hour != -1 || got.Schedule.Enabled || len(got.Schedule.NextRuns) != 0 {
		t.Fatalf("disabled %+v", got)
	}
	var links databaseView
	c.must(200, "GET", "/orgs/"+w.orgA+"/services/"+v.ID+"/links", nil, &links)
	if links.BackupHour != -1 || links.BackupSchedule.Frequency != "hourly" || links.BackupSchedule.EveryHours != 6 || links.BackupSchedule.DefaultTimezone == "" {
		t.Fatalf("links %+v", links.BackupSchedule)
	}
	// The legacy {hour} body (the CLI's --hour) changes only the hour or pauses; zone,
	// frequency and retention survive.
	c.must(200, "PUT", put, map[string]any{"frequency": "weekly", "weekdays": []int{1}, "hour": 2, "minute": 15, "timezone": "Asia/Shanghai",
		"retention": map[string]any{"keep_for": 12, "unit": "months"}}, &got)
	keeps := func(label string, enabled bool, freq string, hour int) {
		t.Helper()
		s := got.Schedule
		if s.Enabled != enabled || s.Frequency != freq || s.Hour != hour || s.Timezone != "Asia/Shanghai" || s.Retention.KeepFor != 12 || s.Retention.Unit != "months" {
			t.Fatalf("%s: %+v", label, got)
		}
	}
	c.must(200, "PUT", put, map[string]any{"hour": -1}, &got)
	keeps("legacy pause", false, "weekly", 2)
	if got.Hour != -1 {
		t.Fatalf("legacy pause hour %d", got.Hour)
	}
	c.must(200, "PUT", put, map[string]any{"hour": 4}, &got)
	keeps("legacy hour", true, "weekly", 4)
	if got.Hour != 4 || got.Schedule.Minute != 15 || got.Schedule.Weekdays[0] != 1 {
		t.Fatalf("legacy hour %+v", got)
	}
	c.must(200, "PUT", put, map[string]any{"frequency": "hourly", "every_hours": 6, "timezone": "Asia/Shanghai",
		"retention": map[string]any{"keep_for": 12, "unit": "months"}}, &got)
	c.must(200, "PUT", put, map[string]any{"hour": 5}, &got)
	keeps("legacy hour on hourly", true, "daily", 5)
	// A service without a schedule row: daily at that UTC hour, as before.
	var plain databaseView
	c.must(201, "POST", base, map[string]any{"name": "plain", "source": map[string]any{"type": "database", "database_kind": "redis"}}, &plain)
	if plain.BackupHour != -1 || plain.BackupSchedule.Enabled || len(plain.BackupSchedule.NextRuns) != 0 {
		t.Fatalf("configured storage enabled backups by default: %+v", plain.BackupSchedule)
	}
	c.must(200, "PUT", "/orgs/"+w.orgA+"/services/"+plain.ID+"/backup-schedule", map[string]any{"hour": 4}, &got)
	if got.Hour != 4 || got.Schedule.Frequency != "daily" || got.Schedule.Timezone != "UTC" || got.Schedule.Hour != 4 || !got.Schedule.Enabled {
		t.Fatalf("legacy on a new row %+v", got)
	}
	// enabled defaults to true on create, as on PUT.
	var dflt databaseView
	c.must(201, "POST", base, map[string]any{"name": "dflt", "source": map[string]any{"type": "database", "database_kind": "redis"},
		"backup_schedule": map[string]any{"frequency": "daily", "hour": 6}}, &dflt)
	if !dflt.BackupSchedule.Enabled || dflt.BackupHour != 6 {
		t.Fatalf("create without enabled %+v (hour %d)", dflt.BackupSchedule, dflt.BackupHour)
	}
	var off databaseView
	c.must(201, "POST", base, map[string]any{"name": "off", "source": map[string]any{"type": "database", "database_kind": "redis"},
		"backup_schedule": map[string]any{"enabled": false, "frequency": "daily", "hour": 6}}, &off)
	if off.BackupSchedule.Enabled || off.BackupHour != -1 {
		t.Fatalf("create disabled %+v (hour %d)", off.BackupSchedule, off.BackupHour)
	}
	// Preview: normalized schedule and next runs, nothing saved.
	var pv struct {
		Frequency string      `json:"frequency"`
		Weekdays  []int       `json:"weekdays"`
		NextRuns  []time.Time `json:"next_runs"`
	}
	c.must(200, "POST", "/orgs/"+w.orgA+"/backup-schedule/preview", map[string]any{"frequency": "weekly", "weekdays": []int{5, 1}, "hour": 2, "every_hours": 3}, &pv)
	if pv.Frequency != "weekly" || len(pv.Weekdays) != 2 || pv.Weekdays[0] != 1 || len(pv.NextRuns) != 5 {
		t.Fatalf("preview %+v", pv)
	}
	if r := c.do("POST", "/orgs/"+w.orgA+"/backup-schedule/preview", map[string]any{"frequency": "cron", "cron": "nope"}); r.status != 422 {
		t.Fatalf("preview invalid: %d", r.status)
	}
	c.must(200, "GET", "/orgs/"+w.orgA+"/services/"+v.ID+"/links", nil, &links)
	if links.BackupSchedule.Frequency != "daily" || links.BackupSchedule.Hour != 5 {
		t.Fatalf("preview saved: %+v", links.BackupSchedule)
	}
}
