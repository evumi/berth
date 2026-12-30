package main

// ---------- panel move: taking Headscale along, on the target (panelmove owner) ----------

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/panel/panelmove"
)

// Headscale moves with the panel. Before the switch this node only loads the container's
// image and checks that nothing is in the way, so the switch (which stops Headscale on the
// old machine) does not find out afterwards that it cannot run here. After the switch, and
// only from the copy the old machine sealed after its Headscale stopped, the directories are
// written and the container started, before the panel is: the panel's first act is to talk
// to it. The two Headscales never run at the same time.

// headscaleMarker, next to the status file, names the move whose Headscale directories this
// move-in is writing: a rerun may replace them, never anything that was here before.
func headscaleMarker(statusFile string) string { return statusFile + ".headscale" }

func (a *autoMoveIn) headscaleStatus(state string, err error) {
	a.mu.Lock()
	a.cur.Headscale = &panelmove.HeadscaleProgress{State: state}
	if err != nil {
		a.cur.Headscale = &panelmove.HeadscaleProgress{State: "failed", Error: err.Error()}
	}
	a.writeStatus()
	a.mu.Unlock()
}

// headscaleRecord is what this move-in put on the node for Headscale, written before any of
// it: a rerun may replace it, and a cancelled move removes exactly it.
type headscaleRecord struct {
	MoveID    string   `json:"move_id"`
	Container string   `json:"container"`
	Roots     []string `json:"roots"`
	// HostsLine is the line added to the hosts file ("": none).
	HostsLine string `json:"hosts_line,omitempty"`
	// ImageName is the name the loaded image was given ("": none yet).
	ImageName string `json:"image_name,omitempty"`
	// Wrote: the directories under Roots are this move-in's. False while only the image was
	// loaded (before the switch): nothing at those paths is this move's then.
	Wrote bool `json:"wrote,omitempty"`
}

func readHeadscaleRecord(statusFile string) *headscaleRecord {
	b, err := os.ReadFile(headscaleMarker(statusFile))
	if err != nil {
		return nil
	}
	var rec headscaleRecord
	if json.Unmarshal(b, &rec) != nil || rec.MoveID == "" {
		return nil
	}
	return &rec
}

// ownsHeadscale reports whether this move-in already wrote Headscale's directories here.
func (a *autoMoveIn) ownsHeadscale(b *panelmove.Bundle) bool {
	if a.statusFile == "" || b.MoveID == "" {
		return false
	}
	rec := readHeadscaleRecord(a.statusFile)
	return rec != nil && rec.MoveID == b.MoveID && rec.Wrote
}

func (a *autoMoveIn) writeHeadscaleRecord(rec headscaleRecord) error {
	if a.statusFile == "" {
		return nil
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return os.WriteFile(headscaleMarker(a.statusFile), raw, 0o600)
}

// headscaleImageTag is the name this move's loaded image gets.
func headscaleImageTag(moveID string) string {
	tag := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.' {
			return r
		}
		return '_'
	}, strings.ToLower(moveID))
	if tag == "" {
		tag = "move"
	}
	return panelmove.HeadscaleImageRepo + ":" + tag
}

// ensureHeadscaleImage loads the image from the old panel when Docker does not have it (it
// was never loaded, or node cleanup removed it since: an image loaded by its ID has no name
// and no container yet) and names it, so cleanup keeps it.
func (a *autoMoveIn) ensureHeadscaleImage(ctx context.Context, b *panelmove.Bundle, bearer string) error {
	info := b.Headscale
	have, err := a.headscale.HasImage(ctx, info.Spec.ImageID)
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	if !have {
		if err := a.loadHeadscaleImage(ctx, info, bearer); err != nil {
			return err
		}
	}
	// Recorded before it is given: a cancelled move takes exactly this name away again.
	if rec := readHeadscaleRecord(a.statusFile); rec == nil || rec.MoveID != b.MoveID {
		if err := a.writeHeadscaleRecord(headscaleRecord{MoveID: b.MoveID, Container: info.Container, ImageName: headscaleImageTag(b.MoveID)}); err != nil {
			return err
		}
	}
	if err := a.headscale.TagImage(ctx, info.Spec.ImageID, headscaleImageTag(b.MoveID)); err != nil {
		return fmt.Errorf("name Headscale's image: %w", err)
	}
	return nil
}

