package runtimelogs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

type fixture struct {
	st      *memstore.Store
	org     string
	project string
	env     *core.Environment
	svc     *core.Service
	inst    *core.Instance
}

func newFixture(t *testing.T, st *memstore.Store, org string) *fixture {
	t.Helper()
	ctx := context.Background()
	if err := st.System().CreateOrg(ctx, &core.Org{ID: org, Slug: org, Name: org}, "usr_"+org, nil); err != nil {
		t.Fatal(err)
	}
	os := st.Org(org)
	p := &core.Project{ID: "prj_" + org, Slug: "app", Name: "App"}
	env, err := os.CreateProject(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ProjectID: p.ID, Slug: "web", Name: "web", Source: core.Source{Type: core.SourceImage, Image: "nginx"}}
	svc.Defaults()
	if err := os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	dep := &core.Deployment{ID: "dep_" + org, ServiceID: svc.ID, EnvironmentID: env.ID, Trigger: "manual"}
	if err := os.CreateDeployment(ctx, dep); err != nil {
		t.Fatal(err)
	}
	inst := &core.Instance{ID: "ins_" + org, DeploymentID: dep.ID, ServiceID: svc.ID, EnvironmentID: env.ID, NodeID: "nod_1",
		ContainerID: "ctr_" + org, State: core.InstanceHealthy, CreatedAt: time.Unix(1000, 0)}
	if err := os.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	return &fixture{st: st, org: org, project: p.ID, env: env, svc: svc, inst: inst}
}

func (f *fixture) line(at time.Time, stderr bool, text string) core.RuntimeLogLine {
	return core.RuntimeLogLine{ServiceID: f.svc.ID, EnvironmentID: f.env.ID, DeploymentID: f.inst.DeploymentID,
		InstanceID: f.inst.ID, NodeID: f.inst.NodeID, At: at, Stderr: stderr, Line: text}
}

func (f *fixture) query() Query { return Query{ServiceID: f.svc.ID, EnvironmentID: f.env.ID} }

func TestSearchTextRegexAndHighlights(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, memstore.New(), "org_a")
	base := time.Unix(10_000, 0).UTC()
	os := f.st.Org(f.org)
	if err := os.AppendRuntimeLogs(ctx, []core.RuntimeLogLine{
		f.line(base, false, "GET /health 200"),
		f.line(base.Add(time.Second), true, "ERROR db timeout after 30s"),
		f.line(base.Add(2*time.Second), false, "Größe ÄRGER error é"),
		f.line(base.Add(3*time.Second), false, "user 42 logged in"),
	}, base); err != nil {
		t.Fatal(err)
	}
	q := f.query()
	q.Text = "error"
	p, err := Search(ctx, os, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Items) != 2 || p.Items[0].Line != "Größe ÄRGER error é" || p.Items[1].Stream != "stderr" {
		t.Fatalf("substring search: %+v", p.Items)
	}
	// UTF-16 offsets: "Größe ÄRGER " is 12 code units.
	if fmt.Sprint(p.Items[0].Matches) != "[[12 17]]" || fmt.Sprint(p.Items[1].Matches) != "[[0 5]]" {
		t.Fatalf("matches %v %v", p.Items[0].Matches, p.Items[1].Matches)
	}
	q.Text = "ärger"
	if p, _ = Search(ctx, os, q); len(p.Items) != 1 || fmt.Sprint(p.Items[0].Matches) != "[[6 11]]" {
		t.Fatalf("unicode fold: %+v", p.Items)
	}
	q.Text, q.Regex = `user \d+`, true
	if p, _ = Search(ctx, os, q); len(p.Items) != 1 || fmt.Sprint(p.Items[0].Matches) != "[[0 7]]" {
		t.Fatalf("regex: %+v", p.Items)
	}
	q.Text = "("
	var ie *InputError
	if _, err := Search(ctx, os, q); !errors.As(err, &ie) || ie.Field != "q" {
		t.Fatalf("bad regex: %v", err)
	}
	q = f.query()
	q.Stream = "stderr"
	if p, _ = Search(ctx, os, q); len(p.Items) != 1 {
		t.Fatalf("stderr filter: %+v", p.Items)
	}
	q.Stream = "both"
	if _, err := Search(ctx, os, q); !errors.As(err, &ie) || ie.Field != "stream" {
		t.Fatalf("bad stream: %v", err)
	}
	q = f.query()
	q.From, q.To = base.Add(time.Second), base.Add(3*time.Second)
	if p, _ = Search(ctx, os, q); len(p.Items) != 2 {
		t.Fatalf("time bounds: %+v", p.Items)
	}
}

