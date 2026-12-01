package agent

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

// Docker binds a database's external port on every address, which would win over (or fail
// against) a loopback listener on the same port: the edge proxy's (which Traefik sends every
// protected hostname's traffic to), Traefik's API and metrics, or any other host process. The
// panel reserves the platform's default ports; the agent checks the node's actual ones.

// reserveTraefikPorts marks Traefik's API and metrics ports as the agent's own, so
// docker.ValidateExternalPorts refuses them (startEdge does the same for the edge's port).
func reserveTraefikPorts(cfg Config) {
	for _, raw := range []string{cfg.TraefikAPI, cfg.TraefikMetrics} {
		if u, err := url.Parse(raw); err == nil && u.Port() != "" {
			if p, err := strconv.Atoi(u.Port()); err == nil {
				docker.ReserveHostPorts(p)
			}
		}
	}
}

// externalPortGuard refuses external host ports that a host process already listens on.
type externalPortGuard struct {
	// listening reports whether a host process listens on TCP port (any address). nil: read
	// /proc/net/tcp and /proc/net/tcp6.
	listening func(port int) (bool, error)
	// listeningUDP reports whether a host process has a bound UDP socket on port (any address).
	// nil: read /proc/net/udp and /proc/net/udp6.
	listeningUDP func(port int) (bool, error)
}

// check validates ports (the agent's own ports included) and refuses one a host process uses.
func (g *externalPortGuard) check(ports []*agentpb.ExternalPort) error {
	if err := docker.ValidateExternalPorts(ports); err != nil {
		return err
	}
	if g == nil {
		return nil
	}
	listening := g.listening
	if listening == nil {
		listening = procListening
	}
	listeningUDP := g.listeningUDP
	if listeningUDP == nil {
		listeningUDP = procListeningUDP
	}
	for _, p := range ports {
		h := int(p.GetHostPort())
		var (
			busy bool
			err  error
		)
		if p.GetProtocol() == "udp" {
			busy, err = listeningUDP(h)
		} else {
			busy, err = listening(h)
		}
		if err != nil {
			return fmt.Errorf("could not check whether external port %d is free: %w", h, err)
		}
		if busy {
			return fmt.Errorf("external port %d is already in use by another program on this node; choose another port", h)
		}
	}
	return nil
}

// procListening reads the kernel's TCP socket tables for a socket in LISTEN state on port.
func procListening(port int) (bool, error) {
	return procBound(port, []string{"/proc/net/tcp", "/proc/net/tcp6"}, "0A")
}

// procListeningUDP reads the kernel's UDP socket tables for a bound socket on port.
// Linux reports unconnected bound UDP sockets in state 07 (TCP_CLOSE) and connected ones in 01.
func procListeningUDP(port int) (bool, error) {
	return procBound(port, []string{"/proc/net/udp", "/proc/net/udp6"}, "07", "01")
}

func procBound(port int, files []string, states ...string) (bool, error) {
	found := false
	for _, f := range files {
		fh, err := os.Open(f)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		ok, err := boundOn(fh, port, states...)
		fh.Close()
		if err != nil {
			return false, err
		}
		found = found || ok
	}
	return found, nil
}

// listensOn parses one /proc/net/tcp{,6} table ("sl local_address rem_address st ...", the
// address as hex IP:hex port, st 0A = LISTEN).
func listensOn(r io.Reader, port int) (bool, error) {
	return boundOn(r, port, "0A")
}

func boundOn(r io.Reader, port int, states ...string) (bool, error) {
	sc := bufio.NewScanner(r)
	first := true
	for sc.Scan() {
		if first {
			first = false
			continue
		}
		f := strings.Fields(sc.Text())
		if len(f) < 4 {
			continue
		}
		matched := false
		for _, st := range states {
			if f[3] == st {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		i := strings.LastIndexByte(f[1], ':')
		if i < 0 {
			continue
		}
		p, err := strconv.ParseUint(f[1][i+1:], 16, 16)
		if err == nil && int(p) == port {
			return true, nil
		}
	}
	return false, sc.Err()
}
