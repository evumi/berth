package releasepolicy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

type fakeSource map[string]*core.ReleasePolicy

func (f fakeSource) ReleasePolicy(_ context.Context, id string) (*core.ReleasePolicy, error) {
	if p, ok := f[id]; ok {
		return p, nil
	}
	return nil, core.ErrNotFound
}

type errSource struct{ err error }

func (e errSource) ReleasePolicy(context.Context, string) (*core.ReleasePolicy, error) {
	return nil, e.err
}

func TestEffective(t *testing.T) {
	proj := &core.ReleasePolicy{ProjectID: "p1"}
	org := &core.ReleasePolicy{}
	boom := errors.New("boom")
	tests := []struct {
		name string
		src  Source
		pid  string
		want *core.ReleasePolicy
		err  error
	}{
		{"project wins", fakeSource{"p1": proj, "": org}, "p1", proj, nil},
		{"falls back to org", fakeSource{"": org}, "p1", org, nil},
		{"none", fakeSource{}, "p1", nil, nil},
		{"org only id", fakeSource{"": org}, "", org, nil},
		{"error propagates", errSource{boom}, "p1", nil, boom},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Effective(context.Background(), tt.src, tt.pid)
			if !errors.Is(err, tt.err) || got != tt.want {
				t.Fatalf("got %v, %v", got, err)
			}
		})
	}
}

func weekly(sd int, st string, ed int, et, tz string) core.FreezeWindow {
	return core.FreezeWindow{Name: "w", Kind: core.FreezeWeekly, StartDay: sd, StartTime: st, EndDay: ed, EndTime: et, Timezone: tz}
}

func TestValidate(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	once := core.FreezeWindow{Name: "x", Kind: core.FreezeOnce, Start: t0, End: t0.Add(time.Hour)}
	tests := []struct {
		name  string
		p     core.ReleasePolicy
		field string // "" means valid
	}{
		{"empty ok", core.ReleasePolicy{}, ""},
		{"bad deployers", core.ReleasePolicy{Deployers: core.RoleViewer}, "deployers"},
		{"bad approvers", core.ReleasePolicy{Approvers: "x"}, "approvers"},
		{"approvals high", core.ReleasePolicy{RequiredApprovals: 4}, "required_approvals"},
		{"approvals neg", core.ReleasePolicy{RequiredApprovals: -1}, "required_approvals"},
		{"timeout high", core.ReleasePolicy{ApprovalTimeoutHours: 169}, "approval_timeout_hours"},
		{"timeout neg", core.ReleasePolicy{ApprovalTimeoutHours: -1}, "approval_timeout_hours"},
		{"too many freezes", core.ReleasePolicy{Freezes: make([]core.FreezeWindow, 21)}, "freezes"},
		{"empty name", core.ReleasePolicy{Freezes: []core.FreezeWindow{once, {Name: "  ", Kind: core.FreezeOnce}}}, "freezes[1].name"},
		{"long name", core.ReleasePolicy{Freezes: []core.FreezeWindow{{Name: strings.Repeat("é", 81), Kind: core.FreezeOnce}}}, "freezes[0].name"},
		{"80 rune name ok", core.ReleasePolicy{Freezes: []core.FreezeWindow{{Name: strings.Repeat("é", 80), Kind: core.FreezeOnce, Start: t0, End: t0.Add(time.Hour)}}}, ""},
		{"bad kind", core.ReleasePolicy{Freezes: []core.FreezeWindow{{Name: "a", Kind: "daily"}}}, "freezes[0].kind"},
		{"once no start", core.ReleasePolicy{Freezes: []core.FreezeWindow{{Name: "a", Kind: core.FreezeOnce, End: t0}}}, "freezes[0].start"},
		{"once no end", core.ReleasePolicy{Freezes: []core.FreezeWindow{{Name: "a", Kind: core.FreezeOnce, Start: t0}}}, "freezes[0].end"},
		{"once end not after start", core.ReleasePolicy{Freezes: []core.FreezeWindow{{Name: "a", Kind: core.FreezeOnce, Start: t0, End: t0}}}, "freezes[0].end"},
		{"once too long", core.ReleasePolicy{Freezes: []core.FreezeWindow{{Name: "a", Kind: core.FreezeOnce, Start: t0, End: t0.Add(366*24*time.Hour + time.Second)}}}, "freezes[0].end"},
		{"once 366 days ok", core.ReleasePolicy{Freezes: []core.FreezeWindow{{Name: "a", Kind: core.FreezeOnce, Start: t0, End: t0.Add(366 * 24 * time.Hour)}}}, ""},
		{"weekly ok", core.ReleasePolicy{Freezes: []core.FreezeWindow{weekly(5, "18:00", 1, "09:00", "Asia/Shanghai")}}, ""},
		{"weekly bad start day", core.ReleasePolicy{Freezes: []core.FreezeWindow{weekly(7, "18:00", 1, "09:00", "")}}, "freezes[0].start_day"},
		{"weekly bad end day", core.ReleasePolicy{Freezes: []core.FreezeWindow{weekly(1, "18:00", -1, "09:00", "")}}, "freezes[0].end_day"},
		{"weekly bad start time", core.ReleasePolicy{Freezes: []core.FreezeWindow{weekly(1, "8:00", 2, "09:00", "")}}, "freezes[0].start_time"},
		{"weekly bad end time", core.ReleasePolicy{Freezes: []core.FreezeWindow{weekly(1, "08:00", 2, "24:00", "")}}, "freezes[0].end_time"},
		{"weekly bad tz", core.ReleasePolicy{Freezes: []core.FreezeWindow{weekly(1, "08:00", 2, "09:00", "Mars/Base")}}, "freezes[0].timezone"},
		{"weekly same minute", core.ReleasePolicy{Freezes: []core.FreezeWindow{weekly(1, "08:00", 1, "08:00", "")}}, "freezes[0].end_time"},
		{"weekly same day wrap ok", core.ReleasePolicy{Freezes: []core.FreezeWindow{weekly(1, "08:00", 1, "07:59", "")}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := tt.p
			err := Validate(&p)
			if tt.field == "" {
				if err != nil {
					t.Fatalf("unexpected %v", err)
				}
				return
			}
			var fe *FieldError
			if !errors.As(err, &fe) || fe.Field != tt.field {
				t.Fatalf("got %v, want field %s", err, tt.field)
			}
		})
	}
}