func TestSearchPaginationAndScanBudget(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, memstore.New(), "org_a")
	os := f.st.Org(f.org)
	base := time.Unix(10_000, 0).UTC()
	var lines []core.RuntimeLogLine
	n := ScanBudget + 2500
	for i := range n {
		text := "noise"
		if i%1000 == 0 {
			text = fmt.Sprintf("needle %d", i)
		}
		lines = append(lines, f.line(base.Add(time.Duration(i)*time.Millisecond), false, text))
	}
	if err := os.AppendRuntimeLogs(ctx, lines, base); err != nil {
		t.Fatal(err)
	}
	// Without text: plain keyset pages.
	q := f.query()
	q.Limit = 7
	p, err := Search(ctx, os, q)
	if err != nil || len(p.Items) != 7 || p.Next == "" || p.Partial {
		t.Fatalf("page 1: %d items next=%q partial=%v err=%v", len(p.Items), p.Next, p.Partial, err)
	}
	q.Cursor = p.Next
	p2, _ := Search(ctx, os, q)
	if !p2.Items[0].At.Before(p.Items[6].At) {
		t.Fatal("page 2 does not continue page 1")
	}
	// With text: the scan stops at the budget and hands back a cursor to continue.
	q = f.query()
	q.Text, q.Limit = "needle", 100
	var found []string
	pages := 0
	for {
		p, err := Search(ctx, os, q)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, h := range p.Items {
			found = append(found, h.Line)
		}
		if p.Scanned > ScanBudget {
			t.Fatalf("scanned %d", p.Scanned)
		}
		if p.Next == "" {
			break
		}
		if !p.Partial {
			t.Fatal("cursor without a full page must be partial")
		}
		q.Cursor = p.Next
	}
	if len(found) != n/1000+1 || pages != 2 || found[0] != "needle 22000" || found[len(found)-1] != "needle 0" {
		t.Fatalf("found %d over %d pages: %v", len(found), pages, found)
	}
	q.Cursor = "!!"
	var ie *InputError
	if _, err := Search(ctx, os, q); !errors.As(err, &ie) || ie.Field != "cursor" {
		t.Fatalf("bad cursor: %v", err)
	}
}

func TestSearchAndContextAreOrgScoped(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	a := newFixture(t, st, "org_a")
	b := newFixture(t, st, "org_b")
	base := time.Unix(10_000, 0).UTC()
	if err := st.Org(a.org).AppendRuntimeLogs(ctx, []core.RuntimeLogLine{a.line(base, false, "alpha private")}, base); err != nil {
		t.Fatal(err)
	}
	// B asks for A's service and environment through its own scope: nothing.
	p, err := Search(ctx, st.Org(b.org), a.query())
	if err != nil || len(p.Items) != 0 {
		t.Fatalf("cross-org search: %+v %v", p.Items, err)
	}
	pa, _ := Search(ctx, st.Org(a.org), a.query())
	if len(pa.Items) != 1 {
		t.Fatal("org A sees its line")
	}
	if _, _, err := Context(ctx, st.Org(b.org), a.svc.ID, a.env.ID, pa.Items[0].ID, 5, 5, time.Time{}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org context: %v", err)
	}
	// A line id of the right org but another service is not found either.
	if _, _, err := Context(ctx, st.Org(a.org), "svc_other", a.env.ID, pa.Items[0].ID, 5, 5, time.Time{}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("context of another service: %v", err)
	}
}