// undoHeadscale is "move-in --undo-headscale": the agent runs it when a move is cancelled
// (or given up after the switch, before the panel started here). Only what this move-in
// recorded as its own is removed: its container, its directories, its hosts line.
func undoHeadscale(ctx context.Context, statusFile, fsRoot string, docker headscaleDocker) error {
	rec := readHeadscaleRecord(statusFile)
	if rec == nil {
		return nil // this move put no Headscale here
	}
	c, err := docker.Inspect(ctx, rec.Container)
	switch {
	case err == nil && c.MoveID == rec.MoveID:
		if err := docker.Remove(ctx, rec.Container); err != nil {
			return fmt.Errorf("remove container %s: %w", rec.Container, err)
		}
	case err == nil:
		return fmt.Errorf("container %s on this node is not this move's; it was left alone, and so were Headscale's directories", rec.Container)
	case !errors.Is(err, errNoHeadscale):
		return fmt.Errorf("docker: %w", err)
	}
	for _, root := range rec.Roots {
		if !rec.Wrote {
			break
		}
		if clean := filepath.Clean(root); filepath.IsAbs(clean) && clean == root && strings.Count(clean, "/") >= 2 {
			if err := os.RemoveAll(filepath.Join(fsRoot, clean)); err != nil {
				return err
			}
		}
	}
	if rec.HostsLine != "" {
		path := filepath.Join(fsRoot, "/etc/hosts")
		if old, err := os.ReadFile(path); err == nil {
			var kept []string
			for _, line := range strings.SplitAfter(string(old), "\n") {
				if strings.TrimRight(line, "\n") != rec.HostsLine {
					kept = append(kept, line)
				}
			}
			if err := os.WriteFile(path, []byte(strings.Join(kept, "")), 0o644); err != nil {
				return err
			}
		}
	}
	// The image this move-in loaded: its name goes, and Docker deletes the image with it
	// unless something else on the node uses it.
	if strings.HasPrefix(rec.ImageName, panelmove.HeadscaleImageRepo+":") {
		if err := docker.RemoveImageName(ctx, rec.ImageName); err != nil {
			return fmt.Errorf("remove the image name %s: %w", rec.ImageName, err)
		}
	}
	return os.Remove(headscaleMarker(statusFile))
}

