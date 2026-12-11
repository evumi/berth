package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/disaster"
	"github.com/evumi/berth/internal/panel/panelmove"
)

// moveInCommand is "berth-panel move-in", run on the node a panel moves to: fetch a snapshot
// from the old panel with the move's token and restore it into a new data directory. Stage
// "prep" is the preparatory snapshot a standby starts from; stage "final" waits for the old
// panel to switch and fetches the snapshot it took after it stopped writing.
func moveInCommand(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("move-in", flag.ContinueOnError)
	fs.SetOutput(out)
	var froms multiFlag
	fs.Var(&froms, "from", "the old panel's base URL, e.g. https://panel.example.com or http://100.64.0.1:7000; repeat for several addresses (--auto tries each)")
	auto := fs.Bool("auto", false, "make this machine the panel's new home, start to finish (run as root; the node's agent starts it): fetch the old panel's configuration, install its service, run a standby, and once the old panel has switched restore its final snapshot and run the panel")
	statusFile := fs.String("status-file", "", "--auto: where to keep the progress the node page shows")
	undoHS := fs.Bool("undo-headscale", false, "remove the Headscale a cancelled --auto move-in put on this machine: its container, directories and hosts line (the node's agent runs it; needs --status-file)")
	undoReg := fs.Bool("undo-registry", false, "remove the image registry a cancelled --auto move-in started on this machine (the node's agent runs it; needs --status-file)")
	tokenFile := fs.String("token-file", "", "file holding the move token the old panel showed; never pass the token on the command line")
	output := fs.String("output", "", "new panel data directory to restore into (must not exist)")
	stage := fs.String("stage", "prep", "prep: the preparatory snapshot for a standby; final: the snapshot taken after the old panel switched")
	wait := fs.Duration("wait", 30*time.Minute, "stage final: how long to wait for the old panel to switch")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *undoHS {
		if fs.NArg() != 0 || *statusFile == "" {
			return errors.New("move-in --undo-headscale needs --status-file")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		return undoHeadscale(ctx, *statusFile, "", mobyHeadscale{})
	}
	if *undoReg {
		if fs.NArg() != 0 || *statusFile == "" {
			return errors.New("move-in --undo-registry needs --status-file")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		return undoRegistry(ctx, *statusFile, dockerRegistryHost{})
	}
	if fs.NArg() != 0 || len(froms) == 0 || *tokenFile == "" {
		return errors.New("move-in needs --from and --token-file")
	}
	var bases []string
	for _, f := range froms {
		b, err := moveSource(f)
		if err != nil {
			return err
		}
		bases = append(bases, b)
	}
	base := bases[0]
	raw, err := os.ReadFile(*tokenFile)
	if err != nil {
		return fmt.Errorf("read the move token: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if len(token) < 32 {
		return errors.New("the move token file does not hold a move token")
	}
	if *auto {
		if os.Geteuid() != 0 {
			return errors.New("move-in --auto sets up a system service: run it as root")
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		a := &autoMoveIn{from: bases, token: token, tokenFile: *tokenFile, statusFile: *statusFile, wait: 24 * time.Hour, host: realHost{}, exe: exe, out: out,
			registry: dockerRegistryHost{}, registryRetry: 30 * time.Second, registryFinal: 30 * time.Minute, headscale: mobyHeadscale{}}
		return a.Run(context.Background())
	}
	if *output == "" || (*stage != "prep" && *stage != "final") {
		return errors.New("move-in needs --output and --stage prep|final (or --auto)")
	}
	if _, err := os.Lstat(*output); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s already exists; a snapshot is restored into a new directory", *output)
	}
	if err := os.MkdirAll(filepath.Dir(*output), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(*output), ".berth-move-*.bdr")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	deadline := time.Now().Add(*wait)
	if *stage == "prep" {
		deadline = time.Now().Add(time.Minute)
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline.Add(time.Hour))
	defer cancel()
	if err := fetchSnapshot(ctx, base+panelmove.PathPrefix+*stage, panelmove.TokenBearer(token), tmp, deadline, out); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	key := panelmove.TokenKey(token)
	defer clear(key)
	m, err := disaster.Restore(ctx, tmp.Name(), *output, key)
	if err != nil {
		return fmt.Errorf("restore the snapshot: %w", err)
	}
	if *stage == "prep" {
		if err := disaster.MarkStandbyOnly(*output); err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "Preparatory snapshot restored into %s. Start the panel on it with --standby (BERTH_STANDBY=1): it takes no requests and no agents until the old panel has switched.\n", *output)
		return err
	}
	if copied, serr := panelmove.SyncArchivesFromSource(ctx, nil, base, panelmove.TokenBearer(token), *output); serr != nil {
		fmt.Fprintf(out, "Warning: cold telemetry archives could not be synced from source (%v); run \"berth-panel archive sync-down\" if using S3 or copy <data-dir>/archive/ manually.\n", serr)
	} else if copied > 0 {
		fmt.Fprintf(out, "Synced %d local cold telemetry archive file(s) from source panel.\n", copied)
	}
	_, err = fmt.Fprintf(out, "Final snapshot restored into %s (panel epoch %d). Start the panel on it without --standby: the old panel is retired and the nodes follow this one.\n", *output, m.Epoch)
	return err
}

// moveSource validates the old panel's base URL. The snapshot is encrypted and authenticated
// with a key from the token, so plain HTTP is allowed on private, mesh and loopback addresses
// only to keep the bearer off public networks.
func moveSource(raw string) (string, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.User != nil {
		return "", errors.New("--from must be the old panel's base URL, without a path")
	}
	switch u.Scheme {
	case "https":
	case "http":
		addr, err := netip.ParseAddr(u.Hostname())
		mesh := netip.MustParsePrefix("100.64.0.0/10")
		if err != nil || !(addr.IsLoopback() || addr.IsPrivate() || mesh.Contains(addr)) {
			return "", errors.New("--from with http:// must be a private, mesh or loopback IP address; use https:// otherwise")
		}
	default:
		return "", errors.New("--from must be an http(s) URL")
	}
	return u.String(), nil
}

// fetchSnapshot downloads the snapshot, waiting until deadline while the old panel says it has
// not switched (409) or the snapshot is not ready (503).
func fetchSnapshot(ctx context.Context, target, bearer string, dst io.Writer, deadline time.Time, out io.Writer) error {
	// No answer within a minute is a failed attempt; the download itself may take long.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{Proxy: nil, ResponseHeaderTimeout: time.Minute, DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext, TLSHandshakeTimeout: 10 * time.Second}}
	defer client.CloseIdleConnections()
	said := false
	for {
		if err := resetWriter(dst); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := client.Do(req)
		var status int
		if err == nil {
			status = resp.StatusCode
			if status == http.StatusOK {
				_, err = io.Copy(dst, resp.Body)
				resp.Body.Close()
				if err == nil {
					return nil
				}
				// A download cut short is tried again, from an empty file, until the deadline.
				err = fmt.Errorf("download the snapshot: %w", err)
			} else {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
			}
		}
		switch {
		case status == http.StatusNotFound:
			return errors.New("the old panel has no move for this token (wrong token, or the move was cancelled)")
		case err == nil && status != http.StatusConflict && status != http.StatusServiceUnavailable:
			return fmt.Errorf("the old panel answered HTTP %d", status)
		case time.Now().After(deadline):
			if err != nil && status == http.StatusOK {
				return err
			}
			if err != nil {
				return fmt.Errorf("the old panel is unreachable: %w", err)
			}
			return errors.New("the old panel did not switch in time; run the command again after switching")
		}
		// Unreachable for a moment is expected: the old panel restarts into its retired state.
		if !said {
			fmt.Fprintln(out, "Waiting for the old panel's snapshot (switch the panel on the node page)...")
			said = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// panelRuntime is how this panel was started, for the node it moves to.
func panelRuntime(c config) *panelmove.Runtime {
	rt := &panelmove.Runtime{Version: version, Arch: runtime.GOARCH, DataDir: c.dataDir, Args: os.Args[1:], Environ: os.Environ(), AgentBinDir: agentBinDir(c)}
	rt.Exe, _ = os.Executable()
	if u, err := user.Current(); err == nil {
		rt.User = u.Username
	}
	return rt
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// serveMoveOnMesh serves a move's snapshot paths on this panel's mesh address while a move
// exists and the panel's own listener would not answer there (it is loopback only, or the
// panel is retired and the ingress relays no longer forward to it). Nothing else is served on
// that listener, and it is closed when the move is gone.
func serveMoveOnMesh(ctx context.Context, dataDir, httpAddr string, h http.Handler, log *slog.Logger) {
	host, _, _ := net.SplitHostPort(httpAddr)
	if addr, err := netip.ParseAddr(host); err != nil || !addr.IsLoopback() {
		return // 0.0.0.0 or the mesh address itself: the main listener already answers there
	}
	only := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, panelmove.PathPrefix) {
			http.NotFound(w, r)
			return
		}
		h.ServeHTTP(w, r)
	})
	var srv *http.Server
	var on string
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		want := panelmove.MeshListen(dataDir)
		if want != on && srv != nil {
			_ = srv.Close()
			srv, on = nil, ""
		}
		if want != "" && srv == nil {
			if ln, err := net.Listen("tcp", want); err == nil {
				srv, on = &http.Server{Handler: only, ReadHeaderTimeout: 10 * time.Second}, want
				go func(s *http.Server) { _ = s.Serve(ln) }(srv)
				log.Info("panel move: serving the snapshots on the mesh address", "addr", want)
			}
		}
		select {
		case <-ctx.Done():
			if srv != nil {
				_ = srv.Close()
			}
			return
		case <-t.C:
		}
	}
}

// meshControl is how this panel reaches Headscale.
func meshControl(c config) panelmove.MeshControl {
	return panelmove.MeshControl{URL: c.multi.headscaleURL, LoginServer: c.multi.loginServer,
		Passthrough: c.edge.headscaleHost != "" || c.edge.derpHost != "", TLSBackend: c.edge.headscaleBackend}
}

// meshOffline is what shutting this machine down after the move costs, in every setup where
// Headscale runs on it.
const meshOffline = " This Headscale does not move: if this machine is shut down or removed after the move, the mesh loses its control plane. Nodes keep the connections they have for a while, but no node can join or rejoin, a node that restarts stays off the mesh, keys are not renewed and the mesh policy cannot change; nodes that relay through Headscale's DERP lose each other at once. Move Headscale (its database, keys and public name) before retiring this machine (docs/RECOVERY.md)."

// meshMoveFacts collects what the checks and notes around a move are written from. describe:
// ask this machine's agent what Headscale runs here (the old panel's side only).
func meshMoveFacts(ctx context.Context, c config, s *panelmove.State, hs *headscaleMover, nodes func(context.Context) ([]core.Node, error), lookup func(string) meshAnswer, describe bool) meshMove {
	m := meshMove{mc: meshControl(c), container: c.edge.container(), publicHost: c.edge.headscaleHost, derpHost: c.edge.derpHost, lookup: lookup}
	if hs != nil && describe && m.mc.URL != "" {
		m.desc, m.descErr = hs.Describe(ctx)
	}
	m.nodes, _ = nodes(ctx)
	for i, n := range m.nodes {
		if m.control == nil && isControlNode(n) {
			m.control = &m.nodes[i]
		}
		if s != nil && n.ID == s.TargetNodeID {
			m.target = &m.nodes[i]
		}
	}
	if s != nil {
		m.prepared, m.carried = true, s.Headscale != ""
	}
	return m
}

// meshLookupHosts are the names the checks around a move look up in public DNS: the mesh's
// own, and the nodes' public addresses that are names.
func meshLookupHosts(c config, nodes []core.Node) []string {
	m := meshMove{mc: meshControl(c), publicHost: c.edge.headscaleHost, derpHost: c.edge.derpHost}
	var out []string
	if m.mc.URL == "" {
		return nil
	}
	for _, n := range m.names() {
		out = append(out, n.host)
	}
	for _, n := range nodes {
		if h := strings.TrimSpace(n.PublicAddress); h != "" {
			if _, err := netip.ParseAddr(h); err != nil {
				out = append(out, h)
			}
		}
	}
	return out
}

// moveWarnings is what the admin must know before a move: what happens to Headscale (it
// moves with the panel, or it stays and why that matters) and to the image registry.
func moveWarnings(c config, m meshMove) []string {
	w := m.warnings()
	if w == nil {
		w = meshStayWarnings(c)
	}
	if c.multi.registry {
		w = append(w, "The image registry moves with the panel: its images are copied to a registry on the destination before the switch (the destination needs that much free disk), and what is built until the switch right after it. The other nodes pull from the destination's mesh address afterwards, which the mesh policy opens only once the new panel manages Headscale. The copy on this machine is not deleted.")
	}
	return w
}

// meshStayWarnings is what a Headscale that does not move with the panel means (it runs
// elsewhere, or in a way a move cannot take along), read from how this panel runs.
func meshStayWarnings(c config) []string {
	var w []string
	mc := meshControl(c)
	switch plan := mc.Plan(); plan.Kind {
	case panelmove.MeshRemote:
		w = append(w, "Headscale stays on this machine. The new panel manages it at "+plan.URL+" (where the nodes log in) instead of "+c.multi.headscaleURL+"; its API key moves with the panel's configuration, encrypted. The destination checks that it reaches that address before the switch."+meshOffline)
	case panelmove.MeshUnchanged:
		msg := "Headscale is not moved. The new panel manages it at " + plan.URL + ", as this one does; the destination checks that it reaches that address before the switch."
		if mc.Passthrough {
			msg += " The mesh's public names (--headscale-public-host, --derp-host) are passed through by the control node's ingress (the other ingress nodes pass them on to it): after the switch that is the destination."
		}
		w = append(w, msg+" If Headscale runs on this machine:"+meshOffline)
	case panelmove.MeshUnmanaged:
		w = append(w, "Headscale is reached at a loopback address ("+c.multi.headscaleURL+") and the nodes' login server is not an address the destination could call. It stays on this machine, so the new panel cannot manage the mesh (add or remove nodes, mesh policy, opening the new panel's ports to the other nodes) until --headscale-url names an address the destination reaches. Existing mesh connections keep working."+meshOffline)
	}
	return w
}
