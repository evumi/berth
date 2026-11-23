package main

import (
	"net"
	"net/netip"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// moveSourceURLs are the addresses the move's target fetches the final snapshot from, best
// first. The mesh address (or, with no mesh, this panel's private --http address) is listed
// before the public URL because it still reaches the retired panel after the switch, when
// every relay origin answers 503. privateReachable is false when only the public URL is left:
// the target would then wait for a snapshot nothing healthy serves.
func moveSourceURLs(meshIP, httpAddr, backendIP, publicURL string) (urls []string, privateReachable bool) {
	host, port, err := net.SplitHostPort(httpAddr)
	if err != nil {
		host, port = "", "7000"
	}
	switch {
	case meshIP != "":
		urls = append(urls, "http://"+net.JoinHostPort(meshIP, port))
		privateReachable = true
	default:
		// Only an address the retired panel really listens on: its own --http host, or, for a
		// wildcard, this machine's backend IP. Loopback is no use to another machine.
		ip, perr := netip.ParseAddr(host)
		switch {
		case perr != nil && host != "": // a name: not known to be bound on a private address
		case host == "" || ip.IsUnspecified():
			if b, err := netip.ParseAddr(backendIP); err == nil && !b.IsLoopback() && !b.IsUnspecified() {
				urls = append(urls, "http://"+net.JoinHostPort(backendIP, port))
				privateReachable = true
			}
		case !ip.IsLoopback():
			urls = append(urls, "http://"+net.JoinHostPort(host, port))
			privateReachable = true
		}
	}
	if strings.HasPrefix(publicURL, "https://") {
		urls = append(urls, publicURL)
	}
	return urls, privateReachable
}

// controlBackendIP is the backend IP of the node on this panel's machine ("" if none).
func controlBackendIP(nodes []core.Node) string {
	for _, n := range nodes {
		if isControlNode(n) {
			if ip, err := netip.ParseAddr(n.BackendIP); err == nil && !ip.IsLoopback() {
				return n.BackendIP
			}
		}
	}
	return ""
}

const noMoveOriginBlocker = "this panel listens on loopback and has no mesh address, so after the switch nothing the destination can reach would serve the final snapshot and the move would strand the cluster; restart the panel with --http on this node's private address (or 0.0.0.0) first"