// prepareHeadscale is the part before the switch: nothing of Headscale's may be on this node
// already, and its image is loaded from the old panel (never pulled).
func (a *autoMoveIn) prepareHeadscale(ctx context.Context, b *panelmove.Bundle, bearer string) (err error) {
	info := b.Headscale
	if info == nil {
		return nil
	}
	if a.headscale == nil {
		return errors.New("this move takes Headscale along, and this program cannot run it here")
	}
	a.headscaleStatus("image", nil)
	defer func() {
		if err != nil {
			a.headscaleStatus("failed", err)
		}
	}()
	c, err := a.headscale.Inspect(ctx, info.Container)
	switch {
	case err == nil && c.MoveID == b.MoveID && b.MoveID != "":
		// This move-in created it (a rerun after the switch).
		a.headscaleStatus("ready", nil)
		return nil
	case err == nil:
		return fmt.Errorf("a container named %s already exists on this node (an earlier Headscale?); remove it and move its directories away, then cancel and prepare the move again", info.Container)
	case !errors.Is(err, errNoHeadscale):
		return fmt.Errorf("docker: %w", err)
	}
	if !a.ownsHeadscale(b) {
		for _, root := range info.Spec.Roots() {
			if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
				return fmt.Errorf("refusing Headscale directory %q", root)
			}
			if _, err := os.Lstat(a.path(root)); err == nil {
				return fmt.Errorf("%s already exists on this node (an earlier Headscale's data?); move it away, then cancel and prepare the move again", root)
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	// The ports it publishes must be free: found out now, not when it is started after the
	// switch.
	for _, p := range info.Spec.Ports {
		_, proto, _ := strings.Cut(p.Container, "/")
		if proto == "" {
			proto = "tcp"
		}
		addr := net.JoinHostPort(p.HostIP, p.HostPort)
		check := a.portFree
		if check == nil {
			check = hostPortFree
		}
		if err := check(proto, addr); err != nil {
			return fmt.Errorf("Headscale publishes %s port %s, which is in use on this node: %w", proto, addr, err)
		}
	}
	if err := a.ensureHeadscaleImage(ctx, b, bearer); err != nil {
		return err
	}
	a.headscaleStatus("ready", nil)
	return nil
}

// hostPortFree binds the port for a moment. A specific address must be one of this host's: on a
// mesh node binding any other succeeds too (net.ipv4.ip_nonlocal_bind, internal/agent/meshboot.go).
func hostPortFree(network, addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip != nil && !ip.IsUnspecified() && !ip.IsLoopback() {
		own, err := net.InterfaceAddrs()
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(own, func(a net.Addr) bool { n, ok := a.(*net.IPNet); return ok && n.IP.Equal(ip) }) {
			return fmt.Errorf("%s is not an address of this node", host)
		}
	}
	switch network {
	case "udp":
		c, err := net.ListenPacket("udp", addr)
		if err != nil {
			return err
		}
		return c.Close()
	case "tcp":
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		return l.Close()
	}
	return nil // sctp and the like: not checked
}

func (a *autoMoveIn) loadHeadscaleImage(ctx context.Context, info *panelmove.HeadscaleInfo, bearer string) error {
	dir := os.TempDir()
	if a.statusFile != "" {
		dir = filepath.Dir(a.statusFile)
	}
	tmp, err := os.CreateTemp(dir, ".berth-headscale-image-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	wait := 2 * time.Minute
	if a.registryFinal > 0 && a.registryFinal < wait {
		wait = a.registryFinal
	}
	if err := a.fetch(ctx, "headscale-image", bearer, tmp, time.Now().Add(wait)); err != nil {
		return fmt.Errorf("fetch Headscale's image from the old panel: %w", err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	sum := sha256.New()
	if _, err := io.Copy(sum, tmp); err != nil {
		return err
	}
	if hex.EncodeToString(sum.Sum(nil)) != info.ImageSHA256 {
		return errors.New("Headscale's image is not the one the old panel saved (digest mismatch)")
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := a.headscale.LoadImage(ctx, tmp); err != nil {
		return fmt.Errorf("load Headscale's image: %w", err)
	}
	have, err := a.headscale.HasImage(ctx, info.Spec.ImageID)
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	if !have {
		return fmt.Errorf("Docker loaded Headscale's image, but not as %s; load the image on this node by hand, then cancel and prepare the move again", info.Spec.ImageID)
	}
	return nil
}

// installHeadscale is the part after the switch, before the panel starts here: the old
// Headscale stopped, and what it left is the only data this one starts from.
func (a *autoMoveIn) installHeadscale(ctx context.Context, b *panelmove.Bundle, bearer string, key []byte) (err error) {
	info := b.Headscale
	if info == nil {
		return nil
	}
	if a.headscale == nil {
		return errors.New("this move takes Headscale along, and this program cannot run it here")
	}
	a.headscaleStatus("installing", nil)
	defer func() {
		if err != nil {
			a.headscaleStatus("failed", err)
		}
	}()
	c, err := a.headscale.Inspect(ctx, info.Container)
	switch {
	case err == nil && (c.MoveID != b.MoveID || b.MoveID == ""):
		return fmt.Errorf("a container named %s on this node is not this move's", info.Container)
	case err != nil && !errors.Is(err, errNoHeadscale):
		return fmt.Errorf("docker: %w", err)
	case errors.Is(err, errNoHeadscale):
		// The image was loaded before the switch, which may be long ago: again if it is gone
		// (the retired old panel still serves it), before anything is written.
		if err := a.ensureHeadscaleImage(ctx, b, bearer); err != nil {
			return err
		}
		if err := a.writeHeadscale(ctx, b, bearer, key); err != nil {
			return err
		}
		if err := a.headscale.Create(ctx, info.Container, info.Spec, b.MoveID); err != nil {
			return fmt.Errorf("create container %s: %w", info.Container, err)
		}
		c = &headscaleContainer{Spec: info.Spec}
	}
	if !c.Running {
		if err := a.headscale.Start(ctx, info.Container, "", 0); err != nil {
			return fmt.Errorf("start container %s: %w", info.Container, err)
		}
	}
	if err := a.headscaleAnswers(ctx, b); err != nil {
		return err
	}
	a.headscaleStatus("running", nil)
	return nil
}

// writeHeadscale fetches the sealed directories from the retired old panel and writes them
// at the paths they had there.
func (a *autoMoveIn) writeHeadscale(ctx context.Context, b *panelmove.Bundle, bearer string, key []byte) error {
	info := b.Headscale
	var sealed bytes.Buffer
	if err := a.fetch(ctx, "headscale", bearer, &sealed, time.Now().Add(a.headscaleWait())); err != nil {
		return fmt.Errorf("fetch Headscale's data from the old panel: %w", err)
	}
	plain, err := panelmove.OpenHeadscale(sealed.Bytes(), key)
	if err != nil {
		return err
	}
	roots := info.Spec.Roots()
	owned := a.ownsHeadscale(b)
	for _, root := range roots {
		if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
			return fmt.Errorf("refusing Headscale directory %q", root)
		}
		_, err := os.Lstat(a.path(root))
		if err == nil && !owned {
			return fmt.Errorf("%s already exists on this node and is not this move's", root)
		}
	}
	if a.statusFile != "" {
		rec := headscaleRecord{MoveID: b.MoveID, Container: info.Container, Roots: roots, ImageName: headscaleImageTag(b.MoveID), Wrote: true}
		if prev := readHeadscaleRecord(a.statusFile); prev != nil && prev.MoveID == b.MoveID {
			rec.HostsLine = prev.HostsLine // a rerun: the line of the first attempt is still this move's
		}
		if name := headscaleLocalName(b); name != "" && !slices.Contains(loopbackHosts(a.path("/etc/hosts")), name) {
			rec.HostsLine = headscaleHostsLine(name, b.MoveID)
		}
		if err := a.writeHeadscaleRecord(rec); err != nil {
			return err
		}
	}
	for _, root := range roots {
		// What an interrupted attempt of this move-in wrote; nothing else can be here.
		if err := os.RemoveAll(a.path(root)); err != nil {
			return err
		}
	}
	if err := panelmove.ExtractHeadscale(bytes.NewReader(plain), a.root, roots, a.root == "" && os.Geteuid() == 0); err != nil {
		return fmt.Errorf("write Headscale's directories: %w", err)
	}
	return a.mapHeadscaleHost(b)
}

func (a *autoMoveIn) headscaleWait() time.Duration {
	if a.registryFinal > 0 {
		return a.registryFinal
	}
	return 10 * time.Minute
}

// headscaleLocalName is the name the panel calls Headscale by when the old machine resolved
// it to loopback in its hosts file ("": the panel calls an address).
func headscaleLocalName(b *panelmove.Bundle) string {
	u, err := url.Parse(b.MeshControl().URL)
	if err != nil || b.Headscale == nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if _, err := netip.ParseAddr(host); err == nil || !slices.Contains(b.Headscale.LoopbackHosts, host) {
		return ""
	}
	return host
}

// mapHeadscaleHost gives this machine the hosts entry the old one had: the guide has the
// panel call Headscale by its public name, which resolves to loopback on Headscale's machine
// (the certificate names it, and the port is not published).
func (a *autoMoveIn) mapHeadscaleHost(b *panelmove.Bundle) error {
	name := headscaleLocalName(b)
	if name == "" {
		return nil
	}
	path := a.path("/etc/hosts")
	if slices.Contains(loopbackHosts(path), name) {
		return nil
	}
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(old) > 0 && !bytes.HasSuffix(old, []byte("\n")) {
		old = append(old, '\n')
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(old, headscaleHostsLine(name, b.MoveID)+"\n"...), 0o644)
}

func headscaleHostsLine(name, moveID string) string {
	return fmt.Sprintf("127.0.0.1 %s # berth panel move %s: the panel calls Headscale by this name", name, moveID)
}

// headscaleHealthURLs are where Headscale's /health is asked on this machine. named: the
// address the panel calls, when that is this machine (loopback, or a name the hosts file
// maps to it); it is asked as the panel will ask, certificate included. local: otherwise,
// every TCP port the container publishes (or, on the host network, the ports the panel's
// configuration names), on loopback, with and without TLS.
func headscaleHealthURLs(b *panelmove.Bundle) (named string, local []string) {
	mc := b.MeshControl()
	u, err := url.Parse(mc.URL)
	if err == nil && (panelmove.LoopbackURL(mc.URL) || (headscaleLocalName(b) != "" && headscaleLocalName(b) == strings.ToLower(u.Hostname()))) {
		return mc.URL, nil
	}
	add := func(hostport string) {
		for _, scheme := range []string{"https://", "http://"} {
			if !slices.Contains(local, scheme+hostport) {
				local = append(local, scheme+hostport)
			}
		}
	}
	for _, p := range b.Headscale.Spec.Ports {
		if _, proto, _ := strings.Cut(p.Container, "/"); proto != "" && proto != "tcp" {
			continue
		}
		ip := p.HostIP
		if addr, err := netip.ParseAddr(ip); err != nil || addr.IsUnspecified() {
			ip = "127.0.0.1"
		}
		add(net.JoinHostPort(ip, p.HostPort))
	}
	if len(local) == 0 {
		if _, port, err := net.SplitHostPort(mc.TLSBackend); err == nil {
			add(net.JoinHostPort("127.0.0.1", port))
		}
		if err == nil && u != nil {
			port := u.Port()
			if port == "" {
				port = map[string]string{"http": "80"}[u.Scheme]
				if port == "" {
					port = "443"
				}
			}
			add(net.JoinHostPort("127.0.0.1", port))
		}
	}
	return "", local
}

// headscaleHealthy asks one local address for /health: only 200 is Headscale saying it
// serves. The certificate is not checked (it names the public host, not loopback) and
// nothing but the request is sent.
func headscaleHealthy(ctx context.Context, base string) error {
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/health", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		if uerr, ok := errors.AsType[*url.Error](err); ok {
			return uerr.Err
		}
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// headscaleAnswers waits until the container runs and Headscale's /health answers on this
// machine. A container that merely runs is not enough: a Headscale that cannot open its
// database restarts in a loop, and the panel must not be started on that.
func (a *autoMoveIn) headscaleAnswers(ctx context.Context, b *panelmove.Bundle) error {
	info := b.Headscale
	named, local := headscaleHealthURLs(b)
	ask := a.probeMesh
	if ask == nil {
		ask = probeHeadscale
	}
	healthy := a.probeLocal
	if healthy == nil {
		healthy = headscaleHealthy
	}
	deadline := time.Now().Add(a.headscaleStart())
	var last string
	for {
		c, err := a.headscale.Inspect(ctx, info.Container)
		switch {
		case err != nil:
			last = err.Error()
		case !c.Running:
			last = "the container is not running (docker logs " + info.Container + ")"
		case named != "":
			probe := ask(ctx, named)
			if probe.Error == "" {
				return nil
			}
			last = "no answer at " + named + ": " + probe.Error
		case len(local) == 0:
			last = "there is no port on this node to ask its /health at"
		default:
			for _, base := range local {
				err := healthy(ctx, base)
				if err == nil {
					return nil
				}
				last = "no healthy answer at " + base + ": " + err.Error()
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("Headscale did not come up on this node: %s", last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(probePause):
		}
	}
}

func (a *autoMoveIn) headscaleStart() time.Duration {
	if a.headscaleUp > 0 {
		return a.headscaleUp
	}
	return 90 * time.Second
}

// finishHeadscale tells the retired old panel that Headscale runs here: it deletes the
// sealed copy of Headscale's data, the saved image and the move's key. Best effort; the
// recovery guide names the files for an old panel that was not reachable.
func (a *autoMoveIn) finishHeadscale(b *panelmove.Bundle) {
	if b.Headscale == nil {
		return
	}
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	for _, base := range a.from {
		req, err := http.NewRequest(http.MethodPost, base+panelmove.PathPrefix+"headscale-done", nil)
		if err != nil {
			continue
		}
		req.Header.Set("Authorization", "Bearer "+panelmove.TokenBearer(a.token))
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusNoContent {
			return
		}
	}
}
