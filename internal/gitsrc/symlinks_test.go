package gitsrc

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"path"
	"strings"
	"testing"
	"time"
)

// Shapes from the 2026-10-26 round-2 review that took minutes with the per-component
// strings.Join resolver. Each must finish fast with a clear error.
func TestCheckSymlinksPathologicalShapesAreFast(t *testing.T) {
	long := map[string]string{}
	target := strings.TrimSuffix(strings.Repeat("x/", 2047), "/")
	for i := 0; i < maxSymlinks; i++ {
		long[fmt.Sprintf("l%d", i)] = target
	}

	chain := map[string]string{}
	seg := strings.Repeat("x/", 1000)
	name := "s"
	for i := 0; i <= 40; i++ {
		chain[name] = seg + "s"
		dir := ""
		if j := strings.LastIndex(name, "/"); j >= 0 {
			dir = name[:j+1]
		}
		name = dir + seg + "s"
	}

	// Within the per-link limits, but together over the tree budget.
	wide := map[string]string{}
	t255 := strings.TrimSuffix(strings.Repeat("y/", maxSymlinkComponents-1), "/")
	for i := 0; i < maxSymlinks; i++ {
		wide[fmt.Sprintf("d%d/l", i)] = t255
	}

	// A deep chain of links that each cross the next one: memoized, so cheap and accepted.
	deep := map[string]string{"c0": strings.TrimSuffix(strings.Repeat("z/", 200), "/")}
	for i := 1; i < maxSymlinkHops; i++ {
		deep[fmt.Sprintf("c%d", i)] = fmt.Sprintf("c%d/%s", i-1, strings.TrimSuffix(strings.Repeat("w/../", 100), "/"))
	}
	for i := 0; i < 5000; i++ {
		deep[fmt.Sprintf("u%d", i)] = fmt.Sprintf("c%d/q", maxSymlinkHops-1)
	}

	tests := []struct {
		name  string
		links map[string]string
		want  error
	}{
		{"10,000 links of 2047 components", long, errTooLarge},
		{"41-link chain of 1000-component targets", chain, errTooLarge},
		{"10,000 links of 255 components", wide, errBudget},
		{"5,000 links through a 40-link chain", deep, nil},
	}
	for _, tt := range tests {
		start := time.Now()
		err := checkSymlinks(context.Background(), tt.links)
		if d := time.Since(start); d > time.Second {
			t.Errorf("%s: took %v", tt.name, d)
		}
		if tt.want == nil {
			if err != nil {
				t.Errorf("%s: %v", tt.name, err)
			}
			continue
		}
		if !errors.Is(err, ErrPathEscape) || !strings.Contains(err.Error(), tt.want.Error()) {
			t.Errorf("%s: err = %v, want ErrPathEscape with %q", tt.name, err, tt.want)
		}
	}
}

func TestCheckSymlinksHonoursContext(t *testing.T) {
	links := map[string]string{}
	t255 := strings.TrimSuffix(strings.Repeat("y/", maxSymlinkComponents-1), "/")
	for i := 0; i < maxSymlinks; i++ {
		links[fmt.Sprintf("d%d/l", i)] = t255
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := checkSymlinks(ctx, links); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestSymlinkHopLimit(t *testing.T) {
	links := map[string]string{}
	for i := 0; i < 41; i++ {
		links[fmt.Sprintf("h%d", i)] = fmt.Sprintf("h%d", i+1)
	}
	links["h41"] = "."
	if err := checkSymlinks(context.Background(), links); err == nil || !strings.Contains(err.Error(), errTooMany.Error()) {
		t.Fatalf("42-link chain: %v", err)
	}
	delete(links, "h0")
	if err := checkSymlinks(context.Background(), links); err != nil {
		t.Fatalf("41-link chain (40 hops): %v", err)
	}
}

// referenceWithin is the previous resolver (quadratic, but simple): the new one must agree.
func referenceWithin(links map[string]string, name, target string) bool {
	if target == "" || strings.HasPrefix(target, "/") || strings.ContainsRune(target, 0) {
		return false
	}
	var stack []string
	if d := path.Dir(name); d != "." {
		stack = strings.Split(d, "/")
	}
	rest := strings.Split(target, "/")
	hops := 0
	for len(rest) > 0 {
		c := rest[0]
		rest = rest[1:]
		switch c {
		case "", ".":
			continue
		case "..":
			if len(stack) == 0 {
				return false
			}
			stack = stack[:len(stack)-1]
			continue
		}
		cand := strings.Join(append(append([]string(nil), stack...), c), "/")
		t, ok := links[cand]
		if !ok {
			stack = append(stack, c)
			continue
		}
		hops++
		if hops > maxSymlinkHops || t == "" || strings.HasPrefix(t, "/") || strings.ContainsRune(t, 0) {
			return false
		}
		rest = append(strings.Split(t, "/"), rest...)
	}
	return true
}

func TestSymlinkResolverMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	names := []string{"l1", "l2", "a/l1", "a/l3", "a/b/l2", "c/l4"}
	parts := []string{"..", ".", "a", "b", "c", "l1", "l2", "l3", "l4", "x", ""}
	for iter := 0; iter < 20000; iter++ {
		links := map[string]string{}
		for _, n := range names {
			if rng.Intn(2) == 0 {
				continue
			}
			k := 1 + rng.Intn(6)
			var p []string
			for j := 0; j < k; j++ {
				p = append(p, parts[rng.Intn(len(parts))])
			}
			links[n] = strings.Join(p, "/")
		}
		for n, tg := range links {
			want := referenceWithin(links, n, tg)
			if got := symlinkWithin(links, n, tg); got != want {
				t.Fatalf("%v: %s: got %v, reference %v", links, n, got, want)
			}
		}
	}
}
