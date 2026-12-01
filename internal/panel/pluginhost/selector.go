package pluginhost

import "github.com/evumi/berth/internal/core"

// NodeSelector decides whether a cluster node should run a given plugin.
type NodeSelector func(core.Node) bool

// IngressNodes selects active ingress nodes as well as nodes currently being
// promoted to ingress so plugin readiness/errors surface during promotion.
func IngressNodes(n core.Node) bool {
	return n.Ingress || n.PreparingIngress()
}

// WorkerNodes selects nodes that run user workloads.
func WorkerNodes(n core.Node) bool {
	return n.Worker
}

// AllOnlineNodes selects every node currently marked online.
func AllOnlineNodes(n core.Node) bool {
	return n.Status == core.NodeOnline
}

// AnyNode returns a NodeSelector that matches when any of selectors matches.
func AnyNode(selectors ...NodeSelector) NodeSelector {
	return func(n core.Node) bool {
		for _, sel := range selectors {
			if sel != nil && sel(n) {
				return true
			}
		}
		return false
	}
}

// SelectNodes filters nodes using sel. If sel is nil, all nodes are returned.
func SelectNodes(nodes []core.Node, sel NodeSelector) []core.Node {
	if sel == nil {
		out := make([]core.Node, len(nodes))
		copy(out, nodes)
		return out
	}
	var out []core.Node
	for _, n := range nodes {
		if sel(n) {
			out = append(out, n)
		}
	}
	return out
}
