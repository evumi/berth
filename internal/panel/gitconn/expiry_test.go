package gitconn

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

type notice struct {
	org, name, provider, host string
	expires                   time.Time
	stage                     int
}

type fakeNotifier struct {
	mu  sync.Mutex
	got []notice
}

func (n *fakeNotifier) GitTokenExpiring(org, name, provider, host string, exp time.Time, stage int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.got = append(n.got, notice{org, name, provider, host, exp, stage})
}

func (n *fakeNotifier) stages() []int {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []int
	for _, g := range n.got {
		out = append(out, g.stage)
	}
	return out
}

var expiryNow = time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

// day is the fake's expires_at date (GitLab's are whole days) the given number of days from
// expiryNow; the token then expires at that day's midnight UTC.
func day(days int) string { return expiryNow.AddDate(0, 0, days).Format(time.DateOnly) }

func TestCheckExpiry(t *testing.T) {
	type step struct {
		expires string // the instance's expires_at from here on ("" never; "same" unchanged)
		revoke  bool   // the instance refuses the token from here on
		want    []int  // reminder stages sent by this run, in total so far per step
		status  string // connection status after the run ("" not checked)
		stage   int    // stored reminder stage after the run
	}
	for _, tc := range []struct {
		name  string
		start string // expires_at when the connection is made
		steps []step
	}{
		{"far away: nothing", day(20), []step{{expires: "same", want: nil, status: "ok", stage: 0}}},
		{"no expiry: nothing", "", []step{{expires: "same", want: nil, status: "ok", stage: 0}}},
		{"ten days: one reminder, once", day(10), []step{
			{expires: "same", want: []int{14}, status: "ok", stage: 14},
			{expires: "same", want: []int{14}, stage: 14},
		}},
		{"two days: stage 3 after stage 14 is not repeated", day(2), []step{
			{expires: "same", want: []int{3}, stage: 3},
			{expires: "same", want: []int{3}, stage: 3},
		}},
		{"ten days then two days: both stages", day(10), []step{
			{expires: "same", want: []int{14}, stage: 14},
			{expires: day(2), want: []int{14, 3}, stage: 3},
		}},
		{"expired and refused: notice and error status", day(-1), []step{
			{expires: "same", revoke: true, want: []int{-1}, status: "error", stage: -1},
			{expires: "same", revoke: true, want: []int{-1}, status: "error", stage: -1},
		}},
		{"expired but the instance still accepts it", day(-1), []step{
			{expires: "same", want: []int{-1}, status: "ok", stage: -1},
		}},
		{"extended after a reminder: reset, no notice", day(10), []step{
			{expires: "same", want: []int{14}, stage: 14},
			{expires: day(90), want: []int{14}, stage: 0},
			{expires: day(10), want: []int{14, 14}, stage: 14}, // shortened again: a new cycle
		}},
		{"extended from stage 3 into the 14 window: silent, later stage 3 again", day(2), []step{
			{expires: "same", want: []int{3}, stage: 3},
			{expires: day(10), want: []int{3}, stage: 14},
			{expires: day(1), want: []int{3, 3}, stage: 3},
		}},
		{"expiry removed on the instance: reset", day(2), []step{
			{expires: "same", want: []int{3}, stage: 3},
			{expires: "", want: []int{3}, stage: 0},
		}},
		{"revoked before expiry: error status", day(20), []step{
			{expires: "same", revoke: true, want: nil, status: "error", stage: 0},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFx(t)
			n := &fakeNotifier{}
			f.m.SetNotifier(n)
			f.gl.ExpiresAt = tc.start
			c := f.glConn()
			for i, st := range tc.steps {
				if st.expires != "same" {
					f.gl.ExpiresAt = st.expires
				}
				if st.revoke {
					f.gl.Token = "revoked-" + glTok
				}
				f.m.CheckExpiry(ctx, expiryNow)
				if got := n.stages(); !slices.Equal(got, st.want) {
					t.Fatalf("step %d: stages sent = %v, want %v", i, got, st.want)
				}
				got, err := f.os.GitConnection(ctx, c.ID)
				if err != nil {
					t.Fatal(err)
				}
				if got.TokenReminder != st.stage {
					t.Errorf("step %d: stored stage = %d, want %d", i, got.TokenReminder, st.stage)
				}
				if st.status != "" && got.Status != st.status {
					t.Errorf("step %d: status = %q (%s), want %q", i, got.Status, got.Problem, st.status)
				}
				if st.expires != "same" && !st.revoke {
					wantExp := time.Time{}
					if st.expires != "" {
						wantExp, _ = time.Parse(time.DateOnly, st.expires)
					}
					if !got.TokenExpiresAt.Equal(wantExp) {
						t.Errorf("step %d: expiry = %v, want %v", i, got.TokenExpiresAt, wantExp)
					}
				}
			}
		})
	}
}