func TestValidateNormalizes(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := core.ReleasePolicy{Freezes: []core.FreezeWindow{
		{Name: "  Holiday ", Kind: core.FreezeOnce, Start: t0, End: t0.Add(time.Hour), StartDay: 3, StartTime: "10:00", Timezone: "UTC"},
		{Name: "Wknd", Kind: core.FreezeWeekly, StartDay: 5, StartTime: "18:00", EndDay: 1, EndTime: "09:00", Start: t0, End: t0},
	}}
	if err := Validate(&p); err != nil {
		t.Fatal(err)
	}
	if p.Deployers != core.RoleMember || p.Approvers != core.RoleOwner || p.ApprovalTimeoutHours != 24 {
		t.Fatalf("defaults not applied: %+v", p)
	}
	o := p.Freezes[0]
	if o.Name != "Holiday" || o.StartDay != 0 || o.StartTime != "" || o.Timezone != "" {
		t.Fatalf("once not normalized: %+v", o)
	}
	w := p.Freezes[1]
	if w.Timezone != "UTC" || !w.Start.IsZero() || !w.End.IsZero() {
		t.Fatalf("weekly not normalized: %+v", w)
	}
	q := core.ReleasePolicy{}
	_ = Validate(&q)
	if q.Freezes == nil {
		t.Fatal("freezes should be non-nil")
	}
}

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	l, err := time.LoadLocation(name)
	if err != nil {
		t.Skipf("tzdata: %v", err)
	}
	return l
}