func TestContextAroundHit(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, memstore.New(), "org_a")
	os := f.st.Org(f.org)
	base := time.Unix(10_000, 0).UTC()
	var lines []core.RuntimeLogLine
	for i := range 20 {
		lines = append(lines, f.line(base.Add(time.Duration(i)*time.Second), false, fmt.Sprintf("l%02d", i)))
	}
	other := f.line(base.Add(10*time.Second), false, "other instance")
	other.InstanceID = "ins_other"
	lines = append(lines, other)
	if err := os.AppendRuntimeLogs(ctx, lines, base); err != nil {
		t.Fatal(err)
	}
	q := f.query()
	q.Text = "l10"
	p, _ := Search(ctx, os, q)
	hits, anchor, err := Context(ctx, os, f.svc.ID, f.env.ID, p.Items[0].ID, 3, 2, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, h := range hits {
		got = append(got, h.Line)
	}
	if strings.Join(got, ",") != "l07,l08,l09,l10,l11,l12" || anchor != p.Items[0].ID {
		t.Fatalf("context %v anchor %d", got, anchor)
	}
}

func TestSearchBuildLogs(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, memstore.New(), "org_a")
	os := f.st.Org(f.org)
	deps, err := os.Deployments(ctx, f.svc.ID, f.env.ID, 10)
	if err != nil || len(deps) != 1 {
		t.Fatalf("deployments %v %v", deps, err)
	}
	if err := os.AppendBuildLog(ctx, deps[0].ID, []byte("==> Build\nstep 1\nnpm ERR! missing script\nstep 3\nnpm err again\n")); err != nil {
		t.Fatal(err)
	}
	q := f.query()
	q.Text, q.Limit = "npm err", 1
	p, err := SearchBuild(ctx, os, q)
	if err != nil || len(p.Items) != 1 || p.Items[0].LineNo != 3 || p.Next == "" {
		t.Fatalf("page 1 %+v %v", p, err)
	}
	q.Cursor = p.Next
	p, err = SearchBuild(ctx, os, q)
	if err != nil || len(p.Items) != 1 || p.Items[0].LineNo != 5 || p.Next != "" {
		t.Fatalf("page 2 %+v %v", p, err)
	}
	// Another org cannot resume from this org's cursor.
	b := newFixture(t, f.st, "org_b")
	bq := b.query()
	bq.Cursor = q.Cursor
	if _, err := SearchBuild(ctx, f.st.Org(b.org), bq); err == nil {
		t.Fatal("cross-org cursor accepted")
	}
}

// fakeSource streams prepared lines per instance; the agent has redacted them already.
type fakeSource struct {
	mu    sync.Mutex
	lines map[string][]core.LogLine
	calls []core.LogOptions
}

func (s *fakeSource) ServiceLogs(ctx context.Context, orgID, serviceID, envID string, opts core.LogOptions) (<-chan core.LogLine, error) {
	s.mu.Lock()
	s.calls = append(s.calls, opts)
	ls := s.lines[opts.InstanceID]
	s.mu.Unlock()
	out := make(chan core.LogLine, len(ls))
	for _, l := range ls {
		out <- l
	}
	close(out)
	return out, nil
}

type captureSink struct {
	mu    sync.Mutex
	lines []core.RuntimeLogLine
}

func (c *captureSink) PublishRuntime(l core.RuntimeLogLine) {
	c.mu.Lock()
	c.lines = append(c.lines, l)
	c.mu.Unlock()
}

