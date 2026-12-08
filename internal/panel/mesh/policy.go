package mesh

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Tags carried by the pre-auth keys. Ingress nodes are workers too, so they get both.
const (
	TagWorker  = "tag:berth-worker"
	TagIngress = "tag:berth-ingress"
)

// DefaultPublishedPorts is Docker's default ephemeral range (net.ipv4.ip_local_port_range),
// where the agent's published container ports land (HostPort "" lets Docker pick).
const DefaultPublishedPorts = "32768-60999"

// PolicyNode is one panel node as the policy sees it.
type PolicyNode struct {
	ID      string
	IP      string // tailnet IPv4; nodes without one (or with a loopback address) are left out
	Ingress bool
	Worker  bool
	Control bool // runs the panel (gRPC, registry, HTTP)
}

// PolicyOptions are the ports the policy opens.
type PolicyOptions struct {
	// User owns the tags (Headscale user name, rendered as "<user>@").
	User string
	// PublishedPorts on workers that ingress nodes and other workers may reach (default
	// DefaultPublishedPorts).
	PublishedPorts string
	// ControlPorts on the control node every node may reach (panel gRPC, registry).
	ControlPorts []int
	// IngressControlPorts on the control node only ingress nodes may reach (panel HTTP, for
	// ACME challenges and the panel's own route).
	IngressControlPorts []int
	// StandbyPanels are standby panel origins (routing panel_http_backends) the ingress nodes'
	// panel relays send panel requests to. Those on a tailnet IPv4 address are opened to ingress
	// nodes on their port; others are not mesh traffic.
	StandbyPanels []string
}

var portRange = regexp.MustCompile(`^[0-9]{1,5}(-[0-9]{1,5})?$`)

