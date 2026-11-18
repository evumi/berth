// Package releasepolicy decides whether a production release may proceed under a
// core.ReleasePolicy: freeze windows, approvals and who may deploy or approve.
package releasepolicy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
)

// Source is what Effective reads policies from (store.OrgStore satisfies it).
type Source interface {
	ReleasePolicy(ctx context.Context, projectID string) (*core.ReleasePolicy, error)
}

// Effective returns the policy that applies to a project: the project's own, else the org
// default (project id ""), else nil (no policy, everything is allowed). core.ErrNotFound from
// the source means "none stored"; any other error is returned.
func Effective(ctx context.Context, src Source, projectID string) (*core.ReleasePolicy, error) {
	ids := []string{""}
	if projectID != "" {
		ids = []string{projectID, ""}
	}
	for _, id := range ids {
		p, err := src.ReleasePolicy(ctx, id)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("release policy %q: %w", id, err)
		}
		if p != nil {
			return p, nil
		}
	}
	return nil, nil
}

// FieldError is a rejected input field.
type FieldError struct{ Field, Message string }

func (e *FieldError) Error() string { return e.Field + ": " + e.Message }

func fieldErr(field, format string, a ...any) error {
	return &FieldError{Field: field, Message: fmt.Sprintf(format, a...)}
}

const maxOnceSpan = 366 * 24 * time.Hour

// Validate normalizes p in place and checks it; see the package tests for the rules.
func Validate(p *core.ReleasePolicy) error {
	p.Defaults()
	if p.Deployers != core.RoleMember && p.Deployers != core.RoleOwner {
		return fieldErr("deployers", "must be member or owner")
	}
	if p.Approvers != core.RoleMember && p.Approvers != core.RoleOwner {
		return fieldErr("approvers", "must be member or owner")
	}
	if p.RequiredApprovals < 0 || p.RequiredApprovals > 3 {
		return fieldErr("required_approvals", "must be between 0 and 3")
	}
	if p.ApprovalTimeoutHours < 1 || p.ApprovalTimeoutHours > 168 {
		return fieldErr("approval_timeout_hours", "must be between 1 and 168")
	}
	if len(p.Freezes) > 20 {
		return fieldErr("freezes", "at most 20 freeze windows")
	}
	for i := range p.Freezes {
		if err := validateFreeze(&p.Freezes[i], i); err != nil {
			return err
		}
	}
	return nil
}

func validateFreeze(f *core.FreezeWindow, i int) error {
	field := func(n string) string { return fmt.Sprintf("freezes[%d].%s", i, n) }
	f.Name = strings.TrimSpace(f.Name)
	if f.Name == "" {
		return fieldErr(field("name"), "is required")
	}
	if utf8.RuneCountInString(f.Name) > 80 {
		return fieldErr(field("name"), "at most 80 characters")
	}
	switch f.Kind {
	case core.FreezeOnce:
		if f.Start.IsZero() {
			return fieldErr(field("start"), "is required")
		}
		if f.End.IsZero() {
			return fieldErr(field("end"), "is required")
		}
		if !f.End.After(f.Start) {
			return fieldErr(field("end"), "must be after start")
		}
		if f.End.Sub(f.Start) > maxOnceSpan {
			return fieldErr(field("end"), "window is longer than 366 days")
		}
		f.StartDay, f.EndDay, f.StartTime, f.EndTime, f.Timezone = 0, 0, "", "", ""
	case core.FreezeWeekly:
		if f.StartDay < 0 || f.StartDay > 6 {
			return fieldErr(field("start_day"), "must be between 0 and 6")
		}
		if f.EndDay < 0 || f.EndDay > 6 {
			return fieldErr(field("end_day"), "must be between 0 and 6")
		}
		sm, ok := parseHM(f.StartTime)
		if !ok {
			return fieldErr(field("start_time"), "must be HH:MM")
		}
		em, ok := parseHM(f.EndTime)
		if !ok {
			return fieldErr(field("end_time"), "must be HH:MM")
		}
		if f.Timezone == "" {
			f.Timezone = "UTC"
		}
		if _, err := time.LoadLocation(f.Timezone); err != nil {
			return fieldErr(field("timezone"), "unknown time zone")
		}
		if f.StartDay*1440+sm == f.EndDay*1440+em {
			return fieldErr(field("end_time"), "must differ from the start")
		}
		f.Start, f.End = time.Time{}, time.Time{}
	default:
		return fieldErr(field("kind"), "must be once or weekly")
	}
	return nil
}

// parseHM parses zero-padded 24h "HH:MM" into minutes after midnight.
func parseHM(s string) (int, bool) {
	if len(s) != 5 || s[2] != ':' {
		return 0, false
	}
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, false
	}
	return t.Hour()*60 + t.Minute(), true
}

// ActiveFreeze returns the freeze window that covers t and the instant it ends. When several
// cover t, the one ending last wins. Weekly windows are evaluated on the wall clock of their
// timezone, may wrap over the end of the week, and `until` is the next instant at which that
// window's end day/time occurs after t. A window whose timezone cannot be loaded is UTC.
func ActiveFreeze(p *core.ReleasePolicy, t time.Time) (w *core.FreezeWindow, until time.Time, ok bool) {
	if p == nil {
		return nil, time.Time{}, false
	}
	for i := range p.Freezes {
		f := &p.Freezes[i]
		end, active := freezeEnd(f, t)
		if !active {
			continue
		}
		if !ok || end.After(until) {
			w, until, ok = f, end, true
		}
	}
	return w, until, ok
}

