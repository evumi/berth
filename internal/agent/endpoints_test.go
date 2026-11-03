package agent

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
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