func TestCollectorStoresAndPublishesRedactedLines(t *testing.T) {
	st := memstore.New()
	f := newFixture(t, st, "org_a")
	base := time.Unix(5000, 0).UTC()
	// What the agent sent: secrets already replaced by ***.
	src := &fakeSource{lines: map[string][]core.LogLine{f.inst.ID: {
		{InstanceID: f.inst.ID, At: base, Line: "connecting with password ***"},
		{InstanceID: f.inst.ID, At: base.Add(time.Second), Stderr: true, Line: "boom"},
	}}}
	sink := &captureSink{}
	c := New(st, src, sink, Config{Scan: 10 * time.Millisecond, Flush: 10 * time.Millisecond, Now: func() time.Time { return base }})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		sink.mu.Lock()
		n := len(sink.lines)
		sink.mu.Unlock()
		if n >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	p, err := Search(context.Background(), st.Org(f.org), f.query())
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Items) != 2 || p.Items[1].Line != "connecting with password ***" || p.Items[1].DeploymentID != f.inst.DeploymentID || p.Items[1].NodeID != "nod_1" {
		t.Fatalf("stored %+v", p.Items)
	}
	sink.mu.Lock()
	if len(sink.lines) != 2 || sink.lines[0].OrgID != f.org || sink.lines[0].Line != "connecting with password ***" {
		t.Fatalf("published %+v", sink.lines)
	}
	sink.mu.Unlock()
	// The first stream of an old instance without a checkpoint starts a minute back, not at
	// its creation (no whole-history import); later ones after the stored cursor, and lines at
	// or before it are not stored twice.
	src.mu.Lock()
	if !src.calls[0].Since.Equal(base.Add(-time.Minute)) || !src.calls[0].Follow || src.calls[0].InstanceID != f.inst.ID {
		t.Fatalf("first call %+v", src.calls[0])
	}
	src.mu.Unlock()
	c2 := New(st, src, nil, Config{Scan: 10 * time.Millisecond, Flush: 10 * time.Millisecond, Now: func() time.Time { return base }})
	ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
	c2.Run(ctx)
	cancel()
	p, _ = Search(context.Background(), st.Org(f.org), f.query())
	if len(p.Items) != 2 {
		t.Fatalf("restart duplicated lines: %d", len(p.Items))
	}
	src.mu.Lock()
	last := src.calls[len(src.calls)-1]
	src.mu.Unlock()
	if !last.Since.Equal(base.Add(time.Second)) {
		t.Fatalf("resume since %v", last.Since)
	}
}

func TestCollectorRateLimitLeavesNotice(t *testing.T) {
	st := memstore.New()
	f := newFixture(t, st, "org_a")
	now := time.Unix(5000, 0).UTC()
	c := New(st, &fakeSource{}, nil, Config{RateBytes: 1, BurstBytes: 1000, Now: func() time.Time { return now }})
	for i := range 20 {
		c.offer(core.RuntimeLogLine{OrgID: f.org, ServiceID: f.svc.ID, EnvironmentID: f.env.ID, InstanceID: f.inst.ID,
			At: now.Add(time.Duration(i) * time.Millisecond), Line: strings.Repeat("x", 100)})
	}
	if len(c.in) != 4 { // 1000 bytes of burst / (100 + 128) per line
		t.Fatalf("queued %d", len(c.in))
	}
	notes := c.notices(now)
	if len(notes) != 1 || !strings.Contains(notes[0].Line, "16 log lines were dropped") || notes[0].ServiceID != f.svc.ID {
		t.Fatalf("notices %+v", notes)
	}
}

func TestCollectorPrunes(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	f := newFixture(t, st, "org_a")
	now := time.Unix(1_000_000, 0).UTC()
	old := now.Add(-8 * 24 * time.Hour)
	if err := st.Org(f.org).AppendRuntimeLogs(ctx, []core.RuntimeLogLine{f.line(old, false, "old")}, old); err != nil {
		t.Fatal(err)
	}
	if err := st.Org(f.org).AppendRuntimeLogs(ctx, []core.RuntimeLogLine{f.line(now, false, "new")}, now); err != nil {
		t.Fatal(err)
	}
	c := New(st, &fakeSource{}, nil, Config{Now: func() time.Time { return now }})
	c.prune(ctx)
	got, _ := st.Org(f.org).RuntimeLogs(ctx, store.RuntimeLogFilter{ServiceID: f.svc.ID, EnvironmentID: f.env.ID})
	if len(got) != 1 || got[0].Line != "new" {
		t.Fatalf("after prune %+v", got)
	}
	if days, svc, org := c.Retention(); days != 7 || svc != 64<<20 || org != 512<<20 {
		t.Fatalf("defaults %d %d %d", days, svc, org)
	}
}