func freezeEnd(f *core.FreezeWindow, t time.Time) (time.Time, bool) {
	switch f.Kind {
	case core.FreezeOnce:
		if !t.Before(f.Start) && t.Before(f.End) {
			return f.End, true
		}
	case core.FreezeWeekly:
		sm, ok1 := parseHM(f.StartTime)
		em, ok2 := parseHM(f.EndTime)
		if !ok1 || !ok2 {
			return time.Time{}, false
		}
		loc, err := time.LoadLocation(f.Timezone)
		if err != nil || f.Timezone == "" {
			loc = time.UTC
		}
		lt := t.In(loc)
		// Minutes into the local week, by wall clock, so DST shifts are followed.
		now := int(lt.Weekday())*1440 + lt.Hour()*60 + lt.Minute()
		start, end := f.StartDay*1440+sm, f.EndDay*1440+em
		var in bool
		if start < end {
			in = now >= start && now < end
		} else {
			in = now >= start || now < end
		}
		if !in {
			return time.Time{}, false
		}
		// Next wall-clock occurrence of the end day/time strictly after t.
		for add := 0; add <= 8; add++ {
			d := lt.AddDate(0, 0, add)
			if int(d.Weekday()) != f.EndDay {
				continue
			}
			c := time.Date(d.Year(), d.Month(), d.Day(), em/60, em%60, 0, 0, loc)
			if c.After(t) {
				return c, true
			}
		}
	}
	return time.Time{}, false
}

// Outcome is the verdict of Evaluate.
type Outcome int

const (
	Allow  Outcome = iota
	Hold           // wait for approvals
	Refuse         // frozen
)

// Decision is what Evaluate concluded. Reason is one English sentence for the deployment
// timeline / API error ("" for Allow); it never contains secrets.
type Decision struct {
	Outcome            Outcome
	Reason             string
	Freeze             *core.FreezeWindow // set for Refuse
	Until              time.Time          // set for Refuse
	Required, Approved int                // approvals needed and counted (Hold and Allow)
}

// Evaluate applies p to deployment d going to an environment that is production or not.
func Evaluate(p *core.ReleasePolicy, d *core.Deployment, production bool, approvals []core.DeploymentApproval, now time.Time) Decision {
	if p == nil || !production || !d.IsRelease() || d.OverrideReason != "" {
		return Decision{Outcome: Allow}
	}
	rollback := d.IsRollback()
	if !rollback {
		if w, until, ok := ActiveFreeze(p, now); ok {
			return Decision{
				Outcome: Refuse,
				Reason: fmt.Sprintf("Production releases are frozen until %s (%s).",
					until.UTC().Format(time.RFC3339), w.Name),
				Freeze: w,
				Until:  until,
			}
		}
	}
	required, approved := Approvals(p, d, approvals)
	dec := Decision{Required: required, Approved: approved}
	if dec.Approved < required {
		dec.Outcome = Hold
		dec.Reason = fmt.Sprintf("Waiting for approval: %d of %d approval(s).", dec.Approved, required)
	}
	return dec
}

// Approvals counts what d needs and has under p, whatever else (a freeze) applies: required
// is 0 for a rollback unless the policy says rollbacks need approval; approved counts each
// user once and leaves the creator out when the policy forbids self approval.
func Approvals(p *core.ReleasePolicy, d *core.Deployment, approvals []core.DeploymentApproval) (required, approved int) {
	if p == nil {
		return 0, 0
	}
	required = p.RequiredApprovals
	if d.IsRollback() && !p.RollbackNeedsApproval {
		required = 0
	}
	seen := map[string]bool{}
	for _, a := range approvals {
		if a.Decision != core.ApprovalApproved || a.UserID == d.CreatedBy && p.ForbidSelfApproval {
			continue
		}
		seen[a.UserID] = true
	}
	return required, len(seen)
}

// MayDeploy reports whether a member with role may release to production under p (nil p:
// any member; viewers never).
func MayDeploy(p *core.ReleasePolicy, role core.Role) bool {
	need := core.RoleMember
	if p != nil && p.Deployers != "" {
		need = p.Deployers
	}
	return role.Can(core.RoleMember) && role.Can(need)
}

// CanApprove returns nil when the user with role may decide on d under p, else an error
// whose message says why in one English sentence.
func CanApprove(p *core.ReleasePolicy, role core.Role, userID string, d *core.Deployment) error {
	if p == nil || p.RequiredApprovals == 0 {
		return errors.New("this deployment does not need approval")
	}
	need := p.Approvers
	if need == "" {
		need = core.RoleOwner
	}
	if !role.Can(core.RoleMember) || !role.Can(need) {
		if need == core.RoleOwner {
			return errors.New("only owners can approve production releases")
		}
		return errors.New("only members and owners can approve production releases")
	}
	if userID == d.CreatedBy && p.ForbidSelfApproval {
		return errors.New("this project's release policy has someone else approve a release: you created this one")
	}
	return nil
}