func TestCheckExpiryNoticeCarriesNamesOnly(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	n := &fakeNotifier{}
	f.m.SetNotifier(n)
	f.gl.ExpiresAt = day(5)
	c := f.glConn()
	f.m.CheckExpiry(ctx, expiryNow)
	if len(n.got) != 1 {
		t.Fatalf("notices = %+v", n.got)
	}
	g := n.got[0]
	if g.org != f.orgID || g.name != c.Name || g.provider != "gitlab" || g.host != c.Host() || g.stage != 14 || !g.expires.Equal(c.TokenExpiresAt) {
		t.Fatalf("notice = %+v, connection %+v", g, c)
	}
	for _, v := range []string{g.name, g.provider, g.host} {
		if strings.Contains(v, glTok) || strings.Contains(v, c.TokenLast4) {
			t.Fatalf("notice leaks the token: %+v", g)
		}
	}
}

// A rotated token starts a new reminder cycle even when the new one expires in the same window.
func TestUpdateResetsReminder(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	n := &fakeNotifier{}
	f.m.SetNotifier(n)
	f.gl.ExpiresAt = day(5)
	c := f.glConn()
	f.m.CheckExpiry(ctx, expiryNow)
	tok := "glpat-rotated"
	f.gl.Token = tok
	if _, err := f.m.Update(ctx, f.os, c.ID, UpdateRequest{Token: &tok}); err != nil {
		t.Fatal(err)
	}
	got, _ := f.os.GitConnection(ctx, c.ID)
	if got.TokenReminder != 0 {
		t.Fatalf("stage after rotation = %d", got.TokenReminder)
	}
	f.m.CheckExpiry(ctx, expiryNow)
	if got := n.stages(); !slices.Equal(got, []int{14, 14}) {
		t.Fatalf("stages = %v", got)
	}
}

// Only the connections of each org are read, and a second org's connection is checked too.
func TestCheckExpiryEveryOrg(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	n := &fakeNotifier{}
	f.m.SetNotifier(n)
	f.gl.ExpiresAt = day(5)
	f.glConn()
	other := f.newOrg("globex")
	if _, err := f.m.Connect(ctx, f.db.Org(other), ConnectRequest{Provider: core.GitProviderGitLab, BaseURL: glBase, Token: glTok, Name: "Globex"}, f.userID); err != nil {
		t.Fatal(err)
	}
	f.m.CheckExpiry(ctx, expiryNow)
	orgs := map[string]string{}
	for _, g := range n.got {
		orgs[g.org] = g.name
	}
	if len(n.got) != 2 || orgs[other] != "Globex" || orgs[f.orgID] == "" {
		t.Fatalf("notices = %+v", n.got)
	}
}

func TestExpiryStage(t *testing.T) {
	for _, tc := range []struct {
		left time.Duration
		want int
	}{
		{20 * 24 * time.Hour, stageNone}, {14*24*time.Hour + time.Second, stageNone}, {14 * 24 * time.Hour, stage14},
		{3*24*time.Hour + time.Second, stage14}, {3 * 24 * time.Hour, stage3}, {time.Second, stage3},
		{0, stageExpired}, {-time.Hour, stageExpired},
	} {
		if got := expiryStage(expiryNow.Add(tc.left), expiryNow); got != tc.want {
			t.Errorf("%v left: stage %d, want %d", tc.left, got, tc.want)
		}
	}
	if expiryStage(time.Time{}, expiryNow) != stageNone {
		t.Error("no expiry has a stage")
	}
}