func TestCleanRuntimeLogLine(t *testing.T) {
	cjk := strings.Repeat("日", 6000)   // 18000 bytes, 3 per rune
	emoji := strings.Repeat("🙂", 5000) // 20000 bytes, 4 per rune
	cases := []struct {
		name, in string
		want     func(string) bool
	}{
		{"invalid byte", "ok \xff\xfe end", func(s string) bool { return s == "ok \uFFFD end" }},
		{"cjk cut on a rune", cjk, func(s string) bool { return len(s) == 16383 && s == cjk[:16383] }},
		{"emoji cut on a rune", emoji, func(s string) bool { return len(s) == 16384 }},
		{"emoji cut mid rune", "x" + emoji, func(s string) bool { return len(s) == 16381 && strings.HasPrefix(s, "x🙂") }},
		{"invalid near the cut", strings.Repeat("a", 16383) + "\xff\xff", func(s string) bool { return len(s) == 16383 }},
	}
	for _, c := range cases {
		got := core.CleanRuntimeLogLine(c.in, 0)
		if !utf8.ValidString(got) || len(got) > core.RuntimeLogLineMax || !c.want(got) {
			t.Errorf("%s: len %d valid %v", c.name, len(got), utf8.ValidString(got))
		}
	}
}

func TestCollectorStoresInvalidUTF8Cleaned(t *testing.T) {
	st := memstore.New()
	f := newFixture(t, st, "org_a")
	now := time.Unix(5000, 0).UTC()
	sink := &captureSink{}
	c := New(st, &fakeSource{}, sink, Config{Now: func() time.Time { return now }})
	l := f.line(now, false, "bad \xc3 byte")
	l.OrgID = f.org
	big := f.line(now.Add(time.Millisecond), false, strings.Repeat("語", 6000))
	big.OrgID = f.org
	c.offer(l)
	c.offer(big)
	var buf []core.RuntimeLogLine
	for len(c.in) > 0 {
		buf = append(buf, *<-c.in)
	}
	c.flush(buf)
	p, err := Search(context.Background(), st.Org(f.org), f.query())
	if err != nil || len(p.Items) != 2 {
		t.Fatalf("stored %d err %v", len(p.Items), err)
	}
	for _, h := range p.Items {
		if !utf8.ValidString(h.Line) || len(h.Line) > core.RuntimeLogLineMax {
			t.Fatalf("stored invalid line (len %d)", len(h.Line))
		}
	}
	for _, l := range sink.lines {
		if !utf8.ValidString(l.Line) {
			t.Fatal("published invalid UTF-8")
		}
	}
}

func TestDropNoticeIsSystemAndKeepsCheckpoint(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	f := newFixture(t, st, "org_a")
	panelNow := time.Unix(90_000, 0).UTC() // the panel clock runs far ahead of the lines
	lineAt := time.Unix(5000, 0).UTC()
	c := New(st, &fakeSource{}, nil, Config{RateBytes: 1, BurstBytes: 500, Now: func() time.Time { return panelNow }})
	for i := range 10 {
		l := f.line(lineAt.Add(time.Duration(i)*time.Second), false, strings.Repeat("x", 100))
		l.OrgID = f.org
		c.offer(l)
	}
	var buf []core.RuntimeLogLine
	for len(c.in) > 0 {
		buf = append(buf, *<-c.in)
	}
	notes := c.notices(panelNow)
	if len(notes) != 1 {
		t.Fatalf("notices %+v", notes)
	}
	n := notes[0]
	if !n.System || n.InstanceID != "" || !n.At.Equal(lineAt.Add(9*time.Second)) || !strings.Contains(n.Line, "8 log lines were dropped") {
		t.Fatalf("notice %+v", n)
	}
	c.flush(append(buf, notes...))
	cur, err := st.System().RuntimeLogCursors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The checkpoint is the newest collected (stored or dropped) line, never the panel time.
	if !cur[f.inst.ID].Equal(lineAt.Add(9 * time.Second)) {
		t.Fatalf("cursor %v", cur[f.inst.ID])
	}
	p, _ := Search(ctx, st.Org(f.org), f.query())
	if len(p.Items) != 3 || !p.Items[0].System || p.Items[1].System {
		t.Fatalf("stored %+v", p.Items)
	}
	// A notice appended on its own never moves a cursor either.
	if err := st.Org(f.org).AppendRuntimeLogs(ctx, []core.RuntimeLogLine{{ServiceID: f.svc.ID, EnvironmentID: f.env.ID,
		InstanceID: f.inst.ID, At: panelNow, System: true, Line: "[berth] x"}}, panelNow); err != nil {
		t.Fatal(err)
	}
	if cur, _ = st.System().RuntimeLogCursors(ctx); !cur[f.inst.ID].Equal(lineAt.Add(9 * time.Second)) {
		t.Fatalf("system line moved the cursor to %v", cur[f.inst.ID])
	}
}

