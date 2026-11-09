package handover

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// StateEnvKey names the descriptor of the sealed, anonymous manifest (a memfd) that carries the
// stashed bundles: their names, descriptor numbers and opaque state. The environment only holds
// that one number, so a large state never meets the exec size limits and never shows up in
// /proc/<pid>/environ.
const StateEnvKey = "BERTH_HANDOVER_STATE"

// maxStateSize bounds the manifest the next process reads (50k forwarded sessions are a few MB).
const maxStateSize = 256 << 20

// bundle is a set of sockets plus an opaque state blob handed over under one name.
type bundle struct {
	files []*os.File
	state []byte
}

type manifest struct {
	V       int              `json:"v"`
	Bundles []manifestBundle `json:"bundles"`
}

type manifestBundle struct {
	Name  string `json:"name"`
	FDs   []int  `json:"fds"`
	State []byte `json:"state,omitempty"`
}

var (
	stashed          map[string]bundle // waiting for Exec
	inheritedBundles map[string]bundle // from the previous process, not taken yet
)

func validName(name string) bool {
	return name != "" && !strings.ContainsAny(name, "=, \t\r\n")
}

// Stash hands files (listening or connected TCP sockets, UDP sockets) and state to the next
// process under name, where Take returns them. Exec passes them; it owns them from now on and
// closes them if the exec fails. Stash keeps the descriptors close-on-exec: only Exec makes them
// inheritable, just before replacing the process. On error the caller still owns files.
func Stash(name string, files []*os.File, state []byte) error {
	if !validName(name) {
		return fmt.Errorf("handover: invalid bundle name %q", name)
	}
	if !bundlesSupported {
		return errors.New("handover: socket bundles are not supported on this platform")
	}
	for i, f := range files {
		if f == nil {
			return fmt.Errorf("handover: %s: file %d is nil", name, i)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if stashed == nil {
		stashed = map[string]bundle{}
	}
	if _, dup := stashed[name]; dup {
		return fmt.Errorf("handover: bundle %q already stashed", name)
	}
	stashed[name] = bundle{files: append([]*os.File(nil), files...), state: append([]byte(nil), state...)}
	return nil
}

// Take returns what the previous process stashed under name: the files in the order they were
// stashed (an entry is nil when that descriptor did not arrive as a TCP or UDP socket) and the
// state. ok is false when nothing was handed over under name. The caller owns the files; the
// descriptors are close-on-exec again.
func Take(name string) (files []*os.File, state []byte, ok bool) {
	mu.Lock()
	defer mu.Unlock()
	parseLocked()
	b, ok := inheritedBundles[name]
	if !ok {
		return nil, nil, false
	}
	delete(inheritedBundles, name)
	return b.files, b.state, true
}

// stashedLocked builds the manifest for Exec and lists every descriptor it passes.
func stashedLocked() (data []byte, fds []uintptr, err error) {
	if len(stashed) == 0 {
		return nil, nil, nil
	}
	m := manifest{V: 1}
	for name, b := range stashed {
		mb := manifestBundle{Name: name, FDs: make([]int, len(b.files)), State: b.state}
		for i, f := range b.files {
			mb.FDs[i] = int(f.Fd())
			fds = append(fds, f.Fd())
		}
		m.Bundles = append(m.Bundles, mb)
	}
	data, err = json.Marshal(m)
	if err != nil {
		return nil, nil, err
	}
	if len(data) > maxStateSize {
		return nil, nil, fmt.Errorf("handover: state of %d bytes exceeds %d", len(data), maxStateSize)
	}
	return data, fds, nil
}

func closeStashedLocked() {
	for name, b := range stashed {
		for _, f := range b.files {
			_ = f.Close()
		}
		delete(stashed, name)
	}
}

// parseStateLocked adopts the bundles listed in the manifest the previous process passed.
func parseStateLocked(seenFD map[uint64]bool) {
	inheritedBundles = map[string]bundle{}
	v := os.Getenv(StateEnvKey)
	_ = os.Unsetenv(StateEnvKey)
	if v == "" || strings.Trim(v, "0123456789") != "" {
		return
	}
	fd, err := strconv.ParseUint(v, 10, strconv.IntSize-1)
	if err != nil || fd < 3 || seenFD[fd] {
		return
	}
	data, ok := readStateFile(uintptr(fd))
	if !ok {
		return
	}
	seenFD[fd] = true
	wasInherited = true
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil || m.V != 1 {
		return
	}
	for _, mb := range m.Bundles {
		dupName := !validName(mb.Name)
		if _, ok := inheritedBundles[mb.Name]; ok {
			dupName = true
		}
		files := make([]*os.File, len(mb.FDs))
		for i, n := range mb.FDs {
			if n < 3 || seenFD[uint64(n)] {
				continue
			}
			f := adoptSocket(uintptr(n), mb.Name, true)
			if f == nil {
				continue
			}
			seenFD[uint64(n)] = true
			if dupName {
				_ = f.Close()
				continue
			}
			files[i] = f
		}
		if !dupName {
			inheritedBundles[mb.Name] = bundle{files: files, state: mb.State}
		}
	}
}