func TestActiveFreezeOnce(t *testing.T) {
	s := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	e := s.Add(48 * time.Hour)
	p := &core.ReleasePolicy{Freezes: []core.FreezeWindow{{Name: "o", Kind: core.FreezeOnce, Start: s, End: e}}}
	tests := []struct {
		name string
		at   time.Time
		ok   bool
	}{
		{"before", s.Add(-time.Nanosecond), false},
		{"start inclusive", s, true},
		{"inside", s.Add(time.Hour), true},
		{"end exclusive", e, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, until, ok := ActiveFreeze(p, tt.at)
			if ok != tt.ok {
				t.Fatalf("ok=%v", ok)
			}
			if ok && (w.Name != "o" || !until.Equal(e)) {
				t.Fatalf("w=%v until=%v", w, until)
			}
		})
	}
	if _, _, ok := ActiveFreeze(nil, s); ok {
		t.Fatal("nil policy")
	}
}

func TestActiveFreezeWeekly(t *testing.T) {
	utc := time.UTC
	// 2026-03-02 is a Monday.
	mon := func(h, m int) time.Time { return time.Date(2026, 3, 2, h, m, 0, 0, utc) }
	tests := []struct {
		name  string
		w     core.FreezeWindow
		at    time.Time
		ok    bool
		until time.Time
	}{
		{"non-wrapping inside", weekly(1, "09:00", 1, "17:00", ""), mon(12, 0), true, mon(17, 0)},
		{"non-wrapping start inclusive", weekly(1, "09:00", 1, "17:00", ""), mon(9, 0), true, mon(17, 0)},
		{"non-wrapping end exclusive", weekly(1, "09:00", 1, "17:00", ""), mon(17, 0), false, time.Time{}},
		{"non-wrapping before", weekly(1, "09:00", 1, "17:00", ""), mon(8, 59), false, time.Time{}},
		{"multi-day", weekly(1, "09:00", 3, "09:00", ""), mon(12, 0).AddDate(0, 0, 1), true, mon(9, 0).AddDate(0, 0, 2)},
		{"wrap Saturday", weekly(5, "18:00", 1, "09:00", ""), time.Date(2026, 2, 28, 12, 0, 0, 0, utc), true, mon(9, 0)},
		{"wrap Sunday", weekly(5, "18:00", 1, "09:00", ""), time.Date(2026, 3, 1, 3, 0, 0, 0, utc), true, mon(9, 0)},
		{"wrap Monday morning", weekly(5, "18:00", 1, "09:00", ""), mon(8, 0), true, mon(9, 0)},
		{"wrap Monday after", weekly(5, "18:00", 1, "09:00", ""), mon(9, 0), false, time.Time{}},
		{"wrap Friday before", weekly(5, "18:00", 1, "09:00", ""), time.Date(2026, 2, 27, 17, 59, 0, 0, utc), false, time.Time{}},
		{"wrap Friday start", weekly(5, "18:00", 1, "09:00", ""), time.Date(2026, 2, 27, 18, 0, 0, 0, utc), true, mon(9, 0)},
		{"full-week wrap", weekly(2, "10:00", 2, "09:00", ""), mon(12, 0), true, mon(9, 0).AddDate(0, 0, 1)},
		{"bad tz falls back to UTC", weekly(1, "09:00", 1, "17:00", "Nope/Zone"), mon(12, 0), true, mon(17, 0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &core.ReleasePolicy{Freezes: []core.FreezeWindow{tt.w}}
			_, until, ok := ActiveFreeze(p, tt.at)
			if ok != tt.ok {
				t.Fatalf("ok=%v want %v", ok, tt.ok)
			}
			if ok && !until.Equal(tt.until) {
				t.Fatalf("until=%v want %v", until, tt.until)
			}
		})
	}
}

