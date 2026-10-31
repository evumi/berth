// Package handover keeps the agent's loopback listeners (edge proxy, panel relay) open across a
// self-update restart. Before the old process stops serving it duplicates their sockets
// (Prepare); after it has drained, Exec replaces the process with the new binary and passes the
// duplicates in BERTH_LISTEN_FDS. Connections that arrive in between wait in the kernel's
// accept queue instead of being refused, so Traefik sees latency, not a 502.
package handover

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
)

// EnvKey names the inherited sockets: "name=fd,name=fd".
const EnvKey = "BERTH_LISTEN_FDS"

var (
	mu           sync.Mutex
	parsed       bool
	wasInherited bool
	inherited    map[string]*os.File     // from the previous process, not adopted yet
	active       map[string]net.Listener // registered by Listen
	prepared     map[string]*os.File     // duplicates waiting for Exec
)

// Adopt inherited descriptors before any helper process can inherit them.
func init() {
	mu.Lock()
	defer mu.Unlock()
	parseLocked()
}

// Listen returns the socket the previous process handed over under name when it is bound to
// addr, else a new listener on addr. The listener is registered for the next Prepare.
func Listen(name, addr string) (net.Listener, error) {
	if name == "" || strings.ContainsAny(name, "=, \t\r\n") {
		return nil, fmt.Errorf("handover: invalid listener name %q", name)
	}
	mu.Lock()
	defer mu.Unlock()
	parseLocked()
	if active[name] != nil {
		return nil, fmt.Errorf("handover: listener %q already registered", name)
	}
	var ln net.Listener
	if f := inherited[name]; f != nil {
		delete(inherited, name)
		l, err := net.FileListener(f)
		_ = f.Close()
		if err == nil && sameAddr(l.Addr(), addr) {
			ln = l
		} else if err == nil {
			_ = l.Close()
		}
	}
	if ln == nil {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, err
		}
		ln = l
	}
	if active == nil {
		active = map[string]net.Listener{}
	}
	tracked := &listener{Listener: ln, name: name}
	active[name] = tracked
	return tracked, nil
}

// Closing a listener unregisters it, so later restarts never duplicate closed sockets.
type listener struct {
	net.Listener
	name string
}

func (l *listener) File() (*os.File, error) {
	return l.Listener.(interface{ File() (*os.File, error) }).File()
}

func (l *listener) Close() error {
	mu.Lock()
	if active[l.name] == l {
		delete(active, l.name)
	}
	mu.Unlock()
	return l.Listener.Close()
}

// Inherited reports whether the process was started with handed-over sockets.
func Inherited() bool {
	mu.Lock()
	defer mu.Unlock()
	parseLocked()
	return wasInherited
}

// CloseUnused closes inherited sockets nobody adopted (a listener that was turned off), so
// connections to them are refused instead of hanging. Call once startup has finished.
func CloseUnused() {
	mu.Lock()
	defer mu.Unlock()
	parseLocked()
	for name, f := range inherited {
		_ = f.Close()
		delete(inherited, name)
	}
}

// Prepare duplicates every registered listener so the sockets outlive the listeners' Close.
// Idempotent; call it before the agent starts shutting down.
func Prepare() error {
	mu.Lock()
	defer mu.Unlock()
	if prepared == nil {
		prepared = map[string]*os.File{}
	}
	var errs []error
	var added []string
	for name, ln := range active {
		if prepared[name] != nil {
			continue
		}
		fl, ok := ln.(interface{ File() (*os.File, error) })
		if !ok {
			errs = append(errs, fmt.Errorf("handover: %s: not a file listener", name))
			continue
		}
		f, err := fl.File()
		if err != nil {
			errs = append(errs, fmt.Errorf("handover: %s: %w", name, err))
			continue
		}
		prepared[name] = f
		added = append(added, name)
	}
	if len(errs) > 0 {
		for _, name := range added {
			_ = prepared[name].Close()
			delete(prepared, name)
		}
	}
	return errors.Join(errs...)
}

// Exec replaces the process with exe (same arguments), passing the prepared sockets. It
// returns only on failure; the caller then falls back to an ordinary restart.
func Exec(exe string) error {
	// Prepare runs before shutdown. Repeating it here may fail on already closed listeners.
	mu.Lock()
	hasPrepared := len(prepared) > 0
	mu.Unlock()
	if !hasPrepared {
		if err := Prepare(); err != nil {
			return err
		}
	}
	mu.Lock()
	var pairs []string
	var fds []uintptr
	for name, f := range prepared {
		pairs = append(pairs, name+"="+strconv.FormatUint(uint64(f.Fd()), 10))
		fds = append(fds, f.Fd())
	}
	mu.Unlock()
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, EnvKey+"=") {
			env = append(env, kv)
		}
	}
	if len(pairs) > 0 {
		env = append(env, EnvKey+"="+strings.Join(pairs, ","))
	}
	err := execWith(exe, fds, env)
	mu.Lock()
	for name, f := range prepared {
		_ = f.Close()
		delete(prepared, name)
	}
	mu.Unlock()
	return err
}

func parseLocked() {
	if parsed {
		return
	}
	parsed = true
	inherited = map[string]*os.File{}
	v := os.Getenv(EnvKey)
	wasInherited = v != ""
	// Children (containers are not, but helper processes might be) must not see the list.
	_ = os.Unsetenv(EnvKey)
	seenFD := map[uint64]bool{}
	for _, pair := range strings.Split(v, ",") {
		name, num, ok := strings.Cut(pair, "=")
		if !ok || name == "" || strings.ContainsAny(name, "=, \t\r\n") || num == "" || strings.Trim(num, "0123456789") != "" {
			continue
		}
		fd, err := strconv.ParseUint(num, 10, strconv.IntSize-1)
		if err != nil || fd < 3 || seenFD[fd] {
			continue
		}
		seenFD[fd] = true
		f := adopt(uintptr(fd), name)
		if f != nil {
			if inherited[name] != nil {
				_ = f.Close()
				continue
			}
			inherited[name] = f
		}
	}
}

func sameAddr(a net.Addr, want string) bool {
	ta, ok := a.(*net.TCPAddr)
	if !ok {
		return false
	}
	host, port, err := net.SplitHostPort(want)
	if err != nil || port != strconv.Itoa(ta.Port) {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return host == "localhost" && ta.IP.IsLoopback()
	}
	return ip.Equal(ta.IP)
}
