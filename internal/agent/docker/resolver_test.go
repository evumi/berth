package docker

import (
	"fmt"
	"net/netip"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

func TestWithResolver(t *testing.T) {
	gw, fb := netip.MustParseAddr("172.20.0.1"), netip.MustParseAddr("192.0.2.53")
	ip := netip.MustParseAddr("127.0.0.1")
	noNet := validReq()
	noNet.Network, noNet.NetworkAliases = "", nil
	spoofed := validReq()
	spoofed.Labels[LabelResolver] = ResolverAgent // only the agent sets it
	cases := []struct {
		name      string
		req       *agentpb.RunContainer
		runtime   string
		dns       []netip.Addr
		opts      []string
		wantDNS   string
		wantOpts  string
		wantLabel bool
	}{
		{name: "agent resolver", req: validReq(), dns: []netip.Addr{gw, fb}, wantDNS: "[172.20.0.1 192.0.2.53]", wantLabel: true},
		{name: "gVisor too", req: validReq(), runtime: RuntimeGVisor, dns: []netip.Addr{gw}, wantDNS: "[172.20.0.1]", wantLabel: true},
		{name: "options replace the host's", req: validReq(), dns: []netip.Addr{gw}, opts: []string{"edns0", "timeout:2"}, wantDNS: "[172.20.0.1]", wantOpts: "[edns0 timeout:2]", wantLabel: true},
		{name: "forwarder off or no gateway", req: validReq(), wantDNS: "[]"},
		{name: "no network", req: noNet, dns: []netip.Addr{gw}, wantDNS: "[]"},
		{name: "panel label ignored", req: spoofed, wantDNS: "[]"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			opts := createOptions(c.req, ip, c.runtime)
			var rc *ContainerResolver
			if c.dns != nil {
				rc = &ContainerResolver{Servers: c.dns, Options: c.opts}
			}
			withResolver(&opts, rc)
			if got := fmt.Sprint(opts.HostConfig.DNS); got != c.wantDNS {
				t.Fatalf("DNS = %s, want %s", got, c.wantDNS)
			}
			if c.wantOpts == "" {
				c.wantOpts = "[]"
			}
			if got := fmt.Sprint(opts.HostConfig.DNSOptions); got != c.wantOpts {
				t.Fatalf("DNS options = %s, want %s", got, c.wantOpts)
			}
			if _, got := opts.Config.Labels[LabelResolver]; got != c.wantLabel {
				t.Fatalf("label = %v, want %v", opts.Config.Labels, c.wantLabel)
			}
			if c.runtime != "" && opts.HostConfig.Runtime != c.runtime {
				t.Fatalf("runtime %q", opts.HostConfig.Runtime)
			}
		})
	}
	// The caller's slice is not shared with the create options.
	dns := []netip.Addr{gw}
	opts := createOptions(validReq(), ip, "")
	search := []string{"agent.berth.internal"}
	withResolver(&opts, &ContainerResolver{Servers: dns, Search: search})
	dns[0] = fb
	search[0] = "changed.example"
	if opts.HostConfig.DNS[0] != gw {
		t.Fatal("DNS aliases the caller's slice")
	}
	if fmt.Sprint(opts.HostConfig.DNSSearch) != "[agent.berth.internal]" {
		t.Fatal("DNS search aliases the caller's slice")
	}
}

func TestJobCreateOptionsResolver(t *testing.T) {
	j := validJob()
	j.Container.Network = "berth-env1"
	o := jobCreateOptions(j, RuntimeGVisor, &ContainerResolver{Servers: []netip.Addr{netip.MustParseAddr("172.20.0.1")}, Search: []string{"agent.berth.internal"}, Options: []string{"ndots:15"}})
	if fmt.Sprint(o.HostConfig.DNS) != "[172.20.0.1]" || o.Config.Labels[LabelResolver] != ResolverAgent || o.Config.Labels[LabelJob] == "" {
		t.Fatalf("dns %v labels %v", o.HostConfig.DNS, o.Config.Labels)
	}
	if fmt.Sprint(o.HostConfig.DNSSearch) != "[agent.berth.internal]" || fmt.Sprint(o.HostConfig.DNSOptions) != "[ndots:15]" {
		t.Fatalf("job search %v options %v", o.HostConfig.DNSSearch, o.HostConfig.DNSOptions)
	}
	if o := jobCreateOptions(j, "", nil); len(o.HostConfig.DNS) != 0 || o.Config.Labels[LabelResolver] != "" {
		t.Fatalf("without a resolver: dns %v labels %v", o.HostConfig.DNS, o.Config.Labels)
	}
}
