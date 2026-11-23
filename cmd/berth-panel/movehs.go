package main

// ---------- panel move: taking Headscale along, on the old machine (panelmove owner) ----------

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/panel/panelmove"
	"github.com/evumi/berth/internal/panel/store/backend"
)

// "berth-panel move-headscale" is the old panel machine's part of taking Headscale along.
// The node's agent runs it as root (PanelMoveHeadscale): the panel itself can neither read
// Headscale's keys nor stop its container. Every operation prints one JSON object.
//
//	describe  what runs there, and whether a move can run the same elsewhere; changes nothing
//	image     save the container's image next to the move's snapshots, for the target
//	stop      stop the container for good and seal its directories for the target
//	start     undo stop: start the container again as it ran (the move did not happen)
func moveHeadscaleCommand(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("move-headscale", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	op := fs.String("op", "", "describe, image, stop or start")
	dataDir := fs.String("data-dir", "", "the panel's data directory")
	name := fs.String("container", panelmove.DefaultHeadscaleContainer, "the Headscale container's name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *dataDir == "" || !filepath.IsAbs(*dataDir) {
		return errors.New("move-headscale needs --op and --data-dir")
	}
	if err := backend.RequireSQLite(*dataDir, "berth-panel move-headscale"); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(*dataDir, "berth.db")); err != nil {
		return fmt.Errorf("%s is not a panel data directory: %w", *dataDir, err)
	}
	src := &headscaleSource{docker: mobyHeadscale{}, dataDir: *dataDir, container: *name, hostsFile: "/etc/hosts"}
	ctx := context.Background()
	var res any
	var err error
	switch *op {
	case "describe":
		res, err = src.describe(ctx)
	case "image":
		res, err = src.image(ctx)
	case "stop":
		res, err = struct{}{}, src.stop(ctx)
	case "start":
		res, err = struct{}{}, src.start(ctx)
	default:
		err = errors.New("move-headscale --op must be describe, image, stop or start")
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(res)
}

// headscaleSource is the Headscale next to the old panel.
type headscaleSource struct {
	docker    headscaleDocker
	dataDir   string // the panel's
	container string
	hostsFile string
}

// headscaleStopped is how the container ran before a switch stopped it.
type headscaleStopped struct {
	Container  string `json:"container"`
	Running    bool   `json:"running"`
	Restart    string `json:"restart"`
	RestartMax int    `json:"restart_max"`
}

// loopbackHosts are the names a hosts file maps to a loopback address, the usual ones aside.
func loopbackHosts(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	self, _ := os.Hostname()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "#")
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if addr, err := netip.ParseAddr(fields[0]); err != nil || !addr.IsLoopback() {
			continue
		}
		for _, name := range fields[1:] {
			name = strings.ToLower(name)
			if strings.HasPrefix(name, "localhost") || strings.HasPrefix(name, "ip6-") || name == strings.ToLower(self) || slices.Contains(out, name) {
				continue
			}
			out = append(out, name)
		}
	}
	return out
}

func (h *headscaleSource) describe(ctx context.Context) (*panelmove.HeadscaleDescription, error) {
	d := &panelmove.HeadscaleDescription{Container: h.container, LoopbackHosts: loopbackHosts(h.hostsFile)}
	c, err := h.docker.Inspect(ctx, h.container)
	if errors.Is(err, errNoHeadscale) {
		return d, nil
	}
	if err != nil {
		return nil, err
	}
	d.Found, d.Running, d.Spec, d.Unsupported = true, c.Running, &c.Spec, c.Unsupported
	if was, err := h.stoppedByMove(ctx); err == nil && was != nil {
		d.StoppedByMove = true
	}
	if len(c.Spec.Mounts) == 0 {
		d.Unsupported = append(d.Unsupported, "it mounts no host directory, so its database and keys live in the container itself")
	}
	for _, root := range c.Spec.Roots() {
		if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
			d.Unsupported = append(d.Unsupported, "it mounts "+root)
		}
	}
	if outer, inner := panelmove.NestedHeadscaleRoots(c.Spec.Roots()); outer != "" {
		d.Unsupported = append(d.Unsupported, "it mounts "+inner+", which lies inside "+outer+", another of its mounts")
	}
	if len(d.Unsupported) == 0 {
		size, err := panelmove.HeadscaleDataSize(c.Spec.Roots())
		switch {
		case err != nil:
			d.Unsupported = append(d.Unsupported, "its directories cannot be copied: "+err.Error())
		case size > panelmove.MaxHeadscaleData:
			d.Unsupported = append(d.Unsupported, fmt.Sprintf("its directories hold %d MiB, more than the %d MiB a move carries", size>>20, panelmove.MaxHeadscaleData>>20))
		}
		d.DataBytes = size
	}
	return d, nil
}

