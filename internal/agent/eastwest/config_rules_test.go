package eastwest

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// The config listener exception: TCP to the container's own bridge gateway on the config port,
// before every drop of the INPUT chain, and nothing else is opened.
func TestRenderConfigException(t *testing.T) {
	in := ruleInput()
	in.ConfigPort = 7300
	in.ConfigGateways = []BridgeAddr{
		{Bridge: "bth-bbbbbbbbbbb", Addr: netip.MustParseAddr("172.20.0.1")},
		{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("172.21.0.1")},
		{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("fd00:21::1")},
		{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("fe80::1")}, // link-local: never
	}
	for _, fam := range []int{4, 6} {
		doc, err := Render(in, fam)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(doc), "\n")
		var accepts []string
		firstDrop, lastAccept := -1, -1
		for i, l := range lines {
			if strings.HasPrefix(l, "-A "+chainIn+" ") && strings.Contains(l, "--dport 7300") {
				accepts = append(accepts, l)
				lastAccept = i
			}
			if firstDrop < 0 && strings.HasPrefix(l, "-A "+chainIn+" ") && strings.HasSuffix(l, "-j DROP") {
				firstDrop = i
			}
		}
		want := map[int][]string{
			4: {
				"-A BERTH-ISO-IN -i bth-aaaaaaaaaaa -d 172.21.0.1/32 -p tcp --dport 7300 -j ACCEPT",
				"-A BERTH-ISO-IN -i bth-bbbbbbbbbbb -d 172.20.0.1/32 -p tcp --dport 7300 -j ACCEPT",
			},
			6: {"-A BERTH-ISO-IN -i bth-aaaaaaaaaaa -d fd00:21::1/128 -p tcp --dport 7300 -j ACCEPT"},
		}[fam]
		if strings.Join(accepts, "\n") != strings.Join(want, "\n") {
			t.Fatalf("family %d accepts:\n%s", fam, strings.Join(accepts, "\n"))
		}
		if lastAccept > firstDrop {
			t.Fatalf("family %d: an accept comes after a drop", fam)
		}
		// the rest of the document is what it was without the exception
		in2 := ruleInput()
		base, _ := Render(in2, fam)
		var rest []string
		for _, l := range lines {
			if !strings.Contains(l, "--dport 7300") {
				rest = append(rest, l)
			}
		}
		if strings.Join(rest, "\n") != string(base) {
			t.Fatalf("family %d: the exception changed other rules", fam)
		}
	}
	// a bad bridge name is refused, not rendered
	in.ConfigGateways = append(in.ConfigGateways, BridgeAddr{Bridge: "x; rm", Addr: netip.MustParseAddr("172.22.0.1")})
	if _, err := Render(in, 4); err == nil {
		t.Fatal("bad bridge name rendered")
	}
	// no port: no exception
	in.ConfigPort = 0
	doc, _ := Render(in, 4)
	if strings.Contains(string(doc), "7300") {
		t.Fatal("rendered without a port")
	}
}

// The KV proxy's port (configsrv/kv.go) is opened exactly like the config port: TCP to the
// container's own bridge gateway, before the drops, and nowhere else.
func TestRenderKVException(t *testing.T) {
	in := ruleInput()
	in.ConfigPort, in.KVPort = 7300, 7301
	in.ConfigGateways = []BridgeAddr{{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("172.21.0.1")}}
	doc, err := Render(in, 4)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	firstDrop, lastAccept := -1, -1
	for i, l := range strings.Split(string(doc), "\n") {
		if strings.Contains(l, "--dport 730") {
			got = append(got, l)
			lastAccept = i
		}
		if firstDrop < 0 && strings.HasPrefix(l, "-A "+chainIn+" ") && strings.HasSuffix(l, "-j DROP") {
			firstDrop = i
		}
	}
	want := []string{
		"-A BERTH-ISO-IN -i bth-aaaaaaaaaaa -d 172.21.0.1/32 -p tcp --dport 7300 -j ACCEPT",
		"-A BERTH-ISO-IN -i bth-aaaaaaaaaaa -d 172.21.0.1/32 -p tcp --dport 7301 -j ACCEPT",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") || lastAccept > firstDrop {
		t.Fatalf("rules:\n%s", strings.Join(got, "\n"))
	}
}

