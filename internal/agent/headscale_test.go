package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

type headscaleHost struct {
	*headscaleOps
	ran    [][]string
	active bool
	named  string
	input  string // what the program read
	sum    string
}

func newHeadscaleHost(t *testing.T) *headscaleHost {
	t.Helper()
	dir := t.TempDir()
	h := &headscaleHost{}
	p := &panelMover{dataDir: dir, bin: filepath.Join(dir, "berth-panel"), root: func() bool { return true },
		run: func(_ context.Context, name string, args ...string) error {
			h.ran = append(h.ran, append([]string{name}, args...))
			if slices.Contains(args, "is-active") && !h.active {
				return errors.New("inactive")
			}
			return nil
		},
		output: func(_ context.Context, name string, args ...string) ([]byte, error) {
			h.ran = append(h.ran, append([]string{name}, args...))
			if i := slices.Index(args, "--input"); i > 0 {
				b, _ := os.ReadFile(args[i+1])
				h.input = string(b)
			}
			return []byte(`{"ok":true}`), nil
		}}
	program := []byte("the panel program")
	if err := os.WriteFile(p.bin, program, 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(program)
	h.sum = hex.EncodeToString(sum[:])
	h.headscaleOps = newHeadscaleOps(p, func(c string) { h.named = c })
	h.dir = filepath.Join(dir, "ops")
	h.env = func(string) string { return "" }
	return h
}

func (h *headscaleHost) last() string { return strings.Join(h.ran[len(h.ran)-1], " ") }

func (h *headscaleHost) leftovers(t *testing.T) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(h.dir, "input-*"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestHeadscaleCommandsRefused(t *testing.T) {
	h := newHeadscaleHost(t)
	ok := func() *agentpb.PanelHeadscale {
		return &agentpb.PanelHeadscale{Op: "upgrade", Container: "berth-headscale", BinarySha256: h.sum}
	}
	for name, f := range map[string]func(*agentpb.PanelHeadscale){
		"unknown op":       func(c *agentpb.PanelHeadscale) { c.Op = "--op" },
		"option as name":   func(c *agentpb.PanelHeadscale) { c.Container = "--privileged" },
		"other program":    func(c *agentpb.PanelHeadscale) { c.BinarySha256 = strings.Repeat("0", 64) },
		"no digest":        func(c *agentpb.PanelHeadscale) { c.BinarySha256 = "" },
		"too large":        func(c *agentpb.PanelHeadscale) { c.Input = make([]byte, 1<<20+1) },
		"other (describe)": func(c *agentpb.PanelHeadscale) { c.Op, c.BinarySha256 = "describe", strings.Repeat("0", 64) },
	} {
		c := ok()
		f(c)
		if _, err := h.handle(context.Background(), c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	h.active = true
	if _, err := h.handle(context.Background(), ok()); err == nil {
		t.Error("accepted while another runs")
	}
	h.root = func() bool { return false }
	if _, err := h.handle(context.Background(), ok()); err == nil {
		t.Error("accepted without root")
	}
	for _, r := range h.ran {
		if r[0] != "systemctl" {
			t.Fatalf("a refused command ran %v", r)
		}
	}
	if l := h.leftovers(t); len(l) != 0 {
		t.Fatalf("left %v", l)
	}
}

func TestHeadscaleOperationRunsAsItsOwnUnit(t *testing.T) {
	h := newHeadscaleHost(t)
	secret := `{"key_pem":"PRIVATE"}`
	if _, err := h.handle(context.Background(), &agentpb.PanelHeadscale{Op: "cert", Container: "hs", BinarySha256: h.sum, Input: []byte(secret)}); err != nil {
		t.Fatal(err)
	}
	line := h.last()
	copied := filepath.Join(h.dir, "berth-panel")
	if !strings.HasPrefix(line, "systemd-run --unit berth-headscale-op") || !strings.Contains(line, "-- "+copied+" headscale --op cert --container hs --input ") || strings.Contains(line, "PRIVATE") {
		t.Fatalf("started with %s", line)
	}
	if b, err := os.ReadFile(copied); err != nil || string(b) != "the panel program" {
		t.Fatalf("%q %v", b, err)
	}
	l := h.leftovers(t)
	if len(l) != 1 {
		t.Fatalf("the unit has no input: %v", l)
	}
	if st, _ := os.Stat(l[0]); st.Mode().Perm() != 0o600 {
		t.Fatalf("input mode %v", st.Mode())
	}
	if st, _ := os.Stat(h.dir); st.Mode().Perm() != 0o700 {
		t.Fatalf("directory mode %v", st.Mode())
	}
	if h.named != "hs" {
		t.Fatalf("the memory report was told %q", h.named)
	}
}

func TestHeadscaleAnsweredCommand(t *testing.T) {
	h := newHeadscaleHost(t)
	out, err := h.handle(context.Background(), &agentpb.PanelHeadscale{Op: "apikey", Container: "hs", BinarySha256: h.sum, Input: []byte(`{"fingerprint":"x"}`)})
	if err != nil || string(out) != `{"ok":true}` || h.input != `{"fingerprint":"x"}` {
		t.Fatalf("%s %v, input %q", out, err, h.input)
	}
	if l := h.leftovers(t); len(l) != 0 {
		t.Fatalf("left %v", l)
	}
}

func TestHeadscaleResume(t *testing.T) {
	for _, tt := range []struct {
		name            string
		journal         string
		program, active bool
		want            bool
	}{
		{"never used", "", false, false, false},
		{"finished", `{"state":"done"}`, true, false, false},
		{"interrupted", `{"state":"running"}`, true, false, true},
		{"still running", `{"state":"running"}`, true, true, false},
		{"without its program", `{"state":"running"}`, false, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHeadscaleHost(t)
			h.active = tt.active
			if err := h.privateDir(); err != nil {
				t.Fatal(err)
			}
			if tt.journal != "" {
				if err := os.WriteFile(filepath.Join(h.dir, "op.json"), []byte(tt.journal), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tt.program {
				if err := os.WriteFile(filepath.Join(h.dir, "berth-panel"), []byte("x"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			h.resume(context.Background())
			got := len(h.ran) > 0 && strings.Contains(h.last(), "systemd-run") && strings.HasSuffix(h.last(), "headscale --op recover")
			if got != tt.want {
				t.Fatalf("ran %v", h.ran)
			}
		})
	}
}

// The panel's user owns the installed program: what runs as root is the checked copy, and it is
// read again only when it changed.
func TestHeadscaleRunsTheCheckedCopy(t *testing.T) {
	h := newHeadscaleHost(t)
	ask := func() error {
		_, err := h.handle(context.Background(), &agentpb.PanelHeadscale{Op: "status", Container: "hs", BinarySha256: strings.ToUpper(h.sum)})
		return err
	}
	if err := ask(); err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(h.dir, "berth-panel")
	if !strings.HasPrefix(h.last(), copied+" headscale --op status") {
		t.Fatalf("ran %s", h.last())
	}
	if err := os.WriteFile(h.bin, []byte("something else"), 0o755); err != nil {
		t.Fatal(err)
	}
	have := h.have
	if err := ask(); err != nil {
		t.Fatalf("the checked copy is still good: %v", err)
	}
	if h.have != have {
		t.Fatal("the unchanged copy was read again")
	}
	if err := os.WriteFile(copied, []byte("damaged"), 0o700); err != nil {
		t.Fatal(err)
	}
	n := len(h.ran)
	if err := ask(); err == nil || len(h.ran) != n {
		t.Fatalf("ran a program that is not the panel's: %v", err)
	}
}

func TestHeadscaleUnitGetsTheEngine(t *testing.T) {
	h := newHeadscaleHost(t)
	h.env = func(k string) string {
		return map[string]string{"DOCKER_HOST": "unix:///run/other.sock", "SECRET": "x"}[k]
	}
	if _, err := h.handle(context.Background(), &agentpb.PanelHeadscale{Op: "restart", Container: "hs", BinarySha256: h.sum}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.last(), " --setenv=DOCKER_HOST=unix:///run/other.sock -- ") || strings.Count(h.last(), "--setenv") != 1 {
		t.Fatalf("started with %s", h.last())
	}
}

func TestHeadscaleResumeDropsLeftovers(t *testing.T) {
	h := newHeadscaleHost(t)
	if err := h.privateDir(); err != nil {
		t.Fatal(err)
	}
	old, fresh, half := filepath.Join(h.dir, "input-1.json"), filepath.Join(h.dir, "input-2.json"), filepath.Join(h.dir, ".berth-panel-1")
	for _, f := range []string{old, fresh, half} {
		if err := os.WriteFile(f, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before := h.began.Add(-time.Minute)
	for _, f := range []string{old, half} {
		if err := os.Chtimes(f, before, before); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(fresh, h.began.Add(time.Minute), h.began.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	h.active = true
	h.resume(context.Background())
	if l := h.leftovers(t); len(l) != 2 {
		t.Fatalf("a running operation lost its input: %v", l)
	}
	h.active = false
	h.resume(context.Background())
	if l := h.leftovers(t); len(l) != 1 || l[0] != fresh {
		t.Fatalf("left %v", l)
	}
	if _, err := os.Stat(half); !os.IsNotExist(err) {
		t.Fatal("half a copy of the program was left")
	}
}