// The move's files are in the panel's data directory, which the panel's user can write. This
// process is root: it never follows a symbolic link there, neither when it writes nor when
// it changes an owner, and what it seals is decided by what Docker says the container mounts,
// never by a file in that directory.

// owner is the panel's user: the data directory's owner (ok false: this process is not root,
// nothing is handed over).
func (h *headscaleSource) owner() (uid, gid int, ok bool) {
	st, err := os.Lstat(h.dataDir)
	if err != nil || !st.IsDir() || os.Geteuid() != 0 {
		return 0, 0, false
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int(sys.Uid), int(sys.Gid), true
}

// moveDir is the move's directory, made if missing; a symbolic link in its place is refused.
func (h *headscaleSource) moveDir() (string, error) {
	dir := filepath.Dir(panelmove.HeadscaleFile(h.dataDir, "info"))
	st, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return "", err
		}
		if uid, gid, ok := h.owner(); ok {
			if err := os.Lchown(dir, uid, gid); err != nil {
				return "", err
			}
		}
		return dir, nil
	}
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	return dir, nil
}

// create makes a new file of the move for writing. Whatever had the name (a symbolic link
// too) is unlinked first, and the open neither follows a link nor reuses a file.
func (h *headscaleSource) create(path string) (*os.File, error) {
	if _, err := h.moveDir(); err != nil {
		return nil, err
	}
	if st, err := os.Lstat(path); err == nil && st.IsDir() {
		return nil, fmt.Errorf("%s is a directory", path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if uid, gid, ok := h.owner(); ok {
		if err := f.Chown(uid, gid); err != nil {
			f.Close()
			_ = os.Remove(path)
			return nil, err
		}
	}
	return f, nil
}

func (h *headscaleSource) write(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := h.create(tmp)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		if st, serr := os.Lstat(path); serr == nil && st.IsDir() {
			err = fmt.Errorf("%s is a directory", path)
		}
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// read reads a regular file of the move, never through a symbolic link (nil, nil: none).
func (h *headscaleSource) read(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	return io.ReadAll(io.LimitReader(f, panelmove.MaxHeadscaleData+(1<<20)))
}

func (h *headscaleSource) exists(which string) bool {
	st, err := os.Lstat(panelmove.HeadscaleFile(h.dataDir, which))
	return err == nil && st.Mode().IsRegular()
}

// lock serializes stop and start: the panel may give up waiting for a stop and ask for a
// start while the stop still runs. The start then waits and undoes all of it.
func (h *headscaleSource) lock() (func(), error) {
	if _, err := h.moveDir(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(panelmove.HeadscaleFile(h.dataDir, "lock"), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// info is the Headscale this data directory's move takes along (nil: none).
func (h *headscaleSource) info() *panelmove.HeadscaleInfo {
	b, err := h.read(panelmove.HeadscaleFile(h.dataDir, "info"))
	if err != nil || b == nil {
		return nil
	}
	var info panelmove.HeadscaleInfo
	if json.Unmarshal(b, &info) != nil || info.Container == "" {
		return nil
	}
	return &info
}

// image saves the container's image where the panel serves it to the target, and records
// what the target needs to run the container.
func (h *headscaleSource) image(ctx context.Context) (*panelmove.HeadscaleInfo, error) {
	d, err := h.describe(ctx)
	if err != nil {
		return nil, err
	}
	if !d.Movable() {
		why := d.Unsupported
		if !d.Found {
			why = []string{"there is no such container"}
		}
		return nil, fmt.Errorf("container %s cannot be moved: %s", h.container, strings.Join(why, "; "))
	}
	unlock, err := h.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	path := panelmove.HeadscaleFile(h.dataDir, "image")
	f, err := h.create(path + ".tmp")
	if err != nil {
		return nil, err
	}
	defer os.Remove(path + ".tmp")
	sum := sha256.New()
	cw := &countWriter{w: io.MultiWriter(f, sum)}
	err = h.docker.SaveImage(ctx, d.Spec.ImageID, cw)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && cw.n == 0 {
		err = errors.New("Docker saved an empty image")
	}
	if err != nil {
		return nil, fmt.Errorf("save the image of %s: %w", h.container, err)
	}
	if st, err := os.Lstat(path); err == nil && st.IsDir() {
		return nil, fmt.Errorf("%s is a directory", path)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return nil, err
	}
	info := &panelmove.HeadscaleInfo{Container: h.container, Spec: *d.Spec, ImageSHA256: hex.EncodeToString(sum.Sum(nil)), ImageBytes: cw.n, LoopbackHosts: d.LoopbackHosts}
	b, err := json.Marshal(info)
	if err != nil {
		return nil, err
	}
	return info, h.write(panelmove.HeadscaleFile(h.dataDir, "info"), b)
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// stop is the switch: the container stops for good, then its directories are sealed for the
// target with the move's key. How it ran is recorded first, so whatever happens after the
// stop can be undone by start. Nothing of Headscale's own is changed or removed.
func (h *headscaleSource) stop(ctx context.Context) error {
	unlock, err := h.lock()
	if err != nil {
		return err
	}
	defer unlock()
	return h.stopLocked(ctx)
}

func (h *headscaleSource) stopLocked(ctx context.Context) (err error) {
	if info := h.info(); info == nil || info.Container != h.container {
		return errors.New("this move does not take a Headscale along")
	}
	key, err := h.read(filepath.Join(h.dataDir, "panel-move.key"))
	if err != nil || len(key) != sha256.Size {
		return errors.New("the move's key is not in the panel's data directory")
	}
	defer clear(key)
	// What is sealed is what Docker says the container mounts now, checked again.
	d, err := h.describe(ctx)
	if err != nil {
		return err
	}
	if !d.Movable() {
		return fmt.Errorf("container %s can no longer be moved: %s", h.container, strings.Join(append([]string{"how it runs changed since the move was prepared"}, d.Unsupported...), "; "))
	}
	marker := panelmove.HeadscaleFile(h.dataDir, "stopped")
	if !h.exists("stopped") {
		// Not again on a repeated stop: the record must stay how it ran before the first.
		rec := headscaleStopped{Container: h.container, Running: d.Running, Restart: d.Spec.Restart, RestartMax: d.Spec.RestartMax}
		// An earlier stop whose record was lost already cleared the policy: what is kept is
		// how it ran before that one.
		if was, err := h.stoppedByMove(ctx); err == nil && was != nil {
			rec.Running, rec.Restart, rec.RestartMax = was.Running, was.Restart, was.RestartMax
		}
		b, _ := json.Marshal(rec)
		f, err := h.create(marker)
		if err != nil {
			return err
		}
		_, err = f.Write(b)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	defer func() {
		if err != nil {
			if serr := h.startLocked(context.WithoutCancel(ctx)); serr != nil {
				err = fmt.Errorf("%w; Headscale could not be started again (%v): start container %s by hand", err, serr, h.container)
			}
		}
	}()
	if err := h.docker.Stop(ctx, h.container); err != nil {
		return fmt.Errorf("stop %s: %w", h.container, err)
	}
	sealed, err := panelmove.SealHeadscale(d.Spec.Roots(), key)
	if err != nil {
		return fmt.Errorf("copy Headscale's directories: %w", err)
	}
	return h.write(panelmove.HeadscaleFile(h.dataDir, "final"), sealed)
}

// start undoes stop. It waits for a stop that still runs.
func (h *headscaleSource) start(ctx context.Context) error {
	unlock, err := h.lock()
	if err != nil {
		return err
	}
	defer unlock()
	return h.startLocked(ctx)
}

// stoppedByMove is how the container ran before this move stopped it (nil: this move did not
// stop it, as far as its record and the container itself say). The record decides; without
// one, a container that does not run although a sealed copy of its data exists, or whose
// restart policy the stop cleared, was stopped by a move whose record was lost.
func (h *headscaleSource) stoppedByMove(ctx context.Context) (*headscaleStopped, error) {
	b, err := h.read(panelmove.HeadscaleFile(h.dataDir, "stopped"))
	if err != nil {
		return nil, err
	}
	if b != nil {
		var was headscaleStopped
		if err := json.Unmarshal(b, &was); err != nil || was.Container == "" {
			return nil, errors.New("the record of the stopped Headscale is unreadable")
		}
		return &was, nil
	}
	info := h.info()
	if info == nil {
		return nil, nil
	}
	c, err := h.docker.Inspect(ctx, info.Container)
	if errors.Is(err, errNoHeadscale) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Its restart policy is still the one the stop left (running or not: the operator may
	// have started it by hand), or it does not run and a sealed copy of its data lies here.
	cleared := c.Spec.Restart == "no" && info.Spec.Restart != "" && info.Spec.Restart != "no"
	if !cleared && (c.Running || !h.exists("final")) {
		return nil, nil
	}
	return &headscaleStopped{Container: info.Container, Running: true, Restart: info.Spec.Restart, RestartMax: info.Spec.RestartMax}, nil
}

func (h *headscaleSource) startLocked(ctx context.Context) error {
	was, err := h.stoppedByMove(ctx)
	if err != nil {
		return err
	}
	// The copy first: once Headscale writes again, it is no longer its data.
	if err := os.Remove(panelmove.HeadscaleFile(h.dataDir, "final")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	marker := panelmove.HeadscaleFile(h.dataDir, "stopped")
	if was == nil {
		return nil
	}
	if was.Running {
		if err := h.docker.Start(ctx, was.Container, was.Restart, was.RestartMax); err != nil {
			return fmt.Errorf("start %s: %w", was.Container, err)
		}
	}
	// A container that did not run before the switch either is not started. Its restart
	// policy stays cleared: a container that is stopped by hand does not restart anyway.
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ---------- "retire --undo": a move given up after the switch ----------

// headscaleAnswerer reports whether something answers for a mesh name at an address
// (TLS on 443 with the name as SNI): the target's copy of Headscale behind its ingress.
type headscaleAnswerer func(ctx context.Context, name, addr string) bool

func headscaleAnswersAt(ctx context.Context, name, addr string) bool {
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{ServerName: name, InsecureSkipVerify: true}, // liveness only: nothing is sent or trusted
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 4 * time.Second}).DialContext(ctx, network, net.JoinHostPort(addr, "443"))
			}}}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+name+"/health", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// checkUndoHeadscale decides, before a retirement is undone, whether the Headscale a move
// stopped here may be started again. The target may run its copy already (it starts
// Headscale before the panel, and the panel may be what failed): two Headscales must never
// serve one mesh. When the target's copy answers the undo is refused; when it cannot be
// told, the operator must say that it does not run (confirm).
func checkUndoHeadscale(ctx context.Context, dataDir string, docker headscaleDocker, confirm bool, answers headscaleAnswerer) (stopped bool, err error) {
	src := &headscaleSource{docker: docker, dataDir: dataDir}
	if !src.exists("stopped") && !(src.exists("final") && src.info() != nil) {
		return false, nil
	}
	name := panelmove.DefaultHeadscaleContainer
	if info := src.info(); info != nil {
		name = info.Container
	}
	// It runs here already (the operator started it by hand): nothing is started, so there
	// is nothing to ask the target. Asking would even mislead: the target's ingress may still
	// pass the mesh's names on to this machine, and the answer would be this Headscale's own.
	// Only its restart policy, which the stop cleared, is put back.
	if c, err := docker.Inspect(ctx, name); err == nil && c.Running {
		fmt.Fprintln(os.Stderr, "Headscale ("+name+") already runs on this machine, so the target was not asked whether it runs one too. If the move's target machine has a copy of it running, two would serve the mesh: make sure it has none (docker ps -a --filter name="+name+" there, docker rm -f "+name+") before the nodes are let back in.")
		return true, nil
	}
	var probe panelmove.HeadscaleProbe
	if b, _ := src.read(panelmove.HeadscaleFile(dataDir, "probe")); b != nil {
		_ = json.Unmarshal(b, &probe)
	}
	for _, n := range probe.Names {
		for _, addr := range probe.Addrs {
			if answers(ctx, n, addr) {
				return true, fmt.Errorf("the move stopped Headscale (container %s) on this machine, and a Headscale answers for %s at the move's target (%s) while this one is stopped: the target's copy runs. Two Headscales must never serve the same mesh. On the target, check with \"docker ps --filter name=%s\" and remove its container (docker rm -f %s), then run this command again; nothing was changed here", name, n, addr, name, name)
			}
		}
	}
	if !confirm {
		return true, fmt.Errorf("the move stopped Headscale (container %s) on this machine, and it cannot be told from here whether the move's target runs its copy (no answer for the mesh's names there says little: the target's ingress gets those routes only from a panel that runs). On the target, \"docker ps -a --filter name=%s\" must list no running container; remove one that is listed (docker rm -f %s). Then run this command with --start-headscale; nothing was changed here", name, name, name)
	}
	return true, nil
}

// restartStoppedHeadscale starts the Headscale a move stopped on this machine.
func restartStoppedHeadscale(ctx context.Context, dataDir string, docker headscaleDocker, out io.Writer) error {
	src := &headscaleSource{docker: docker, dataDir: dataDir}
	was, err := src.stoppedByMove(ctx)
	if err != nil || was == nil {
		return err
	}
	src.container = was.Container
	if err := src.start(ctx); err != nil {
		return fmt.Errorf("start Headscale again (as root: docker start %s): %w", was.Container, err)
	}
	_, err = fmt.Fprintf(out, "Headscale (container %s) runs here again.\n", was.Container)
	return err
}
