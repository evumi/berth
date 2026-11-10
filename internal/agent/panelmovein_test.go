package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

func TestPanelMoveInFetchesTheVerifiedProgramAndStartsItsOwnUnit(t *testing.T) {
	program := []byte("#!/bin/true\nthe panel program")
	sum := sha256.Sum256(program)
	want := hex.EncodeToString(sum[:])
	token := strings.Repeat("t", 43)
	var bearers []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearers = append(bearers, r.Header.Get("Authorization"))
		if r.URL.Path != "/api/v1/panel-move/binary" || r.Header.Get("Authorization") != "Bearer "+moveBearer(token) {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(program)
	}))
	defer srv.Close()
	dir := t.TempDir()
	var ran [][]string
	p := &panelMover{dataDir: dir, bin: filepath.Join(dir, "opt", "berth-panel"), root: func() bool { return true }, client: srv.Client(), retry: 3 * time.Second,
		run: func(_ context.Context, name string, args ...string) error {
			ran = append(ran, append([]string{name}, args...))
			return nil
		}}
	ctx := context.Background()

	// Not root on the host, a bad digest, a public http address, a short token: nothing runs.
	notRoot := *p
	notRoot.root = func() bool { return false }
	for name, tc := range map[string]struct {
		p  *panelMover
		in *agentpb.PanelMoveIn
	}{
		"not root":     {&notRoot, &agentpb.PanelMoveIn{From: []string{srv.URL}, Token: token, BinarySha256: want}},
		"wrong digest": {p, &agentpb.PanelMoveIn{From: []string{srv.URL}, Token: token, BinarySha256: strings.Repeat("0", 64)}},
		"public http":  {p, &agentpb.PanelMoveIn{From: []string{"http://203.0.113.9:7000"}, Token: token, BinarySha256: want}},
		"http by name": {p, &agentpb.PanelMoveIn{From: []string{"http://panel.example.com"}, Token: token, BinarySha256: want}},
		"with a path":  {p, &agentpb.PanelMoveIn{From: []string{srv.URL + "/x"}, Token: token, BinarySha256: want}},
		"short token":  {p, &agentpb.PanelMoveIn{From: []string{srv.URL}, Token: "short", BinarySha256: want}},
		"no address":   {p, &agentpb.PanelMoveIn{Token: token, BinarySha256: want}},
	} {
		if err := tc.p.handle(ctx, tc.in); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), token) {
			t.Errorf("%s: the error carries the token", name)
		}
	}
	if len(ran) != 0 {
		t.Fatalf("a refused command ran %v", ran)
	}
	if _, err := os.Stat(p.bin); !os.IsNotExist(err) {
		t.Fatal("a program with the wrong digest was installed")
	}

	// A dead first address is skipped; the program is installed only with the right digest.
	if err := p.handle(ctx, &agentpb.PanelMoveIn{From: []string{"http://127.0.0.1:1", srv.URL}, Token: token, BinarySha256: strings.ToUpper(want)}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(p.bin)
	if err != nil || string(got) != string(program) {
		t.Fatalf("installed program %q %v", got, err)
	}
	if st, _ := os.Stat(p.bin); st.Mode().Perm() != 0o755 {
		t.Fatalf("program mode %v", st.Mode())
	}
	tok, _ := os.ReadFile(filepath.Join(dir, panelMoveToken))
	if st, _ := os.Stat(filepath.Join(dir, panelMoveToken)); strings.TrimSpace(string(tok)) != token || st.Mode().Perm() != 0o600 {
		t.Fatalf("token file %q %v", tok, st.Mode())
	}
	// Its own transient unit, by argv: the token is in a file, never on the command line.
	last := ran[len(ran)-1]
	line := strings.Join(last, " ")
	if last[0] != "systemd-run" || !strings.Contains(line, "--unit "+panelMoveUnit) || !strings.Contains(line, p.bin+" move-in --auto") ||
		!strings.Contains(line, "--token-file "+filepath.Join(dir, panelMoveToken)) || !strings.Contains(line, "--from "+srv.URL) || strings.Contains(line, token) {
		t.Fatalf("started with %v", last)
	}
	for _, b := range bearers {
		if strings.Contains(b, token) {
			t.Fatal("the token itself was sent to the old panel")
		}
	}

	// The addresses are kept for a restart of this node.
	if from, _ := os.ReadFile(filepath.Join(dir, panelMoveFrom)); strings.TrimSpace(string(from)) != "http://127.0.0.1:1\n"+srv.URL {
		t.Fatalf("kept addresses %q", from)
	}

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// Progress is the file the move-in keeps, with whether its unit still runs: a standby
	// keeps answering after the unit is gone, and the panel must not switch to such a node.
	active := true
	p.run = func(_ context.Context, name string, args ...string) error {
		ran = append(ran, append([]string{name}, args...))
		if name == "systemctl" && args[0] == "is-active" && !active {
			return os.ErrNotExist
		}
		return nil
	}
	must(os.WriteFile(p.statusPath(), []byte(`{"step":"waiting"}`), 0o600))
	if got := string(p.status(ctx)); !strings.Contains(got, `"step":"waiting"`) || !strings.Contains(got, `"running":true`) {
		t.Fatalf("status %s", got)
	}
	active = false
	if got := string(p.status(ctx)); !strings.Contains(got, `"running":false`) {
		t.Fatalf("status of a node whose move-in is gone: %s", got)
	}
	// After a restart of the node the agent starts the move-in again, with what it kept.
	ran = nil
	p.resume(ctx)
	if line := strings.Join(ran[len(ran)-1], " "); ran[len(ran)-1][0] != "systemd-run" || !strings.Contains(line, "--from "+srv.URL) || strings.Contains(line, token) {
		t.Fatalf("resume ran %v", ran)
	}
	// Not when it still runs, and not once the panel is here or the move-in gave up.
	active = true
	ran = nil
	p.resume(ctx)
	for _, step := range []string{"active", "failed"} {
		active = false
		must(os.WriteFile(p.statusPath(), []byte(`{"step":"`+step+`"}`), 0o600))
		p.resume(ctx)
	}
	for _, r := range ran {
		if r[0] == "systemd-run" {
			t.Fatalf("resume started a move-in it must not: %v", ran)
		}
	}

	// Cancelling removes what the move-in recorded as its own: the environment file with the
	// panel's secrets, the standby's copy of the database, the token. Nothing else.
	p.fsRoot = filepath.Join(dir, "root")
	env, standby, other := filepath.Join(p.fsRoot, "etc/berth/panel.env"), filepath.Join(p.fsRoot, "var/lib/berth/panel-standby/berth.db"), filepath.Join(p.fsRoot, "etc/berth/agent.env")
	for _, f := range []string{env, standby, other} {
		must(os.MkdirAll(filepath.Dir(f), 0o700))
		must(os.WriteFile(f, []byte("x"), 0o600))
	}
	must(os.WriteFile(p.statusPath(), []byte(`{"step":"waiting"}`), 0o600))
	must(os.WriteFile(p.statusPath()+".files", []byte("/etc/berth/panel.env\n/var/lib/berth/panel-standby\n/\n/etc\nrelative/path\n"), 0o600))
	// The move-in ran an image registry here and copied images into it.
	must(os.MkdirAll(p.statusPath()+".registry", 0o700))
	ran = nil
	must(p.handle(ctx, &agentpb.PanelMoveIn{Cancel: true}))
	undo := false
	for _, r := range ran {
		undo = undo || strings.Join(r, " ") == p.bin+" move-in --undo-registry --status-file "+p.statusPath()
	}
	if !undo {
		t.Fatalf("the cancel left the registry the move-in started: %v", ran)
	}
	for _, gone := range []string{env, filepath.Dir(standby), filepath.Join(dir, panelMoveToken), filepath.Join(dir, panelMoveFrom), p.statusPath(), p.statusPath() + ".files"} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("%s outlived the cancel", gone)
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("the cancel removed a file the move-in did not write")
	}
	if _, err := os.Stat(filepath.Join(p.fsRoot, "etc")); err != nil {
		t.Fatal("the cancel removed a top-level directory named in the record")
	}
	joined := ""
	for _, r := range ran {
		joined += strings.Join(r, " ") + "; "
	}
	if !strings.Contains(joined, "systemctl stop "+panelMoveUnit+".service") || !strings.Contains(joined, "systemctl disable --now berth-panel.service") {
		t.Fatalf("cancel ran %s", joined)
	}
	// A node that was never a move's target has no record: its panel service is not touched,
	// and neither is a registry (the panel's own, if this node is the panel).
	must(os.RemoveAll(p.statusPath() + ".registry"))
	ran = nil
	must(p.handle(ctx, &agentpb.PanelMoveIn{Cancel: true}))
	for _, r := range ran {
		if strings.Contains(strings.Join(r, " "), "berth-panel.service") || strings.Contains(strings.Join(r, " "), "undo-registry") {
			t.Fatalf("a cancel without a record touched the panel service: %v", ran)
		}
	}
	// Once the final snapshot is restored here this node is the panel: nothing is undone.
	for _, step := range []string{"restore", "active"} {
		must(os.WriteFile(p.statusPath(), []byte(`{"step":"`+step+`"}`), 0o600))
		ran = nil
		if err := p.handle(ctx, &agentpb.PanelMoveIn{Cancel: true}); err == nil || len(ran) != 0 {
			t.Fatalf("a cancel stopped the panel that moved here (%s): %v %v", step, err, ran)
		}
	}
}