func TestActiveFreezeShanghai(t *testing.T) {
	sh := mustLoc(t, "Asia/Shanghai")
	p := &core.ReleasePolicy{Freezes: []core.FreezeWindow{weekly(5, "18:00", 1, "09:00", "Asia/Shanghai")}}
	start := time.Date(2026, 3, 6, 18, 0, 0, 0, sh) // Friday
	if _, _, ok := ActiveFreeze(p, start.Add(-time.Minute)); ok {
		t.Fatal("before start")
	}
	want := time.Date(2026, 3, 9, 9, 0, 0, 0, sh)
	_, until, ok := ActiveFreeze(p, start.UTC())
	if !ok || !until.Equal(want) {
		t.Fatalf("ok=%v until=%v want %v", ok, until, want)
	}
	if _, _, ok := ActiveFreeze(p, want); ok {
		t.Fatal("end exclusive")
	}
	if _, _, ok := ActiveFreeze(p, want.Add(-time.Second)); !ok {
		t.Fatal("last second frozen")
	}
}

func TestActiveFreezeDST(t *testing.T) {
	ny := mustLoc(t, "America/New_York")
	p := &core.ReleasePolicy{Freezes: []core.FreezeWindow{weekly(5, "18:00", 1, "09:00", "America/New_York")}}
	tests := []struct {
		name      string
		fri, mon  time.Time // wall-clock start and expected end
		hoursSpan float64
		mid       time.Time
	}{
		// Spring forward: Sun 2026-03-08 02:00 -> 03:00, the window is 1h shorter.
		{"spring forward", time.Date(2026, 3, 6, 18, 0, 0, 0, ny), time.Date(2026, 3, 9, 9, 0, 0, 0, ny), 62, time.Date(2026, 3, 8, 12, 0, 0, 0, ny)},
		// Fall back: Sun 2026-11-01 02:00 -> 01:00, the window is 1h longer.
		{"fall back", time.Date(2026, 10, 30, 18, 0, 0, 0, ny), time.Date(2026, 11, 2, 9, 0, 0, 0, ny), 64, time.Date(2026, 11, 1, 12, 0, 0, 0, ny)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.mon.Sub(tt.fri).Hours(); got != tt.hoursSpan {
				t.Fatalf("test setup: span %v", got)
			}
			if _, _, ok := ActiveFreeze(p, tt.fri.Add(-time.Second)); ok {
				t.Fatal("frozen before start")
			}
			if _, until, ok := ActiveFreeze(p, tt.fri); !ok || !until.Equal(tt.mon) {
				t.Fatalf("at start: ok=%v until=%v want %v", ok, until, tt.mon)
			}
			if _, until, ok := ActiveFreeze(p, tt.mid); !ok || !until.Equal(tt.mon) {
				t.Fatalf("mid weekend: ok=%v until=%v want %v", ok, until, tt.mon)
			}
			if _, _, ok := ActiveFreeze(p, tt.mon.Add(-time.Second)); !ok {
				t.Fatal("not frozen just before end")
			}
			if _, _, ok := ActiveFreeze(p, tt.mon); ok {
				t.Fatal("frozen at end")
			}
		})
	}
}

func TestActiveFreezeOverlapPicksLaterEnd(t *testing.T) {
	s := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	p := &core.ReleasePolicy{Freezes: []core.FreezeWindow{
		{Name: "short", Kind: core.FreezeOnce, Start: s, End: s.Add(2 * time.Hour)},
		{Name: "long", Kind: core.FreezeOnce, Start: s, End: s.Add(5 * time.Hour)},
		{Name: "mid", Kind: core.FreezeOnce, Start: s, End: s.Add(3 * time.Hour)},
	}}
	w, until, ok := ActiveFreeze(p, s.Add(time.Hour))
	if !ok || w.Name != "long" || !until.Equal(s.Add(5*time.Hour)) {
		t.Fatalf("w=%v until=%v ok=%v", w, until, ok)
	}
}