// The KV read endpoint (configsrv/kvread.go) is one more port on the container's own gateway and
// no other: another bridge's gateway stays closed, a repeated port is rendered once.
func TestRenderKVReadException(t *testing.T) {
	in := ruleInput()
	in.ConfigPort, in.KVPort, in.KVReadPort = 7300, 7301, 7302
	in.ConfigGateways = []BridgeAddr{{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("172.21.0.1")}}
	doc, err := Render(in, 4)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range strings.Split(string(doc), "\n") {
		if strings.Contains(l, "--dport 730") {
			got = append(got, l)
		}
	}
	want := []string{
		"-A BERTH-ISO-IN -i bth-aaaaaaaaaaa -d 172.21.0.1/32 -p tcp --dport 7300 -j ACCEPT",
		"-A BERTH-ISO-IN -i bth-aaaaaaaaaaa -d 172.21.0.1/32 -p tcp --dport 7301 -j ACCEPT",
		"-A BERTH-ISO-IN -i bth-aaaaaaaaaaa -d 172.21.0.1/32 -p tcp --dport 7302 -j ACCEPT",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("rules:\n%s", strings.Join(got, "\n"))
	}
	// Off (0), or the same port as another: no rule, no duplicate.
	in.KVReadPort = 0
	doc, _ = Render(in, 4)
	if strings.Contains(string(doc), "7302") {
		t.Fatal("rendered without a read port")
	}
	in.KVReadPort = 7301
	doc, _ = Render(in, 4)
	if n := strings.Count(string(doc), "--dport 7301"); n != 1 {
		t.Fatalf("a repeated port rendered %d times", n)
	}
}

// Shared preview database gateways: one exact (bridge, gateway, port) rule each, before the
// drops; another bridge's gateway and the ports in between stay closed.
func TestRenderDatabaseGatewayPorts(t *testing.T) {
	in := ruleInput()
	in.ConfigPort = 7300
	in.ConfigGateways = []BridgeAddr{{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("172.21.0.1")}}
	in.GatewayPorts = []BridgePort{
		{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("172.21.0.1"), Port: 7312},
		{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("172.21.0.1"), Port: 7310},
		{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("172.21.0.1"), Port: 7310}, // duplicate
		{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("fd00:21::1"), Port: 7310}, // other family
		{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("fe80::1"), Port: 7310},    // link-local: never
		{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("172.21.0.1"), Port: 0},    // invalid
	}
	doc, err := Render(in, 4)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	firstDrop, lastAccept := -1, -1
	for i, l := range strings.Split(string(doc), "\n") {
		if strings.Contains(l, "--dport 73") {
			got = append(got, l)
			lastAccept = i
		}
		if firstDrop < 0 && strings.HasPrefix(l, "-A "+chainIn+" ") && strings.HasSuffix(l, "-j DROP") {
			firstDrop = i
		}
	}
	want := []string{
		"-A BERTH-ISO-IN -i bth-aaaaaaaaaaa -d 172.21.0.1/32 -p tcp --dport 7300 -j ACCEPT",
		"-A BERTH-ISO-IN -i bth-aaaaaaaaaaa -d 172.21.0.1/32 -p tcp --dport 7310 -j ACCEPT",
		"-A BERTH-ISO-IN -i bth-aaaaaaaaaaa -d 172.21.0.1/32 -p tcp --dport 7312 -j ACCEPT",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") || lastAccept > firstDrop {
		t.Fatalf("rules:\n%s", strings.Join(got, "\n"))
	}
	doc6, err := Render(in, 6)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc6), "-A BERTH-ISO-IN -i bth-aaaaaaaaaaa -d fd00:21::1/128 -p tcp --dport 7310 -j ACCEPT") ||
		strings.Contains(string(doc6), "fe80::1") {
		t.Fatalf("v6 rules:\n%s", doc6)
	}
	in.GatewayPorts = []BridgePort{{Bridge: "bad bridge", Addr: netip.MustParseAddr("172.21.0.1"), Port: 7310}}
	if _, err := Render(in, 4); err == nil {
		t.Fatal("bad bridge name accepted")
	}
}

// The S3 gateway port (core.S3GatewayPort) opens through the same per-bridge rule: the bridge
// of the environment that has a gateway gets it on its own gateway address, the other bridge
// gets nothing.
func TestRenderS3GatewayPortOnItsOwnBridgeOnly(t *testing.T) {
	in := ruleInput()
	in.ConfigPort = 7300
	in.ConfigGateways = []BridgeAddr{
		{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("172.21.0.1")},
		{Bridge: "bth-bbbbbbbbbbb", Addr: netip.MustParseAddr("172.22.0.1")},
	}
	in.GatewayPorts = []BridgePort{{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("172.21.0.1"), Port: core.S3GatewayPort}}
	doc, err := Render(in, 4)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range strings.Split(string(doc), "\n") {
		if strings.Contains(l, "--dport 7305") {
			got = append(got, l)
		}
	}
	if want := "-A BERTH-ISO-IN -i bth-aaaaaaaaaaa -d 172.21.0.1/32 -p tcp --dport 7305 -j ACCEPT"; strings.Join(got, "\n") != want {
		t.Fatalf("rules: %q", got)
	}
}