// Taking Headscale along: the agent runs the panel's own program as root, by argv, and only
// when the program on this node is the one the panel runs.
func TestPanelMoveHeadscaleRunsOnlyThePanelsOwnProgram(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	bin := filepath.Join(dir, "berth-panel")
	program := []byte("the panel program")
	if err := os.WriteFile(bin, program, 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(program)
	want := hex.EncodeToString(sum[:])
	var ran [][]string
	p := &panelMover{dataDir: dir, bin: bin, root: func() bool { return true },
		output: func(_ context.Context, name string, args ...string) ([]byte, error) {
			ran = append(ran, append([]string{name}, args...))
			return []byte(`{"found":true}`), nil
		}}
	ok := &agentpb.PanelMoveHeadscale{Op: "stop", DataDir: "/var/lib/berth/panel", Container: "berth-headscale", BinarySha256: want}
	out, err := p.headscale(ctx, ok)
	if err != nil || string(out) != `{"found":true}` {
		t.Fatalf("%s %v", out, err)
	}
	if got := strings.Join(ran[0], " "); got != bin+" move-headscale --op stop --data-dir /var/lib/berth/panel --container berth-headscale" {
		t.Fatalf("ran %q", got)
	}
	ran = nil
	notRoot := *p
	notRoot.root = func() bool { return false }
	missing := *p
	missing.bin = filepath.Join(dir, "nothing-here")
	for name, tc := range map[string]struct {
		p  *panelMover
		in *agentpb.PanelMoveHeadscale
	}{
		"not root":          {&notRoot, ok},
		"no program":        {&missing, ok},
		"another program":   {p, &agentpb.PanelMoveHeadscale{Op: "stop", DataDir: "/d", Container: "berth-headscale", BinarySha256: strings.Repeat("0", 64)}},
		"unknown operation": {p, &agentpb.PanelMoveHeadscale{Op: "remove", DataDir: "/d", Container: "berth-headscale", BinarySha256: want}},
		"relative path":     {p, &agentpb.PanelMoveHeadscale{Op: "stop", DataDir: "d", Container: "berth-headscale", BinarySha256: want}},
		"path with dots":    {p, &agentpb.PanelMoveHeadscale{Op: "stop", DataDir: "/d/../etc", Container: "berth-headscale", BinarySha256: want}},
		"a flag as a name":  {p, &agentpb.PanelMoveHeadscale{Op: "stop", DataDir: "/d", Container: "--privileged", BinarySha256: want}},
		"a name with space": {p, &agentpb.PanelMoveHeadscale{Op: "stop", DataDir: "/d", Container: "a b", BinarySha256: want}},
	} {
		if _, err := tc.p.headscale(ctx, tc.in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if len(ran) != 0 {
		t.Fatalf("a refused command ran %v", ran)
	}
}

// A move given up after the switch: the Headscale that came to this node is removed before
// anything else, by the panel program that put it here. If it cannot be removed the cancel is
// refused: the old machine starts its Headscale again on this node's answer.
func TestPanelMoveCancelRemovesTheHeadscaleThatMovedHere(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	var ran []string
	var fail error
	p := &panelMover{dataDir: dir, bin: "/opt/berth/berth-panel", root: func() bool { return true },
		run: func(_ context.Context, name string, args ...string) error {
			ran = append(ran, name+" "+strings.Join(args, " "))
			if strings.Contains(strings.Join(args, " "), "--undo-headscale") {
				return fail
			}
			return nil
		}}
	record := p.statusPath() + ".headscale"
	write := func() {
		for _, f := range []string{record, filepath.Join(dir, panelMoveToken), p.statusPath()} {
			if err := os.WriteFile(f, []byte(`{"step":"failed","move_id":"pmv_1"}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	write()
	fail = context.DeadlineExceeded
	if err := p.handle(ctx, &agentpb.PanelMoveIn{Cancel: true}); err == nil || !strings.Contains(err.Error(), "could not be removed") {
		t.Fatalf("cancel when Headscale cannot be removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, panelMoveToken)); err != nil {
		t.Fatal("a refused cancel removed the move's files")
	}
	fail, ran = nil, nil
	if err := p.handle(ctx, &agentpb.PanelMoveIn{Cancel: true}); err != nil {
		t.Fatal(err)
	}
	want := "/opt/berth/berth-panel move-in --undo-headscale --status-file " + p.statusPath()
	if len(ran) < 2 || !strings.HasPrefix(ran[0], "systemctl stop") || ran[1] != want {
		t.Fatalf("ran %v", ran)
	}
	// A node the move put no Headscale on is not asked to remove one.
	ran = nil
	_ = os.Remove(record)
	if err := p.handle(ctx, &agentpb.PanelMoveIn{Cancel: true}); err != nil {
		t.Fatal(err)
	}
	for _, r := range ran {
		if strings.Contains(r, "--undo-headscale") {
			t.Fatalf("ran %v", ran)
		}
	}
	if !strings.Contains(cancelAck, `"headscale_removed":true`) {
		t.Fatal("the cancel's answer does not say that Headscale is gone")
	}
}
