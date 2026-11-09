// Package handover keeps the agent's loopback listeners (edge proxy, panel relay) open across a
// self-update restart. Before the old process stops serving it duplicates their sockets
// (Prepare); after it has drained, Exec replaces the process with the new binary and passes the
// duplicates in BERTH_LISTEN_FDS. Connections that arrive in between wait in the kernel's
// accept queue instead of being refused, so Traefik sees latency, not a 502.
//
// Components with more than listeners (the forwarder's established sessions, DNS sockets) hand
// over named bundles of sockets plus an opaque state with Stash and Take; see bundle.go.
package handover

import (
	"bytes"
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

// CloseUnused closes inherited sockets nobody adopted (a listener that was turned off) and
// bundles nobody took, so connections to them are refused instead of hanging. Call once startup
// has finished.
func CloseUnused() {
	mu.Lock()
	defer mu.Unlock()
	parseLocked()
	for name, f := range inherited {
		_ = f.Close()
		delete(inherited, name)
	}
	for name, b := range inheritedBundles {
		for _, f := range b.files {
			if f != nil {
				_ = f.Close()
			}
		}
		delete(inheritedBundles, name)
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

// Exec replaces the process with exe (same arguments), passing the prepared sockets and the
// stashed bundles. It returns only on failure, after closing both; the caller then falls back
// to an ordinary restart.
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
	// A binary that does not know a handover would inherit the descriptors and never close
	// them (a rollback to an older agent): such sockets are closed here instead, so their
	// clients see a reset rather than a connection nobody serves.
	listeners, bundles := understands(exe, EnvKey), understands(exe, StateEnvKey)
	mu.Lock()
	if !listeners {
		for name, f := range prepared {
			_ = f.Close()
			delete(prepared, name)
		}
	}
	if !bundles {
		closeStashedLocked()
	}
	var pairs []string
	var fds []uintptr
	for name, f := range prepared {
		pairs = append(pairs, name+"="+strconv.FormatUint(uint64(f.Fd()), 10))
		fds = append(fds, f.Fd())
	}
	data, bfds, err := stashedLocked()
	mu.Unlock()
	var stateFile *os.File
	if err == nil && data != nil {
		stateFile, err = newStateFile(data)
	}
	if err == nil {
		fds = append(fds, bfds...)
		env := make([]string, 0, len(os.Environ())+2)
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, EnvKey+"=") && !strings.HasPrefix(kv, StateEnvKey+"=") {
				env = append(env, kv)
			}
		}
		if len(pairs) > 0 {
			env = append(env, EnvKey+"="+strings.Join(pairs, ","))
		}
		if stateFile != nil {
			fds = append(fds, stateFile.Fd())
			env = append(env, StateEnvKey+"="+strconv.FormatUint(uint64(stateFile.Fd()), 10))
		}
		err = execWith(exe, fds, env)
	}
	if stateFile != nil {
		_ = stateFile.Close()
	}
	mu.Lock()
	for name, f := range prepared {
		_ = f.Close()
		delete(prepared, name)
	}
	closeStashedLocked()
	mu.Unlock()
	return err
}

// understands reports whether the binary at exe reads the environment variable key (its name
// is in the binary's text). A file that cannot be read counts as no.
var understands = func(exe, key string) bool {
	f, err := os.Open(exe)
	if err != nil {
		return false
	}
	defer f.Close()
	needle := []byte(key)
	buf := make([]byte, 1<<20)
	carry := 0
	for {
		n, err := f.Read(buf[carry:])
		if n > 0 {
			if bytes.Contains(buf[:carry+n], needle) {
				return true
			}
			keep := min(len(needle)-1, carry+n)
			copy(buf, buf[carry+n-keep:carry+n])
			carry = keep
		}
		if err != nil {
			return false
		}
	}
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
	parseStateLocked(seenFD)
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