func TestEvaluate(t *testing.T) {
	now := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)
	freeze := core.FreezeWindow{Name: "Launch", Kind: core.FreezeOnce, Start: now.Add(-time.Hour), End: now.Add(time.Hour)}
	frozenMsg := "Production releases are frozen until 2026-03-02T13:00:00Z (Launch)."
	appr := func(user, dec string) core.DeploymentApproval {
		return core.DeploymentApproval{UserID: user, Decision: dec}
	}
	dep := func(trigger, by, override string) *core.Deployment {
		return &core.Deployment{Trigger: trigger, CreatedBy: by, OverrideReason: override}
	}
	fz := []core.FreezeWindow{freeze}
	need2 := &core.ReleasePolicy{RequiredApprovals: 2}
	tests := []struct {
		name      string
		p         *core.ReleasePolicy
		d         *core.Deployment
		prod      bool
		approvals []core.DeploymentApproval
		out       Outcome
		reason    string
		req, got  int
	}{
		{"nil policy", nil, dep("manual", "u1", ""), true, nil, Allow, "", 0, 0},
		{"non-production", &core.ReleasePolicy{RequiredApprovals: 2, Freezes: fz}, dep("manual", "u1", ""), false, nil, Allow, "", 0, 0},
		{"config trigger", &core.ReleasePolicy{RequiredApprovals: 2, Freezes: fz}, dep("config", "u1", ""), true, nil, Allow, "", 0, 0},
		{"scale trigger", &core.ReleasePolicy{RequiredApprovals: 2, Freezes: fz}, dep(core.TriggerScale, "u1", ""), true, nil, Allow, "", 0, 0},
		{"override", &core.ReleasePolicy{RequiredApprovals: 2, Freezes: fz}, dep("manual", "u1", "incident"), true, nil, Allow, "", 0, 0},
		{"frozen", &core.ReleasePolicy{Freezes: fz}, dep("manual", "u1", ""), true, nil, Refuse, frozenMsg, 0, 0},
		{"rollback ignores freeze", &core.ReleasePolicy{Freezes: fz}, dep("rollback", "u1", ""), true, nil, Allow, "", 0, 0},
		{"rollback no approval by default", need2, dep("rollback", "u1", ""), true, nil, Allow, "", 0, 0},
		{"rollback needs approval", &core.ReleasePolicy{RequiredApprovals: 2, RollbackNeedsApproval: true}, dep("rollback", "u1", ""), true, nil, Hold,
			"Waiting for approval: 0 of 2 approval(s).", 2, 0},
		{"rollback frozen needs approval satisfied", &core.ReleasePolicy{RequiredApprovals: 1, RollbackNeedsApproval: true, Freezes: fz}, dep("rollback", "u1", ""), true,
			[]core.DeploymentApproval{appr("u2", core.ApprovalApproved)}, Allow, "", 1, 1},
		{"zero required", &core.ReleasePolicy{}, dep("manual", "u1", ""), true, nil, Allow, "", 0, 0},
		{"hold partial", need2, dep("manual", "u1", ""), true, []core.DeploymentApproval{appr("u2", core.ApprovalApproved)}, Hold,
			"Waiting for approval: 1 of 2 approval(s).", 2, 1},
		{"allow enough", need2, dep("manual", "u1", ""), true, []core.DeploymentApproval{appr("u2", core.ApprovalApproved), appr("u3", core.ApprovalApproved)}, Allow, "", 2, 2},
		{"duplicates count once", need2, dep("manual", "u1", ""), true, []core.DeploymentApproval{appr("u2", core.ApprovalApproved), appr("u2", core.ApprovalApproved)}, Hold,
			"Waiting for approval: 1 of 2 approval(s).", 2, 1},
		{"rejected not counted", need2, dep("manual", "u1", ""), true, []core.DeploymentApproval{appr("u2", core.ApprovalApproved), appr("u3", core.ApprovalRejected)}, Hold,
			"Waiting for approval: 1 of 2 approval(s).", 2, 1},
		{"self approval excluded when forbidden", &core.ReleasePolicy{RequiredApprovals: 1, ForbidSelfApproval: true}, dep("manual", "u1", ""), true, []core.DeploymentApproval{appr("u1", core.ApprovalApproved)}, Hold,
			"Waiting for approval: 0 of 1 approval(s).", 1, 0},
		{"self approval counts by default", &core.ReleasePolicy{RequiredApprovals: 1}, dep("manual", "u1", ""), true, []core.DeploymentApproval{appr("u1", core.ApprovalApproved)}, Allow, "", 1, 1},
		{"forbidden self approval, another one counts", &core.ReleasePolicy{RequiredApprovals: 1, ForbidSelfApproval: true}, dep("manual", "u1", ""), true,
			[]core.DeploymentApproval{appr("u1", core.ApprovalApproved), appr("u2", core.ApprovalApproved)}, Allow, "", 1, 1},
		{"frozen beats approvals", &core.ReleasePolicy{RequiredApprovals: 1, Freezes: fz}, dep("webhook", "u1", ""), true, []core.DeploymentApproval{appr("u2", core.ApprovalApproved)}, Refuse, frozenMsg, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Evaluate(tt.p, tt.d, tt.prod, tt.approvals, now)
			if got.Outcome != tt.out || got.Reason != tt.reason || got.Required != tt.req || got.Approved != tt.got {
				t.Fatalf("got %+v", got)
			}
			if tt.out == Refuse {
				if got.Freeze == nil || got.Freeze.Name != "Launch" || !got.Until.Equal(now.Add(time.Hour)) {
					t.Fatalf("freeze fields: %+v", got)
				}
			} else if got.Freeze != nil {
				t.Fatalf("unexpected freeze: %+v", got)
			}
		})
	}
}

