package eastwest

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// On Podman the forwarded-traffic chains live in the mangle table, whose FORWARD runs before
// the filter table netavark writes its accepts to; the INPUT chains stay in filter.
func TestIsolatorMangleHook(t *testing.T) {
	fe := &fakeExec{fail: func(c string) bool { return strings.Contains(c, " -C ") }}
	iso := &Isolator{Exec: fe, Table: "mangle", Hook: "FORWARD"}
	if v6, err := iso.Apply(context.Background(), ruleInput()); err != nil || v6 != nil {
		t.Fatal(err, v6)
	}
	want := []string{
		"iptables -w 5 -t mangle -n -L FORWARD",
		"iptables-restore -w 5 --noflush",
		"iptables -w 5 -t mangle -C FORWARD -j BERTH-ISOLATION",
		"iptables -w 5 -t mangle -I FORWARD 1 -j BERTH-ISOLATION",
		"iptables -w 5 -C INPUT -j BERTH-ISOLATION-INPUT",
		"iptables -w 5 -I INPUT 1 -j BERTH-ISOLATION-INPUT",
		"iptables -w 5 -t mangle -C FORWARD -j BERTH-EXTERNAL",
		"iptables -w 5 -t mangle -I FORWARD 1 -j BERTH-EXTERNAL",
		"iptables -w 5 -C INPUT -j BERTH-EXTERNAL-INPUT",
		"iptables -w 5 -I INPUT 1 -j BERTH-EXTERNAL-INPUT",
	}
	got := fe.calls[:len(want)]
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s", strings.Join(fe.calls, "\n"))
	}
	for _, c := range fe.calls {
		if strings.Contains(c, "DOCKER-USER") {
			t.Fatalf("Docker's chain used on Podman: %s", c)
		}
	}

	// Every rule the filter rendering has is still there, in the table it belongs to.
	for _, fam := range []int{4, 6} {
		plain, err := Render(ruleInput(), fam)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := moveChains(plain, "mangle", forwardChains...)
		if err != nil {
			t.Fatal(err)
		}
		filter, mangle, ok := strings.Cut(string(doc), "COMMIT\n*mangle\n")
		if !ok || !strings.HasPrefix(filter, "*filter\n") || !strings.HasSuffix(mangle, "COMMIT\n") {
			t.Fatalf("tables:\n%s", doc)
		}
		n := 0
		for _, line := range strings.Split(strings.TrimSpace(string(plain)), "\n") {
			f := strings.Fields(line)
			if len(f) < 2 || (f[0] != "-A" && !strings.HasPrefix(f[0], ":")) {
				continue
			}
			chain := strings.TrimPrefix(f[0], ":")
			if f[0] == "-A" {
				chain = f[1]
			}
			forward := slices.Contains(forwardChains, chain)
			in, out := filter, mangle
			if forward {
				in, out = mangle, filter
			}
			if !strings.Contains(in, line+"\n") || strings.Contains(out, line+"\n") {
				t.Fatalf("family %d: %q is in the wrong table", fam, line)
			}
			if forward && f[0] == "-A" {
				n++
			}
		}
		if n == 0 {
			t.Fatal("no forward rules rendered")
		}
	}
}

// A forward chain that jumped to another chain, or a filter rule that jumped to a moved one,
// would break silently across tables: both are refused.
func TestMoveChainsRefusesCrossTableJumps(t *testing.T) {
	for _, doc := range []string{
		"*filter\n:A - [0:0]\n:B - [0:0]\n-A A -j B\nCOMMIT\n",
		"*filter\n:A - [0:0]\n-A A -j DNAT --to-destination 1.2.3.4\nCOMMIT\n",
		"*filter\n:A - [0:0]\n:B - [0:0]\n-A B -j A\nCOMMIT\n",
		"*nat\nCOMMIT\n",
	} {
		if _, err := moveChains([]byte(doc), "mangle", "A"); err == nil {
			t.Errorf("accepted:\n%s", doc)
		}
	}
	out, err := moveChains([]byte("*filter\n:A - [0:0]\n:B - [0:0]\n-A A -i x -j DROP\n-A B -j RETURN\nCOMMIT\n*nat\n:N - [0:0]\nCOMMIT\n"), "mangle", "A")
	want := "*filter\n:B - [0:0]\n-A B -j RETURN\nCOMMIT\n*mangle\n:A - [0:0]\n-A A -i x -j DROP\nCOMMIT\n*nat\n:N - [0:0]\nCOMMIT\n"
	if err != nil || string(out) != want {
		t.Fatalf("%v\n%s", err, out)
	}
}

// Docker keeps the filter table's DOCKER-USER with the commands it always ran.
func TestIsolatorDockerHookUnchanged(t *testing.T) {
	fe := &fakeExec{}
	if _, err := (&Isolator{Exec: fe, Table: "filter", Hook: "DOCKER-USER"}).Apply(context.Background(), ruleInput()); err != nil {
		t.Fatal(err)
	}
	for _, c := range fe.calls {
		if strings.Contains(c, " -t ") || strings.Contains(c, "FORWARD") {
			t.Fatalf("unexpected command for Docker: %s", c)
		}
	}
	if strings.Contains(string(fe.stdin["iptables-restore"]), "*mangle") {
		t.Fatal("Docker's rules moved to mangle")
	}
}
