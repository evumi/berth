package eastwest

import (
	"net/netip"
	"slices"
	"sort"
	"strconv"

	"github.com/evumi/berth/internal/agentpb"
)

// FwdService is one (environment, alias) of the agent forwarder (ARCHITECTURE §11 "Agent
// forwarder"): one virtual IP, the names that resolve to it on the environment's bridge, and a
// listener per port.
type FwdService struct {
	Env     string
	Network string
	Alias   string
	Names   []string
	Ports   []FwdPort // main port first, then extra ports in order
}

// FwdPort is one listener of a FwdService: ordinary backends, or a Redis route.
type FwdPort struct {
	Port     int
	Backends []netip.AddrPort
	Near     []netip.AddrPort // the backends dialled first (see Service.Near)
	Redis    *RedisRoute
}

// VIPKey is the allocator key of a service's virtual IP. The alias, not the port, identifies
// it: clients keep the service's own port, so two services need two addresses.
func (s FwdService) VIPKey() string { return s.Env + "|" + s.Alias }

// RouteKey names one listener across applies.
func (s FwdService) RouteKey(port int) string { return s.VIPKey() + "|" + strconv.Itoa(port) }

// PlanForward validates a request and lists the forwarder's services, sorted by environment
// and alias. A Redis route replaces the main port's backends (they stay for HAProxy); extra
// ports always use their backends. Services with nothing to forward to are dropped.
func PlanForward(req *agentpb.ApplyEnvProxies) ([]FwdService, error) {
	envs, err := parseRequest(req)
	if err != nil {
		return nil, err
	}
	var out []FwdService
	for _, e := range envs {
		for _, s := range e.Services {
			fs := FwdService{Env: e.ID, Network: e.Network, Alias: s.Alias, Names: s.names()}
			switch {
			case s.Redis != nil:
				fs.Ports = append(fs.Ports, FwdPort{Port: s.Port, Redis: s.Redis})
				if len(s.Redis.Read) > 0 {
					// The read-only route shares the master route's probe credentials and
					// listens on a port of its own on the same virtual IP and names.
					rr := *s.Redis
					rr.Members, rr.Primary, rr.External, rr.Reader = s.Redis.Read, s.Redis.Primary, nil, true
					rr.Read, rr.ReadPort = nil, 0
					if !slices.Contains(rr.Members, rr.Primary) {
						rr.Primary = netip.AddrPort{}
					}
					fs.Ports = append(fs.Ports, FwdPort{Port: s.Redis.ReadPort, Redis: &rr})
				}
			case len(s.Backends) > 0:
				fs.Ports = append(fs.Ports, FwdPort{Port: s.Port, Backends: s.Backends, Near: s.Near})
			}
			for _, x := range s.Extra {
				fs.Ports = append(fs.Ports, FwdPort{Port: x.Port, Backends: x.Backends, Near: x.Near})
			}
			if len(fs.Ports) > 0 {
				out = append(out, fs)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Env != out[j].Env {
			return out[i].Env < out[j].Env
		}
		return out[i].Alias < out[j].Alias
	})
	return out, nil
}