func TestEvaluateFrozenReasonUsesUTC(t *testing.T) {
	sh := mustLoc(t, "Asia/Shanghai")
	now := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)
	p := &core.ReleasePolicy{Freezes: []core.FreezeWindow{{Name: "F", Kind: core.FreezeOnce, Start: now.Add(-time.Hour), End: now.Add(time.Hour).In(sh)}}}
	got := Evaluate(p, &core.Deployment{Trigger: "manual"}, true, nil, now)
	if !strings.Contains(got.Reason, "2026-03-02T13:00:00Z") {
		t.Fatalf("reason %q", got.Reason)
	}
}

func TestMayDeploy(t *testing.T) {
	tests := []struct {
		name string
		p    *core.ReleasePolicy
		role core.Role
		want bool
	}{
		{"nil member", nil, core.RoleMember, true},
		{"nil owner", nil, core.RoleOwner, true},
		{"nil viewer", nil, core.RoleViewer, false},
		{"member policy member", &core.ReleasePolicy{Deployers: core.RoleMember}, core.RoleMember, true},
		{"member policy viewer", &core.ReleasePolicy{Deployers: core.RoleMember}, core.RoleViewer, false},
		{"owner policy member", &core.ReleasePolicy{Deployers: core.RoleOwner}, core.RoleMember, false},
		{"owner policy owner", &core.ReleasePolicy{Deployers: core.RoleOwner}, core.RoleOwner, true},
		{"empty deployers", &core.ReleasePolicy{}, core.RoleMember, true},
		{"unknown role", nil, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := MayDeploy(tt.p, tt.role); got != tt.want {
				t.Fatalf("got %v", got)
			}
		})
	}
}