func TestCollectorStartWithoutCheckpoint(t *testing.T) {
	now := time.Unix(100_000, 0).UTC()
	c := New(memstore.New(), &fakeSource{}, nil, Config{Now: func() time.Time { return now }})
	if got := c.startAt(core.Instance{ID: "a", CreatedAt: now.Add(-24 * time.Hour)}, now); !got.Equal(now.Add(-time.Minute)) {
		t.Fatalf("old instance starts at %v", got)
	}
	if got := c.startAt(core.Instance{ID: "b", CreatedAt: now.Add(-10 * time.Second)}, now); !got.Equal(now.Add(-10 * time.Second)) {
		t.Fatalf("new instance starts at %v", got)
	}
	if got := c.startAt(core.Instance{ID: "c"}, now); !got.Equal(now.Add(-time.Minute)) {
		t.Fatalf("unknown creation starts at %v", got)
	}
	c.cursors["a"] = now.Add(-time.Hour)
	if got := c.startAt(core.Instance{ID: "a", CreatedAt: now.Add(-24 * time.Hour)}, now); !got.Equal(now.Add(-time.Hour)) {
		t.Fatalf("checkpoint ignored: %v", got)
	}
}

func TestCollectorHistoryOffKeepsCheckpoints(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	f := newFixture(t, st, "org_a")
	now := time.Unix(5000, 0).UTC()
	sink := &captureSink{}
	c := New(st, &fakeSource{}, sink, Config{Days: -1, Now: func() time.Time { return now }})
	l := f.line(now, false, "hello")
	l.OrgID = f.org
	c.flush([]core.RuntimeLogLine{l})
	if p, _ := Search(ctx, st.Org(f.org), f.query()); len(p.Items) != 0 {
		t.Fatalf("stored with history off: %+v", p.Items)
	}
	cur, _ := st.System().RuntimeLogCursors(ctx)
	if !cur[f.inst.ID].Equal(now) || len(sink.lines) != 1 {
		t.Fatalf("cursor %v published %d", cur, len(sink.lines))
	}
}

// countingStore counts flush transactions.
type countingStore struct {
	store.Store
	writes []int // orgs per call
}

type countingSystem struct {
	store.SystemStore
	s *countingStore
}

func (c *countingStore) System() store.SystemStore {
	return countingSystem{SystemStore: c.Store.System(), s: c}
}

func (c countingSystem) WriteRuntimeLogs(ctx context.Context, w []store.RuntimeLogWrite, now time.Time) error {
	c.s.writes = append(c.s.writes, len(w))
	return c.SystemStore.WriteRuntimeLogs(ctx, w, now)
}

