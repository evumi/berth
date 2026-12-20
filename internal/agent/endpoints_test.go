package agent

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/evumi/berth/internal/agentpb"
)

func hostPorts(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("10.0.0.%d:%d", i+1, 7000+i)
	}
	return out
}

func TestValidPanelEndpoints(t *testing.T) {
	tests := []struct {
		name    string
		addrs   []string
		want    []string
		wantErr bool
	}{
		{name: "empty clears the list", addrs: nil, want: []string{}},
		{name: "keeps order", addrs: []string{"panel-b.example:7443", "10.0.0.5:7443"}, want: []string{"panel-b.example:7443", "10.0.0.5:7443"}},
		{name: "drops repeats keeping the first", addrs: []string{"a.example:1", "b.example:2", "a.example:1"}, want: []string{"a.example:1", "b.example:2"}},
		{name: "ipv6 literal", addrs: []string{"[2001:db8::1]:7443"}, want: []string{"[2001:db8::1]:7443"}},
		{name: "eight is the limit", addrs: hostPorts(8), want: hostPorts(8)},
		{name: "nine is too many", addrs: hostPorts(9), wantErr: true},
		{name: "no port", addrs: []string{"panel.example"}, wantErr: true},
		{name: "empty host", addrs: []string{":7443"}, wantErr: true},
		{name: "space in host", addrs: []string{"pa nel.example:7443"}, wantErr: true},
		{name: "tab in host", addrs: []string{"pa\tnel.example:7443"}, wantErr: true},
		{name: "port zero", addrs: []string{"panel.example:0"}, wantErr: true},
		{name: "port above 65535", addrs: []string{"panel.example:65536"}, wantErr: true},
		{name: "port not numeric", addrs: []string{"panel.example:https"}, wantErr: true},
		{name: "signed port", addrs: []string{"panel.example:+7443"}, wantErr: true},
		{name: "one bad entry rejects the list", addrs: []string{"a.example:1", "b.example"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := validPanelEndpoints(tt.addrs)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && !slices.Equal(got, tt.want) {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPanelEndpointsRoundTrip(t *testing.T) {
	const panel = "panel.example:7443"
	dir := t.TempDir()
	p, err := openPanelEndpoints(dir, panel)
	if err != nil {
		t.Fatal(err)
	}
	if got, _, _ := p.dialList(false); !slices.Equal(got, []string{panel}) {
		t.Fatalf("missing file: dial list %q", got)
	}

	if err := p.set([]string{"10.0.0.5:7443", panel}, ""); err != nil {
		t.Fatal(err)
	}
	want := []string{"10.0.0.5:7443", panel}
	if got, _, v := p.dialList(false); !slices.Equal(got, want) || v != 1 {
		t.Fatalf("after set: dial list %q version %d", got, v)
	}
	reopened, err := openPanelEndpoints(dir, panel)
	if err != nil {
		t.Fatal(err)
	}
	if got, _, _ := reopened.dialList(false); !slices.Equal(got, want) {
		t.Fatalf("reopened: dial list %q", got)
	}
	fi, err := os.Stat(filepath.Join(dir, panelEndpointsFile))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", fi.Mode().Perm())
	}

	if err := p.set(nil, ""); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := p.dialList(false); !slices.Equal(got, []string{panel}) {
		t.Fatalf("cleared: dial list %q", got)
	}
}

func TestPanelEndpointsRejectedSetKeepsFile(t *testing.T) {
	const panel = "panel.example:7443"
	dir := t.TempDir()
	p, err := openPanelEndpoints(dir, panel)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.set([]string{"10.0.0.5:7443"}, ""); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(p.path)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.set([]string{"10.0.0.6"}, ""); err == nil {
		t.Fatal("accepted an address without a port")
	}
	after, err := os.ReadFile(p.path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("file changed on rejected set:\n%s\n%s", before, after)
	}
	if got, _, v := p.dialList(false); !slices.Equal(got, []string{"10.0.0.5:7443", panel}) || v != 1 {
		t.Fatalf("rejected set changed the dial list: %q version %d", got, v)
	}
}

func TestOpenPanelEndpointsRejectsCorruptFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, panelEndpointsFile), []byte(`{"addrs":["nope"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openPanelEndpoints(dir, "panel.example:7443"); err == nil {
		t.Fatal("accepted a corrupt file")
	}
}

func TestPanelDialList(t *testing.T) {
	tests := []struct {
		name   string
		pushed []string
		want   []string
	}{
		{name: "none pushed", want: []string{"panel.example:7443"}},
		{name: "pushed first, panel address last", pushed: []string{"a.example:1", "b.example:2"}, want: []string{"a.example:1", "b.example:2", "panel.example:7443"}},
		{name: "panel address already pushed", pushed: []string{"a.example:1", "panel.example:7443"}, want: []string{"a.example:1", "panel.example:7443"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := panelDialList(tt.pushed, "panel.example:7443"); !slices.Equal(got, tt.want) {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNextPanelAddr(t *testing.T) {
	tests := []struct {
		name   string
		n, cur int
		lasted time.Duration
		want   int
	}{
		{name: "short session moves on", n: 3, cur: 0, lasted: 2 * time.Second, want: 1},
		{name: "wraps to the first", n: 3, cur: 2, lasted: 0, want: 0},
		{name: "a minute exactly moves on", n: 3, cur: 1, lasted: time.Minute, want: 2},
		{name: "long session keeps its address", n: 3, cur: 1, lasted: 2 * time.Minute, want: 1},
		{name: "single address", n: 1, cur: 0, lasted: 0, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := nextPanelAddr(tt.n, tt.cur, tt.lasted); got != tt.want {
				t.Fatalf("got %d, want %d", got, tt.want)
			}
		})
	}
}

func TestDispatchSetPanelEndpoints(t *testing.T) {
	const panel = "panel.example:7443"
	ctx := context.Background()
	s := newSink()
	d := newTestDispatcher(t, &fakeRuntime{}, s)
	p, err := openPanelEndpoints(t.TempDir(), panel)
	if err != nil {
		t.Fatal(err)
	}
	d.endpoints = p
	push := func(id string, addrs ...string) *agentpb.CommandResult {
		d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: id, Cmd: &agentpb.PanelMessage_PanelEndpoints{
			PanelEndpoints: &agentpb.SetPanelEndpoints{Addrs: addrs},
		}})
		return s.nextResult(t, id)
	}

	if r := push("ep-ok", "10.0.0.5:7443"); !r.GetOk() || r.GetError() != "" {
		t.Fatalf("valid list: %+v", r)
	}
	if got, _, _ := p.dialList(false); !slices.Equal(got, []string{"10.0.0.5:7443", panel}) {
		t.Fatalf("dial list after valid push: %q", got)
	}

	before, err := os.ReadFile(p.path)
	if err != nil {
		t.Fatal(err)
	}
	if r := push("ep-bad", "10.0.0.6"); r.GetOk() || r.GetError() == "" {
		t.Fatalf("invalid list accepted: %+v", r)
	}
	after, err := os.ReadFile(p.path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("file changed on invalid push:\n%s\n%s", before, after)
	}
}

// Addresses dropped from the list lose their connection; the one in use stays until replaced.
func TestPanelConnsRetain(t *testing.T) {
	p := &panelConns{conns: map[string]*grpc.ClientConn{}, dial: func(string) []grpc.DialOption {
		return []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	}}
	defer p.closeAll()
	for _, a := range []string{"old:7001", "gone:7001", "cur:7001"} {
		if _, err := p.use(a); err != nil {
			t.Fatal(err)
		}
	}
	p.retain([]string{"old:7001", "new:7001"})
	got := slices.Sorted(maps.Keys(p.conns))
	if !slices.Equal(got, []string{"cur:7001", "old:7001"}) {
		t.Fatalf("conns = %v", got)
	}
}

func retiredTestEndpoints(t *testing.T, flag string) (*panelEndpoints, *syncBuffer) {
	t.Helper()
	p, err := openPanelEndpoints(t.TempDir(), flag)
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	p.log = slog.New(slog.NewTextHandler(logs, nil))
	return p, logs
}

func TestRetiredFlagAddressLeavesDialAndProbeList(t *testing.T) {
	const old = "Old.Example:7001"
	p, logs := retiredTestEndpoints(t, old)
	if err := p.apply([]string{"new.example:7001"}, "100.64.0.1:7001", []string{"old.example:7001"}); err != nil {
		t.Fatal(err)
	}
	got, prefer, _ := p.dialList(true)
	if want := []string{"100.64.0.1:7001", "new.example:7001"}; !slices.Equal(got, want) || prefer != 0 {
		t.Fatalf("dial list %q prefer %d, want %q", got, prefer, want)
	}
	if got, _, _ := p.dialList(false); !slices.Equal(got, []string{"new.example:7001"}) {
		t.Fatalf("dial list without mesh %q", got)
	}
	if got := p.probeList([]string{old, "new.example:7001"}); !slices.Equal(got, []string{"new.example:7001"}) {
		t.Fatalf("probe list %q", got)
	}
	if n := strings.Count(logs.String(), "--panel address was retired"); n != 1 {
		t.Fatalf("flag warning logged %d times:\n%s", n, logs.String())
	}
	// The same push again is a no-op and does not log again.
	if err := p.apply([]string{"new.example:7001"}, "100.64.0.1:7001", []string{"old.example:7001"}); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(logs.String(), "--panel address was retired"); n != 1 {
		t.Fatalf("repeat push logged again:\n%s", logs.String())
	}
	p.logFlagRetired() // startup
	if n := strings.Count(logs.String(), "--panel address was retired"); n != 2 {
		t.Fatalf("startup line missing:\n%s", logs.String())
	}
}

func TestRetiredMeshControlIsNotDialed(t *testing.T) {
	p, _ := retiredTestEndpoints(t, "flag.example:7001")
	if err := p.apply([]string{"a.example:7001"}, "100.64.0.1:7001", []string{"100.64.0.1:7001"}); err != nil {
		// the same push lists it as the mesh control address, so retirement is ignored
		t.Fatal(err)
	}
	if got := p.retiredList(); len(got) != 0 {
		t.Fatalf("mesh control retired in the same push: %q", got)
	}
}

func TestRetiredPersistence(t *testing.T) {
	dir := t.TempDir()
	p, err := openPanelEndpoints(dir, "old.example:7001")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.apply([]string{"new.example:7001"}, "", []string{"old.example:7001"}); err != nil {
		t.Fatal(err)
	}
	re, err := openPanelEndpoints(dir, "old.example:7001")
	if err != nil {
		t.Fatal(err)
	}
	if got := re.retiredList(); !slices.Equal(got, []string{"old.example:7001"}) {
		t.Fatalf("retired after reopen %q", got)
	}
	if got, _, _ := re.dialList(false); !slices.Equal(got, []string{"new.example:7001"}) {
		t.Fatalf("dial list after reopen %q", got)
	}

	// A file written before the retired key existed loads with none retired.
	old := t.TempDir()
	if err := os.WriteFile(filepath.Join(old, panelEndpointsFile), []byte(`{"addrs":["a.example:1"],"mesh_control":"100.64.0.1:7001"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	o, err := openPanelEndpoints(old, "flag.example:7001")
	if err != nil {
		t.Fatal(err)
	}
	if got := o.retiredList(); len(got) != 0 {
		t.Fatalf("old file retired %q", got)
	}
	if got, _, _ := o.dialList(false); !slices.Equal(got, []string{"a.example:1", "flag.example:7001"}) {
		t.Fatalf("old file dial list %q", got)
	}

	bad := t.TempDir()
	if err := os.WriteFile(filepath.Join(bad, panelEndpointsFile), []byte(`{"addrs":[],"retired":["nope"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openPanelEndpoints(bad, "x:1"); err == nil {
		t.Fatal("invalid retired entry accepted")
	}
}

func TestRetiredGuards(t *testing.T) {
	t.Run("never an empty dial list", func(t *testing.T) {
		p, logs := retiredTestEndpoints(t, "only.example:7001")
		if err := p.apply(nil, "", []string{"only.example:7001"}); err != nil {
			t.Fatal(err)
		}
		got, _, _ := p.dialList(false)
		if !slices.Equal(got, []string{"only.example:7001"}) {
			t.Fatalf("dial list %q", got)
		}
		p.dialList(false)
		if n := strings.Count(logs.String(), "every panel address is retired"); n != 1 {
			t.Fatalf("warned %d times:\n%s", n, logs.String())
		}
		if got := p.probeList([]string{"only.example:7001"}); len(got) != 1 {
			t.Fatalf("probe list %q", got)
		}
	})
	t.Run("live list wins over retired", func(t *testing.T) {
		p, _ := retiredTestEndpoints(t, "flag.example:7001")
		if err := p.apply([]string{"A.example:7001", "b.example:7001"}, "", []string{"a.example:7001", "c.example:7001"}); err != nil {
			t.Fatal(err)
		}
		if got := p.retiredList(); !slices.Equal(got, []string{"c.example:7001"}) {
			t.Fatalf("retired %q", got)
		}
		if got, _, _ := p.dialList(false); !slices.Equal(got, []string{"A.example:7001", "b.example:7001", "flag.example:7001"}) {
			t.Fatalf("dial list %q", got)
		}
	})
	t.Run("current stream address is not retired", func(t *testing.T) {
		p, logs := retiredTestEndpoints(t, "flag.example:7001")
		p.noteDialed("Cur.example:7001")
		if err := p.apply([]string{"a.example:7001"}, "", []string{"cur.example:7001", "gone.example:7001"}); err != nil {
			t.Fatal(err)
		}
		if got := p.retiredList(); !slices.Equal(got, []string{"gone.example:7001"}) {
			t.Fatalf("retired %q", got)
		}
		if !strings.Contains(logs.String(), "connected on") {
			t.Fatalf("no warning:\n%s", logs.String())
		}
	})
	t.Run("too many", func(t *testing.T) {
		p, _ := retiredTestEndpoints(t, "flag.example:7001")
		many := make([]string, 17)
		for i := range many {
			many[i] = fmt.Sprintf("h%d.example:7001", i)
		}
		if err := p.apply(nil, "", many); err == nil {
			t.Fatal("17 retired accepted")
		}
	})
}