func TestCanApprove(t *testing.T) {
	d := &core.Deployment{CreatedBy: "u1"}
	tests := []struct {
		name string
		p    *core.ReleasePolicy
		role core.Role
		user string
		want string // "" = nil
	}{
		{"nil policy", nil, core.RoleOwner, "u2", "this deployment does not need approval"},
		{"zero required", &core.ReleasePolicy{Approvers: core.RoleOwner}, core.RoleOwner, "u2", "this deployment does not need approval"},
		{"owner ok", &core.ReleasePolicy{RequiredApprovals: 1, Approvers: core.RoleOwner}, core.RoleOwner, "u2", ""},
		{"member below owner", &core.ReleasePolicy{RequiredApprovals: 1, Approvers: core.RoleOwner}, core.RoleMember, "u2", "only owners can approve production releases"},
		{"member ok", &core.ReleasePolicy{RequiredApprovals: 1, Approvers: core.RoleMember}, core.RoleMember, "u2", ""},
		{"owner ok under member", &core.ReleasePolicy{RequiredApprovals: 1, Approvers: core.RoleMember}, core.RoleOwner, "u2", ""},
		{"viewer", &core.ReleasePolicy{RequiredApprovals: 1, Approvers: core.RoleMember}, core.RoleViewer, "u2", "only members and owners can approve production releases"},
		{"viewer owner-only", &core.ReleasePolicy{RequiredApprovals: 1, Approvers: core.RoleOwner}, core.RoleViewer, "u2", "only owners can approve production releases"},
		{"self forbidden", &core.ReleasePolicy{RequiredApprovals: 1, Approvers: core.RoleOwner, ForbidSelfApproval: true}, core.RoleOwner, "u1",
			"this project's release policy has someone else approve a release: you created this one"},
		{"self allowed by default", &core.ReleasePolicy{RequiredApprovals: 1, Approvers: core.RoleOwner}, core.RoleOwner, "u1", ""},
		{"self forbidden, someone else", &core.ReleasePolicy{RequiredApprovals: 1, Approvers: core.RoleOwner, ForbidSelfApproval: true}, core.RoleOwner, "u2", ""},
		{"creator below the approver role, either way", &core.ReleasePolicy{RequiredApprovals: 1, Approvers: core.RoleOwner}, core.RoleMember, "u1", "only owners can approve production releases"},
		{"creator below the approver role, forbidden", &core.ReleasePolicy{RequiredApprovals: 1, Approvers: core.RoleOwner, ForbidSelfApproval: true}, core.RoleMember, "u1", "only owners can approve production releases"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CanApprove(tt.p, tt.role, tt.user, d)
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("unexpected %v", err)
			case tt.want != "" && (err == nil || err.Error() != tt.want):
				t.Fatalf("got %v want %q", err, tt.want)
			}
		})
	}
}

func TestApprovals(t *testing.T) {
	appr := func(user, dec string) core.DeploymentApproval {
		return core.DeploymentApproval{UserID: user, Decision: dec}
	}
	ok := core.ApprovalApproved
	dep := func(trigger string) *core.Deployment { return &core.Deployment{Trigger: trigger, CreatedBy: "u1"} }
	frozen := core.FreezeWindow{Name: "Launch", Kind: core.FreezeOnce, Start: time.Now().Add(-time.Hour), End: time.Now().Add(time.Hour)}
	tests := []struct {
		name      string
		p         *core.ReleasePolicy
		d         *core.Deployment
		approvals []core.DeploymentApproval
		req, got  int
	}{
		{"nil policy", nil, dep("manual"), []core.DeploymentApproval{appr("u2", ok)}, 0, 0},
		{"none yet", &core.ReleasePolicy{RequiredApprovals: 2}, dep("manual"), nil, 2, 0},
		{"distinct users", &core.ReleasePolicy{RequiredApprovals: 2}, dep("manual"), []core.DeploymentApproval{appr("u2", ok), appr("u3", ok)}, 2, 2},
		{"the same user counts once", &core.ReleasePolicy{RequiredApprovals: 2}, dep("manual"), []core.DeploymentApproval{appr("u2", ok), appr("u2", ok)}, 2, 1},
		{"more than required", &core.ReleasePolicy{RequiredApprovals: 1}, dep("manual"), []core.DeploymentApproval{appr("u2", ok), appr("u3", ok)}, 1, 2},
		{"rejections are ignored", &core.ReleasePolicy{RequiredApprovals: 2}, dep("manual"), []core.DeploymentApproval{appr("u2", ok), appr("u3", core.ApprovalRejected)}, 2, 1},
		{"rollback needs none by default", &core.ReleasePolicy{RequiredApprovals: 2}, dep("rollback"), []core.DeploymentApproval{appr("u2", ok)}, 0, 1},
		{"rollback under approval when asked", &core.ReleasePolicy{RequiredApprovals: 2, RollbackNeedsApproval: true}, dep("rollback"), nil, 2, 0},
		{"creator counts by default", &core.ReleasePolicy{RequiredApprovals: 1}, dep("manual"), []core.DeploymentApproval{appr("u1", ok)}, 1, 1},
		{"creator left out when forbidden", &core.ReleasePolicy{RequiredApprovals: 1, ForbidSelfApproval: true}, dep("manual"), []core.DeploymentApproval{appr("u1", ok)}, 1, 0},
		{"forbidden: others still count", &core.ReleasePolicy{RequiredApprovals: 2, ForbidSelfApproval: true}, dep("manual"), []core.DeploymentApproval{appr("u1", ok), appr("u2", ok)}, 2, 1},
		{"a freeze changes nothing", &core.ReleasePolicy{RequiredApprovals: 2, Freezes: []core.FreezeWindow{frozen}}, dep("manual"), []core.DeploymentApproval{appr("u2", ok)}, 2, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if req, got := Approvals(tt.p, tt.d, tt.approvals); req != tt.req || got != tt.got {
				t.Fatalf("Approvals = %d, %d; want %d, %d", req, got, tt.req, tt.got)
			}
		})
	}
}