func TestCollectorBudgetsAndOneWritePerFlush(t *testing.T) {
	ctx := context.Background()
	mem := memstore.New()
	a, b := newFixture(t, mem, "org_a"), newFixture(t, mem, "org_b")
	st := &countingStore{Store: mem}
	now := time.Unix(5000, 0).UTC()
	// Panel-wide budget: 1000 bytes of burst for everyone.
	c := New(st, &fakeSource{}, nil, Config{GlobalRateBytes: 1, GlobalBurstBytes: 1000, Now: func() time.Time { return now }})
	for i := range 10 {
		for _, f := range []*fixture{a, b} {
			l := f.line(now.Add(time.Duration(i)*time.Millisecond), false, strings.Repeat("y", 100))
			l.OrgID = f.org
			c.offer(l)
		}
	}
	if len(c.in) != 4 {
		t.Fatalf("queued %d, want 4 (1000 / 228)", len(c.in))
	}
	var buf []core.RuntimeLogLine
	for len(c.in) > 0 {
		buf = append(buf, *<-c.in)
	}
	notes := c.notices(now)
	if len(notes) != 2 || !strings.Contains(notes[0].Line, "more logs than it can keep up with") {
		t.Fatalf("notices %+v", notes)
	}
	c.flush(append(buf, notes...))
	if len(st.writes) != 1 || st.writes[0] != 2 {
		t.Fatalf("writes %v, want one call with both orgs", st.writes)
	}
	for _, f := range []*fixture{a, b} {
		if p, _ := Search(ctx, mem.Org(f.org), f.query()); len(p.Items) != 3 {
			t.Fatalf("%s stored %d", f.org, len(p.Items))
		}
	}
	// The writer queue is bounded by bytes.
	c2 := New(mem, &fakeSource{}, nil, Config{QueueBytes: 500, Now: func() time.Time { return now }})
	for i := range 5 {
		l := a.line(now.Add(time.Duration(i)*time.Millisecond), false, strings.Repeat("z", 100))
		l.OrgID = a.org
		c2.offer(l)
	}
	if len(c2.in) != 2 {
		t.Fatalf("queued %d, want 2 (500 / 228)", len(c2.in))
	}
	if notes := c2.notices(now); len(notes) != 1 || !strings.Contains(notes[0].Line, "3 log lines were dropped") {
		t.Fatalf("queue notices %+v", notes)
	}
}

func TestCollectorForgetsGoneInstances(t *testing.T) {
	st := memstore.New()
	f := newFixture(t, st, "org_a")
	now := time.Unix(5000, 0).UTC()
	c := New(st, &fakeSource{}, nil, Config{Now: func() time.Time { return now }})
	c.cursors["ins_gone"] = now
	c.cursors[f.inst.ID] = now
	ctx, cancel := context.WithCancel(context.Background())
	c.scan(ctx)
	cancel()
	c.wg.Wait()
	if _, ok := c.cursors["ins_gone"]; ok {
		t.Fatal("cursor of a gone instance kept")
	}
	if _, ok := c.cursors[f.inst.ID]; !ok {
		t.Fatal("cursor of a live instance dropped")
	}
}

func TestSearchByteAndTimeCaps(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, memstore.New(), "org_a")
	os := f.st.Org(f.org)
	base := time.Unix(10_000, 0).UTC()
	var lines []core.RuntimeLogLine
	for i := range 3000 {
		lines = append(lines, f.line(base.Add(time.Duration(i)*time.Millisecond), false, strings.Repeat("n", 1000)))
	}
	if err := os.AppendRuntimeLogs(ctx, lines, base); err != nil {
		t.Fatal(err)
	}
	oldBytes := ScanBytes
	ScanBytes = 1500 * 1000
	t.Cleanup(func() { ScanBytes = oldBytes })
	q := f.query()
	q.Text = "needle"
	p, err := Search(ctx, os, q)
	if err != nil || !p.Partial || p.Next == "" || p.Scanned != 1500 {
		t.Fatalf("byte cap: scanned %d partial %v next %q err %v", p.Scanned, p.Partial, p.Next, err)
	}
	// The cursor continues right after the last examined line, to the end.
	q.Cursor = p.Next
	if p, _ = Search(ctx, os, q); p.Scanned != 1500 || p.Partial || p.Next != "" {
		t.Fatalf("continued: scanned %d partial %v next %q", p.Scanned, p.Partial, p.Next)
	}
	ScanBytes = oldBytes
	// Wall time: every clock read advances a second.
	oldNow := now
	tick := base
	now = func() time.Time { tick = tick.Add(time.Second); return tick }
	t.Cleanup(func() { now = oldNow })
	q.Cursor = ""
	p, _ = Search(ctx, os, q)
	if !p.Partial || p.Next == "" || p.Scanned >= 3000 {
		t.Fatalf("time cap: scanned %d partial %v", p.Scanned, p.Partial)
	}
}

