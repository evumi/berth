// Package vip gives every (environment, service) that the agent's native TCP forwarder serves a
// stable virtual IPv4 address. The addresses live on an agent-owned dummy interface, so a
// container reaches them through its bridge gateway (local delivery) and the agent listens on
// VIP:port without touching the container's network namespace.
package vip

import (
	"errors"
	"fmt"
	"net/netip"
)

// DefaultLinkName is the agent's dummy interface.
const DefaultLinkName = "berth-vip"

// ErrUnsupported is returned by NewNetlink where there is no rtnetlink.
var ErrUnsupported = errors.New("vip: dummy interfaces need linux")

// Link is the agent's dummy interface.
type Link interface {
	// Ensure creates the dummy interface if missing and sets it up (IFF_UP).
	Ensure() error
	// Addrs lists the IPv4 addresses on it (as /32).
	Addrs() ([]netip.Addr, error)
	// Add puts a/32 on the link; an address already there is success.
	Add(a netip.Addr) error
	// Del removes a/32 from the link; an address already gone is success.
	Del(a netip.Addr) error
}

// maxLinkName is IFNAMSIZ minus the NUL terminator.
const maxLinkName = 15

func validLinkName(name string) error {
	if name == "" || len(name) > maxLinkName {
		return fmt.Errorf("vip: link name %q: must be 1-%d characters", name, maxLinkName)
	}
	// "." and ".." would collide with /sys/class/net entries.
	if name == "." || name == ".." {
		return fmt.Errorf("vip: link name %q is reserved", name)
	}
	for _, c := range name {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '_' || c == '.' || c == '-'
		if !ok {
			return fmt.Errorf("vip: link name %q: only [A-Za-z0-9_.-] allowed", name)
		}
	}
	return nil
}

func checkAddr(a netip.Addr) error {
	if !a.Is4() {
		return fmt.Errorf("vip: %s is not an IPv4 address", a)
	}
	return nil
}