// hostAlias turns a node id into a policy host name (lowercase letters, digits, dashes).
func hostAlias(id string) string {
	var b strings.Builder
	b.WriteString("berth-")
	for _, r := range strings.ToLower(id) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

const controlAlias = "berth-control"

type aclRule struct {
	Action string   `json:"action"`
	Src    []string `json:"src"`
	Dst    []string `json:"dst"`
}

type policyDoc struct {
	TagOwners map[string][]string `json:"tagOwners"`
	Hosts     map[string]string   `json:"hosts"`
	ACLs      []aclRule           `json:"acls"`
}

// RenderPolicy builds the Headscale policy (JSON, a subset of HuJSON) from the node list:
//
//   - ingress nodes may reach the published port range of worker nodes;
//   - worker nodes may reach the published port range of other workers (east-west proxies);
//   - every node may reach ControlPorts on the control node;
//   - ingress nodes may also reach IngressControlPorts on the control node;
//   - the control node may reach port 443 on ingress nodes (managed integrations);
//   - ingress nodes may reach the port of every standby panel on a tailnet address;
//   - nothing else is allowed (Headscale denies by default once a policy exists).
//
// Rules use per-node host aliases rather than tags, so a node the panel removed loses access
// at the next policy push even if deleting it from Headscale failed. The output is
// deterministic (sorted) so the manager can skip pushes that would change nothing.
func RenderPolicy(nodes []PolicyNode, opt PolicyOptions) ([]byte, error) {
	if opt.User == "" {
		opt.User = DefaultUser
	}
	if opt.PublishedPorts == "" {
		opt.PublishedPorts = DefaultPublishedPorts
	}
	if !portRange.MatchString(opt.PublishedPorts) {
		return nil, fmt.Errorf("mesh: invalid published port range %q", opt.PublishedPorts)
	}
	owner := opt.User + "@"
	doc := policyDoc{
		TagOwners: map[string][]string{TagIngress: {owner}, TagWorker: {owner}},
		Hosts:     map[string]string{},
		ACLs:      []aclRule{},
	}
	ns := append([]PolicyNode(nil), nodes...)
	sort.Slice(ns, func(i, j int) bool { return ns[i].ID < ns[j].ID })
	var ingress, ingressHTTPS, workers, workerSrc, all []string
	control := ""
	for _, n := range ns {
		ip, err := netip.ParseAddr(n.IP)
		if err != nil || !ip.Is4() || ip.IsLoopback() || ip.IsUnspecified() {
			continue
		}
		alias := hostAlias(n.ID)
		doc.Hosts[alias] = ip.String() + "/32"
		all = append(all, alias)
		if n.Ingress {
			ingress = append(ingress, alias)
			ingressHTTPS = append(ingressHTTPS, alias+":443")
		}
		if n.Worker {
			workers = append(workers, alias+":"+opt.PublishedPorts)
			workerSrc = append(workerSrc, alias)
		}
		if n.Control && control == "" {
			control = ip.String()
		}
	}
	if control != "" {
		doc.Hosts[controlAlias] = control + "/32"
	}
	if len(ingress) > 0 && len(workers) > 0 {
		doc.ACLs = append(doc.ACLs, aclRule{Action: "accept", Src: ingress, Dst: workers})
	}
	// East-west: env proxies on one worker dial instances published on another. This opens
	// node to node, not container to container: on each node the agent's BERTH-ISOLATION chain
	// lets only an environment's proxy container reach the backends listed for it.
	if len(workerSrc) > 1 {
		doc.ACLs = append(doc.ACLs, aclRule{Action: "accept", Src: workerSrc, Dst: workers})
	}
	if control != "" && len(all) > 0 && len(opt.ControlPorts) > 0 {
		doc.ACLs = append(doc.ACLs, aclRule{Action: "accept", Src: all, Dst: []string{controlAlias + ":" + ports(opt.ControlPorts)}})
	}
	if control != "" && len(ingress) > 0 && len(opt.IngressControlPorts) > 0 {
		doc.ACLs = append(doc.ACLs, aclRule{Action: "accept", Src: ingress, Dst: []string{controlAlias + ":" + ports(opt.IngressControlPorts)}})
	}
	// Control node reaches managed integrations (e.g. Evumi) through any connected ingress node's HTTPS port.
	if control != "" && len(ingressHTTPS) > 0 {
		doc.ACLs = append(doc.ACLs, aclRule{Action: "accept", Src: []string{controlAlias}, Dst: ingressHTTPS})
	}
	if standby := standbyDsts(doc.Hosts, opt.StandbyPanels); len(ingress) > 0 && len(standby) > 0 {
		doc.ACLs = append(doc.ACLs, aclRule{Action: "accept", Src: ingress, Dst: standby})
	}
	return json.MarshalIndent(doc, "", "  ")
}

// standbyDsts adds a host alias per standby panel on a tailnet address (IPv4 or IPv6) and
// returns its destinations, sorted. Hostnames and addresses outside the tailnet are left out:
// the mesh cannot open them.
func standbyDsts(hosts map[string]string, origins []string) []string {
	var out []string
	for _, o := range origins {
		u, err := url.Parse(o)
		if err != nil {
			continue
		}
		ip, err := netip.ParseAddr(u.Hostname())
		if err != nil {
			continue
		}
		ip = ip.Unmap()
		if !(ip.Is4() && tailnetPrefix.Contains(ip)) && !(ip.Is6() && tailnetPrefix6.Contains(ip)) {
			continue
		}
		port := u.Port()
		if port == "" {
			port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
		}
		if port == "" {
			continue
		}
		alias := "berth-standby-" + strings.NewReplacer(".", "-", ":", "-").Replace(ip.String())
		hosts[alias] = netip.PrefixFrom(ip, ip.BitLen()).String()
		if d := alias + ":" + port; !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}

func ports(ps []int) string {
	s := append([]int(nil), ps...)
	sort.Ints(s)
	out := make([]string, 0, len(s))
	for i, p := range s {
		if i > 0 && p == s[i-1] {
			continue
		}
		out = append(out, strconv.Itoa(p))
	}
	return strings.Join(out, ",")
}