func TestRoleSets(t *testing.T) {
	// Validate: viewer rejected, member normalized to eng, owner always included.
	p := core.ReleasePolicy{DeployerRoles: []core.Role{core.RoleQA}, ApproverRoles: []core.Role{"member", core.RoleQA}}
	if err := Validate(&p); err != nil {
		t.Fatalf("Validate valid role sets: %v", err)
	}
	if len(p.DeployerRoles) != 2 || p.DeployerRoles[0] != core.RoleOwner || p.DeployerRoles[1] != core.RoleQA {
		t.Fatalf("DeployerRoles = %v, want [owner qa]", p.DeployerRoles)
	}
	if len(p.ApproverRoles) != 3 || p.ApproverRoles[0] != core.RoleOwner || p.ApproverRoles[1] != core.RoleEng || p.ApproverRoles[2] != core.RoleQA {
		t.Fatalf("ApproverRoles = %v, want [owner eng qa]", p.ApproverRoles)
	}
	bad := core.ReleasePolicy{DeployerRoles: []core.Role{core.RoleOwner, core.RoleViewer}}
	if err := Validate(&bad); err == nil {
		t.Fatal("expected viewer in deployer_roles to fail")
	}
	bad2 := core.ReleasePolicy{ApproverRoles: []core.Role{core.RoleViewer}}
	if err := Validate(&bad2); err == nil {
		t.Fatal("expected viewer in approver_roles to fail")
	}

	// QA deploys production, Eng does not.
	qaOnly := &core.ReleasePolicy{DeployerRoles: []core.Role{core.RoleOwner, core.RoleQA}}
	if !CanDeploy(qaOnly, core.RoleOwner) || !CanDeploy(qaOnly, core.RoleQA) {
		t.Fatal("owner and qa should be able to deploy")
	}
	if CanDeploy(qaOnly, core.RoleEng) || CanDeploy(qaOnly, core.RoleViewer) {
		t.Fatal("eng and viewer should not deploy under owner+qa policy")
	}
	// Default / nil policy: owner & eng deploy, QA cannot.
	if CanDeploy(nil, core.RoleQA) {
		t.Fatal("qa should not deploy under nil policy")
	}

	// Eng submits, QA approves (with self-approval forbidden).
	qaApprove := &core.ReleasePolicy{
		DeployerRoles:      []core.Role{core.RoleOwner, core.RoleEng},
		ApproverRoles:      []core.Role{core.RoleOwner, core.RoleQA},
		RequiredApprovals:  1,
		ForbidSelfApproval: true,
	}
	dep := &core.Deployment{CreatedBy: "eng1"}
	if err := CanApprove(qaApprove, core.RoleQA, "qa1", dep); err != nil {
		t.Fatalf("qa should approve: %v", err)
	}
	if err := CanApprove(qaApprove, core.RoleEng, "eng2", dep); err == nil {
		t.Fatal("eng should not approve under owner+qa approver policy")
	}
	if err := CanApprove(qaApprove, core.RoleQA, "eng1", dep); err == nil {
		t.Fatal("creator should not self-approve")
	}
	if err := CanApprove(qaApprove, core.RoleViewer, "v1", dep); err == nil {
		t.Fatal("viewer should never approve")
	}
}