func TestFoldIndexAllDoesNotAllocate(t *testing.T) {
	needle := []rune("timeout")
	line := strings.Repeat("Größe ÄRGER plain text without the word ", 100)
	if n := testing.AllocsPerRun(100, func() { foldIndexAll(line, needle) }); n != 0 {
		t.Fatalf("%v allocations per non-matching line", n)
	}
	if got := foldIndexAll("a TIMEOUT b timeout", needle); len(got) != 2 || got[0] != [2]int{2, 9} {
		t.Fatalf("matches %v", got)
	}
}

// liveSource follows like an agent: the test feeds lines, the stream ends on ctx or close.
type liveSource struct {
	feed chan core.LogLine
}

func (s *liveSource) ServiceLogs(ctx context.Context, _, _, _ string, _ core.LogOptions) (<-chan core.LogLine, error) {
	out := make(chan core.LogLine)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case l, ok := <-s.feed:
				if !ok {
					return
				}
				select {
				case out <- l:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out, nil
}

func runCollector(t *testing.T, c *Collector) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	return func() { cancel(); <-done }
}

func storedLines(t *testing.T, st *memstore.Store, f *fixture, want int) []string {
	t.Helper()
	var got []string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		p, err := Search(context.Background(), st.Org(f.org), f.query())
		if err != nil {
			t.Fatal(err)
		}
		got = got[:0]
		for _, it := range p.Items {
			got = append(got, it.Line)
		}
		if len(got) >= want {
			break
		}
	}
	return got
}

func TestCollectorKeepsLinesWithTheSameTimestamp(t *testing.T) {
	st := memstore.New()
	f := newFixture(t, st, "org_a")
	base := time.Unix(5000, 0).UTC()
	panicAt := base.Add(2 * time.Second)
	src := &fakeSource{lines: map[string][]core.LogLine{f.inst.ID: {
		{InstanceID: f.inst.ID, At: base.Add(time.Second), Line: "starting"},
		{InstanceID: f.inst.ID, At: panicAt, Stderr: true, Line: "thread 'main' panicked at src/main.rs:1:1:"},
		{InstanceID: f.inst.ID, At: panicAt, Stderr: true, Line: "ZO_ROOT_USER_PASSWORD is too weak"},
		{InstanceID: f.inst.ID, At: panicAt, Stderr: true, Line: "note: run with RUST_BACKTRACE=1"},
	}}}
	c := New(st, src, nil, Config{Scan: 10 * time.Millisecond, Flush: 10 * time.Millisecond, Now: func() time.Time { return base }})
	stop := runCollector(t, c)
	got := storedLines(t, st, f, 4)
	stop()
	if len(got) != 4 {
		t.Fatalf("stored %q, want the panic lines too", got)
	}
}

func TestCollectorDrainsStreamOfInstanceThatLeftLive(t *testing.T) {
	st := memstore.New()
	f := newFixture(t, st, "org_a")
	base := time.Unix(5000, 0).UTC()
	src := &liveSource{feed: make(chan core.LogLine)}
	c := New(st, src, nil, Config{Scan: 10 * time.Millisecond, Flush: 10 * time.Millisecond, Now: func() time.Time { return base }})
	stop := runCollector(t, c)
	defer stop()
	feed := func(l core.LogLine) {
		select {
		case src.feed <- l:
		case <-time.After(2 * time.Second):
			t.Fatal("the stream was cancelled before the line was read")
		}
	}
	feed(core.LogLine{InstanceID: f.inst.ID, At: base.Add(time.Second), Line: "starting"})
	// The container crashes: the orchestrator marks the instance failed before the agent has
	// delivered the last lines.
	f.inst.State = core.InstanceFailed
	if err := st.Org(f.org).UpdateInstance(context.Background(), f.inst); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // several scans
	feed(core.LogLine{InstanceID: f.inst.ID, At: base.Add(2 * time.Second), Stderr: true, Line: "panicked: password is too weak"})
	close(src.feed)
	got := storedLines(t, st, f, 2)
	if len(got) != 2 {
		t.Fatalf("stored %q, want the last line written before the exit", got)
	}
}
