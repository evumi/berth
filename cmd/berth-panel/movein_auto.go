package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/panel/disaster"
	"github.com/evumi/berth/internal/panel/panelmove"
)

// hostOps is what "move-in --auto" does to the machine besides writing files under root.
type hostOps interface {
	EnsureUser(name, home string) error
	Chown(path, name string) error
	Systemctl(args ...string) error
}

type realHost struct{}

func (realHost) EnsureUser(name, home string) error {
	if name == "" || name == "root" {
		return nil
	}
	if _, err := user.Lookup(name); err == nil {
		return nil
	}
	shell := "/usr/sbin/nologin"
	if _, err := os.Stat(shell); err != nil {
		shell = "/bin/false"
	}
	return runCmd("useradd", "--system", "--user-group", "--no-create-home", "--home-dir", home, "--shell", shell, "--", name)
}

func (realHost) Chown(path, name string) error {
	if name == "" || name == "root" {
		return nil
	}
	return runCmd("chown", "-R", "--", name+":"+name, path)
}

func (realHost) Systemctl(args ...string) error { return runCmd("systemctl", args...) }

// runCmd executes a program by argv: never a shell.
func runCmd(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, bytes.TrimSpace(out))
	}
	return nil
}

// Steps of "move-in --auto", as the status file and the node page name them.
const (
	stepConfig  = "config"  // fetching the old panel's configuration
	stepStandby = "standby" // preparatory snapshot restored, standby panel started
	stepWaiting = "waiting" // waiting for the switch
	stepRestore = "restore" // final snapshot restored
	stepActive  = "active"  // the panel runs here
	stepFailed  = "failed"
	// moveInMarker, in a data directory restored from a move's final snapshot, names the move.
	moveInMarker = "moved-in"
	movePanelEnv = "/etc/berth/panel.env"
	moveUnit     = "/etc/systemd/system/berth-panel.service"
)

type moveInStatus struct {
	Step      string    `json:"step"`
	Error     string    `json:"error,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	// Registry is the copy of the old panel's image registry (movein_registry.go).
	Registry *panelmove.RegistryProgress `json:"registry,omitempty"`
	// Mesh is whether this machine reaches Headscale at the address the panel will use here.
	Mesh *panelmove.MeshProbe `json:"mesh,omitempty"`
	// Headscale is the Headscale that moves here with the panel (movein_headscale.go).
	Headscale *panelmove.HeadscaleProgress `json:"headscale,omitempty"`
}

// autoMoveIn makes this machine the panel's new home, start to finish: the old panel's
// configuration and key files, a service for it, a standby on the preparatory snapshot, then,
// once the old panel has switched, the final snapshot and the panel running on it. root is ""
// on a real machine (tests write under a directory). Every step can be run again.
type autoMoveIn struct {
	from       []string
	token      string
	statusFile string
	wait       time.Duration
	root       string
	host       hostOps
	exe        string
	out        io.Writer
	wrote      []string
	// tokenFile is removed once the panel runs here: the token has no further use.
	tokenFile string
	// registry runs the image registry here before the panel does (nil: images are not
	// copied); registryDst replaces how it is reached (tests); registryRetry is the pause
	// between attempts of the copy, registryFinal how long the copy after the switch tries.
	registry      registryHost
	registryDst   func(addr string, info *panelmove.RegistryInfo, caDir string) (panelmove.RegistryEndpoint, error)
	registryRetry time.Duration
	registryFinal time.Duration
	// probeMesh asks Headscale whether it answers from here (nil: probeHeadscale).
	probeMesh func(ctx context.Context, base string) panelmove.MeshProbe
	// headscale runs the Headscale that moves with the panel (nil: such a move fails here);
	// headscaleUp is how long it may take to answer after it was started.
	headscale   headscaleDocker
	headscaleUp time.Duration
	// portFree reports why a host port Headscale publishes cannot be bound here (nil
	// func: it is tried for real).
	portFree func(network, addr string) error
	// probeLocal asks a local address for Headscale's /health (nil: headscaleHealthy).
	probeLocal func(ctx context.Context, base string) error
	// mu guards cur: the registry copy reports while the move-in waits for the switch.
	mu  sync.Mutex
	cur moveInStatus
}

func (a *autoMoveIn) path(p string) string { return filepath.Join(a.root, p) }

// created records a path this move-in writes, for the agent's cancel to remove: the standby's
// copy of the database, the environment file with the panel's secrets, key files, the unit.
func (a *autoMoveIn) created(p string) {
	if a.statusFile == "" || slices.Contains(a.wrote, p) {
		return
	}
	a.wrote = append(a.wrote, p)
	_ = os.WriteFile(a.statusFile+".files", []byte(strings.Join(a.wrote, "\n")+"\n"), 0o600)
}

func (a *autoMoveIn) status(step string, err error) {
	a.mu.Lock()
	a.cur.Step, a.cur.Error = step, ""
	if err != nil {
		a.cur.Step, a.cur.Error = stepFailed, err.Error()
	}
	st := a.writeStatus()
	a.mu.Unlock()
	fmt.Fprintf(a.out, "panel move-in: %s %s\n", st.Step, st.Error)
}

// registryStatus records how far the registry copy is, next to the move-in's own step.
func (a *autoMoveIn) registryStatus(p *panelmove.RegistryProgress) {
	a.mu.Lock()
	a.cur.Registry = p
	a.writeStatus()
	a.mu.Unlock()
}

// writeStatus writes the status file; the caller holds mu.
func (a *autoMoveIn) writeStatus() moveInStatus {
	a.cur.UpdatedAt = time.Now().UTC()
	if a.statusFile != "" {
		if b, merr := json.Marshal(a.cur); merr == nil {
			_ = os.WriteFile(a.statusFile+".tmp", b, 0o600)
			_ = os.Rename(a.statusFile+".tmp", a.statusFile)
		}
	}
	return a.cur
}

func (a *autoMoveIn) Run(ctx context.Context) (err error) {
	defer func() {
		if err != nil {
			a.status(stepFailed, err)
		}
	}()
	key := panelmove.TokenKey(a.token)
	defer clear(key)
	bearer := panelmove.TokenBearer(a.token)

	a.status(stepConfig, nil)
	// The retired panel no longer hands out its configuration, so a run that is repeated after
	// the switch (this process died between the final restore and the start) uses the copy
	// kept from the first fetch: sealed as it came, next to the token, removed once active.
	cache := a.statusFile + ".config"
	var sealed bytes.Buffer
	if err := a.fetch(ctx, "config", bearer, &sealed, time.Now().Add(30*time.Second)); err != nil {
		kept, rerr := os.ReadFile(cache)
		if a.statusFile == "" || rerr != nil {
			return fmt.Errorf("fetch the old panel's configuration: %w", err)
		}
		sealed.Reset()
		sealed.Write(kept)
	} else if a.statusFile != "" {
		if err := os.WriteFile(cache, sealed.Bytes(), 0o600); err != nil {
			return err
		}
	}
	b, err := panelmove.OpenBundle(sealed.Bytes(), key)
	if err != nil {
		return err
	}
	if b.Arch != runtime.GOARCH || b.Version != version {
		return fmt.Errorf("this panel program is %s %s, the old panel runs %s %s", version, runtime.GOARCH, b.Version, b.Arch)
	}
	if b.DataDir == "" || !filepath.IsAbs(b.DataDir) || strings.Contains(b.DataDir, "..") || strings.ContainsAny(b.DataDir, "\r\n\t \x00\"'") {
		return errors.New("the old panel reported an invalid data directory")
	}
	if b.User != "" && !validLinuxUser(b.User) {
		return fmt.Errorf("the old panel reported an invalid service user %q", b.User)
	}
	dataDir, standbyDir := b.DataDir, b.DataDir+"-standby"
	if err := a.host.EnsureUser(b.User, dataDir); err != nil {
		return err
	}
	// As the installer leaves it: the panel replaces its own program on a self-update.
	if err := a.host.Chown(filepath.Dir(a.exe), b.User); err != nil {
		return err
	}
	// Key files the arguments and environment name, at the same paths.
	for _, f := range b.Files {
		if !filepath.IsAbs(f.Path) || strings.Contains(f.Path, "..") {
			return fmt.Errorf("refusing configuration file path %q", f.Path)
		}
		if err := os.MkdirAll(filepath.Dir(a.path(f.Path)), 0o755); err != nil {
			return err
		}
		if _, err := os.Lstat(a.path(f.Path)); errors.Is(err, os.ErrNotExist) {
			a.created(f.Path) // a file that was already here is not this move's to remove
		}
		if err := os.WriteFile(a.path(f.Path), f.Data, os.FileMode(f.Mode&0o777)); err != nil {
			return err
		}
		if err := a.host.Chown(a.path(f.Path), b.User); err != nil {
			return err
		}
	}

	final := a.path(dataDir)
	a.created(standbyDir)
	if err := setAsideRetired(final, b.MoveID); err != nil {
		return err
	}
	// While the old panel still serves them: after the switch it only serves the snapshot.
	if err := a.fetchAgents(ctx, b, final+".agents", time.Now().Add(5*time.Minute)); err != nil {
		return fmt.Errorf("agent binaries from the old panel: %w", err)
	}
	if _, err := os.Stat(final); err == nil {
		// A rerun after this move's final restore: only the service is left to (re)start. Any
		// other directory there is an earlier panel's (this machine was the panel before): it
		// is not this move's data, and starting a panel on it would report a move that never
		// happened.
		if got, _ := os.ReadFile(filepath.Join(final, moveInMarker)); strings.TrimSpace(string(got)) != b.MoveID || b.MoveID == "" {
			return fmt.Errorf("%s already exists on this node and is not from this move (an earlier panel's data?); move it away, then cancel and prepare the move again", dataDir)
		}
		if err := a.installHeadscale(ctx, b, bearer, key); err != nil {
			return fmt.Errorf("Headscale on this node: %w", err)
		}
		return a.takeOver(ctx, b, bearer, dataDir)
	}
	// Before anything is installed here: a node that cannot run the Headscale that comes
	// with the panel must say so while the move can still be cancelled.
	if err := a.prepareHeadscale(ctx, b, bearer); err != nil {
		return fmt.Errorf("Headscale on this node: %w", err)
	}
	if _, err := os.Stat(a.path(standbyDir)); errors.Is(err, os.ErrNotExist) {
		if err := a.restore(ctx, "prep", bearer, key, a.path(standbyDir), time.Now().Add(2*time.Minute)); err != nil {
			return fmt.Errorf("preparatory snapshot: %w", err)
		}
		if err := disaster.MarkStandbyOnly(a.path(standbyDir)); err != nil {
			return err
		}
		if err := a.host.Chown(a.path(standbyDir), b.User); err != nil {
			return err
		}
	}
	// A node's /var/lib/berth is the agent's (0700, root): the panel's own user must be able to
	// pass through it to reach the standby and, later, the final data directory.
	if err := traversable(filepath.Dir(a.path(dataDir)), a.path("/")); err != nil {
		return err
	}
	if err := a.writeService(b, standbyDir, true); err != nil {
		return err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", "berth-panel.service"}, {"restart", "berth-panel.service"}} {
		if err := a.host.Systemctl(args...); err != nil {
			return err
		}
	}
	a.status(stepStandby, nil)
	// A Headscale that stays on the old machine: the panel that runs here must reach it from
	// here. One that moves with the panel is not here yet.
	if plan := b.MeshControl().Plan(); plan.URL != "" && b.Headscale == nil {
		ask := a.probeMesh
		if ask == nil {
			ask = probeHeadscale
		}
		probe := ask(ctx, plan.URL)
		a.mu.Lock()
		a.cur.Mesh = &probe
		a.writeStatus()
		a.mu.Unlock()
	}

	// The old panel stops at the switch and comes back retired, serving its final snapshot.
	a.status(stepWaiting, nil)
	// Meanwhile the old registry's images and any local cold telemetry archives are pre-copied
	// in parallel, so registry retries never stall cold-archive pre-copy before the switch.
	copyCtx, stopCopy := context.WithCancel(ctx)
	var copyWG sync.WaitGroup
	if a.registry != nil {
		copyWG.Add(1)
		go func() {
			defer copyWG.Done()
			a.copyRegistry(copyCtx, b, bearer, filepath.Join(a.path(standbyDir), "ca"), "prep", true, time.Now().Add(a.wait))
		}()
	}
	copyWG.Add(1)
	go func() {
		defer copyWG.Done()
		_ = a.syncColdArchives(copyCtx, "prep", bearer, a.path(standbyDir), time.Now().Add(a.wait))
	}()
	err = a.restore(ctx, "final", bearer, key, final, time.Now().Add(a.wait))
	stopCopy()
	copyWG.Wait()
	if err != nil {
		return fmt.Errorf("final snapshot: %w", err)
	}
	// Seed final/archive from any pre-copied standby archives, then pull the final delta.
	standbyArch := filepath.Join(a.path(standbyDir), "archive")
	finalArch := filepath.Join(final, "archive")
	if _, serr := os.Stat(standbyArch); serr == nil {
		if _, ferr := os.Stat(finalArch); errors.Is(ferr, os.ErrNotExist) {
			_ = os.Rename(standbyArch, finalArch)
		}
	}
	if err := a.syncColdArchives(ctx, "final", bearer, final, time.Now().Add(max(a.wait, 10*time.Minute))); err != nil {
		fmt.Fprintf(a.out, "panel move-in: warning: final cold archive sync incomplete: %v\n", err)
	}
	if err := os.WriteFile(filepath.Join(final, moveInMarker), []byte(b.MoveID+"\n"), 0o600); err != nil {
		return err
	}
	a.status(stepRestore, nil)
	if err := a.host.Chown(final, b.User); err != nil {
		return err
	}
	// Headscale before the panel: the panel that starts here talks to it at once. If it does
	// not come up the panel is not started either, so the whole move can still be given up
	// on the old machine (docs/RECOVERY.md).
	if err := a.installHeadscale(ctx, b, bearer, key); err != nil {
		return fmt.Errorf("Headscale on this node: %w", err)
	}
	return a.takeOver(ctx, b, bearer, dataDir)
}

// takeOver starts the panel on the final data, then brings what the old registry got between
// the preparation and the switch. The panel does not wait for those images: it is the
// control plane, and it was stopped since the switch.
func (a *autoMoveIn) takeOver(ctx context.Context, b *panelmove.Bundle, bearer, dataDir string) error {
	final := a.path(dataDir)
	if err := a.installAgents(b, final+".agents", a.path(b.AgentBinDirFor(dataDir))); err != nil {
		return err
	}
	// The deployments name their images by the old registry's address.
	if b.Registry != nil {
		if _, err := panelmove.RewriteImages(ctx, final, b.Registry.Addr, b.TargetRegistryAddr()); err != nil {
			return err
		}
		// The write ran as root; nothing it left may be unreadable to the panel's user.
		if err := a.host.Chown(final, b.User); err != nil {
			return err
		}
	}
	if err := a.activate(b, dataDir); err != nil {
		return err
	}
	if a.registry != nil {
		// The panel keeps the registry from here on; this only copies into it.
		a.copyRegistry(ctx, b, bearer, filepath.Join(final, "ca"), "final", false, time.Now().Add(a.registryFinal))
		if a.statusFile != "" {
			_ = os.RemoveAll(registryScratch(a.statusFile))
		}
	}
	return nil
}

// activate runs the panel on the final data: the standby stops first, so the two never serve
// together, and the service's arguments name the final directory without standby.
func (a *autoMoveIn) activate(b *panelmove.Bundle, dataDir string) error {
	if err := a.host.Systemctl("stop", "berth-panel.service"); err != nil {
		return err
	}
	if err := a.writeService(b, dataDir, false); err != nil {
		return err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", "berth-panel.service"}, {"start", "berth-panel.service"}} {
		if err := a.host.Systemctl(args...); err != nil {
			return err
		}
	}
	// The panel runs here: nothing of the preparation is needed, and none of it should stay
	// (the standby directory is a copy of the database as it was when the move was prepared).
	_ = os.RemoveAll(a.path(b.DataDir + "-standby"))
	if a.statusFile != "" {
		_ = os.Remove(a.statusFile + ".config")
		_ = os.Remove(a.statusFile + ".files")
		_ = os.Remove(headscaleMarker(a.statusFile))
		// The old machine keeps nothing of the move it no longer needs: the sealed copy of
		// Headscale's data and the key it was sealed with.
		a.finishHeadscale(b)
	}
	if a.tokenFile != "" {
		_ = os.Remove(a.tokenFile)
	}
	a.status(stepActive, nil)
	return nil
}

func (a *autoMoveIn) restore(ctx context.Context, stage, bearer string, key []byte, dest string, deadline time.Time) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".berth-move-*.bdr")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err := a.fetch(ctx, stage, bearer, tmp, deadline); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	_, err = disaster.Restore(ctx, tmp.Name(), dest, key)
	return err
}

func (a *autoMoveIn) syncColdArchives(ctx context.Context, stage, bearer, destDir string, deadline time.Time) error {
	from := a.sources(stage)
	if len(from) == 0 {
		return nil
	}
	syncCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	var last error
	maxAttempts := 3
	if stage == "final" {
		maxAttempts = 8
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if syncCtx.Err() != nil {
			if last != nil {
				return last
			}
			return syncCtx.Err()
		}
		for _, base := range from {
			n, err := panelmove.SyncArchivesFromSource(syncCtx, nil, base, bearer, destDir)
			if err == nil {
				if n > 0 {
					fmt.Fprintf(a.out, "panel move-in: synced %d cold archive file(s) (%s)\n", n, stage)
				}
				return nil
			}
			last = err
		}
		backoff := time.Duration(attempt+1) * 2 * time.Second
		if backoff > 10*time.Second {
			backoff = 10 * time.Second
		}
		timer := time.NewTimer(backoff)
		select {
		case <-syncCtx.Done():
			timer.Stop()
			if last != nil {
				return last
			}
			return syncCtx.Err()
		case <-timer.C:
		}
	}
	return last
}

// fetch tries every old panel address until deadline: after the switch the public address may
// answer through an ingress that no longer has a ready panel, while the mesh address reaches
// the retired panel itself.
func (a *autoMoveIn) fetch(ctx context.Context, stage, bearer string, dst io.Writer, deadline time.Time) error {
	var last error
	from := a.sources(stage)
	for {
		for _, base := range from {
			// What a broken attempt wrote must not stay in front of the next one's bytes.
			if err := resetWriter(dst); err != nil {
				return err
			}
			err := fetchSnapshot(ctx, base+panelmove.PathPrefix+stage, bearer, dst, time.Now(), io.Discard)
			if err == nil {
				return nil
			}
			last = err
			if strings.Contains(err.Error(), "wrong token") {
				return err
			}
		}
		if time.Now().After(deadline) {
			return last
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// writeService writes the panel's environment file and unit. The unit is the installer's
// (scripts/install.sh): the same sandbox, with both data directories writable.
func (a *autoMoveIn) writeService(b *panelmove.Bundle, dataDir string, standby bool) error {
	args, err := b.TargetArgs(dataDir)
	if err != nil {
		return err
	}
	for _, arg := range args {
		if strings.ContainsAny(arg, "\r\n\x00") {
			return errors.New("the old panel's arguments contain control characters; configure the target by hand (docs/RECOVERY.md)")
		}
	}
	var env bytes.Buffer
	env.WriteString("# Written by berth-panel move-in: the configuration of the panel that moved here.\n")
	fmt.Fprintf(&env, "BERTH_PANEL_ARGS=%s\n", strings.Join(args, " "))
	for k, v := range b.Env {
		if !validEnvKey(k) || strings.ContainsAny(v, "\r\n\x00\"\\") {
			return fmt.Errorf("the old panel's %s cannot be written to an environment file; configure the target by hand (docs/RECOVERY.md)", k)
		}
		fmt.Fprintf(&env, "%s=\"%s\"\n", k, v)
	}
	if standby {
		env.WriteString("BERTH_STANDBY=1\n")
	}
	a.created(movePanelEnv)
	a.created(moveUnit)
	if err := os.MkdirAll(filepath.Dir(a.path(movePanelEnv)), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(a.path(movePanelEnv), env.Bytes(), 0o600); err != nil {
		return err
	}
	userLines := ""
	if b.User != "" && b.User != "root" {
		userLines = fmt.Sprintf("User=%s\nGroup=%s\n", b.User, b.User)
	}
	unit := fmt.Sprintf(`# Written by berth-panel move-in (the panel moved to this machine).
[Unit]
Description=Berth panel (control plane)
After=network-online.target tailscaled.service
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
Type=simple
%sEnvironmentFile=%s
ExecStart=%s $BERTH_PANEL_ARGS
Restart=always
RestartSec=2
TimeoutStopSec=60
LimitNOFILE=65536
UMask=0077
NoNewPrivileges=yes
ProtectSystem=strict
ReadWritePaths=-%s -%s -%s-standby
ProtectHome=yes
PrivateTmp=yes

[Install]
WantedBy=multi-user.target
`, userLines, movePanelEnv, a.exe, filepath.Dir(a.exe), b.DataDir, b.DataDir)
	if err := os.MkdirAll(filepath.Dir(a.path(moveUnit)), 0o755); err != nil {
		return err
	}
	return os.WriteFile(a.path(moveUnit), []byte(unit), 0o644)
}

func validLinuxUser(u string) bool {
	if len(u) == 0 || len(u) > 32 {
		return false
	}
	for i := 0; i < len(u); i++ {
		c := u[i]
		if i == 0 {
			if !(c >= 'a' && c <= 'z' || c == '_') {
				return false
			}
			continue
		}
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func validEnvKey(k string) bool {
	if len(k) == 0 || len(k) > 128 {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if i == 0 {
			if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '_') {
				return false
			}
			continue
		}
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

// resetWriter empties a download target before another attempt writes to it.
func resetWriter(w io.Writer) error {
	switch t := w.(type) {
	case *os.File:
		if err := t.Truncate(0); err != nil {
			return err
		}
		_, err := t.Seek(0, io.SeekStart)
		return err
	case *bytes.Buffer:
		t.Reset()
	}
	return nil
}

// probePause is the wait between attempts of probeHeadscale (tests shorten it).
var probePause = 2 * time.Second

// probeHeadscale asks Headscale's health endpoint at the address the panel will call. Any
// answer below 500 is Headscale (or its proxy) answering; the API key is not sent.
func probeHeadscale(ctx context.Context, base string) panelmove.MeshProbe {
	out := panelmove.MeshProbe{URL: base}
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/health", nil)
		if err != nil {
			out.Error = "not a usable address"
			return out
		}
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode < 500 {
				out.Error = ""
				return out
			}
			out.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
		} else {
			out.Error = "no answer"
			if uerr, ok := errors.AsType[*url.Error](err); ok {
				out.Error = uerr.Err.Error() // without the URL: the status is shown on the node page
			}
		}
		if attempt == 2 {
			return out
		}
		select {
		case <-ctx.Done():
			return out
		case <-time.After(probePause):
		}
	}
}

// traversable adds search permission for others (o+x, never read) to dir and its parents up to
// stop, so a non-root service can reach its directory below them.
func traversable(dir, stop string) error {
	stop = filepath.Clean(stop)
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		fi, err := os.Stat(d)
		if err != nil {
			return err
		}
		if m := fi.Mode().Perm(); m&0o001 == 0 {
			if err := os.Chmod(d, m|0o001); err != nil {
				return fmt.Errorf("let the panel user reach %s: %w", d, err)
			}
		}
		if d == stop || d == filepath.Dir(d) {
			return nil
		}
	}
}

// setAsideRetired renames the data directory of a panel this machine ran before and gave away by
// a move (it carries the retired marker), so the panel can come back to this node: that data is
// a retired copy, never the live state, and it is kept beside for recovery. A directory without
// the marker, or this move's own, is left to the checks that follow.
func setAsideRetired(dir, moveID string) error {
	if got, err := os.ReadFile(filepath.Join(dir, moveInMarker)); err == nil && moveID != "" && strings.TrimSpace(string(got)) == moveID {
		return nil
	}
	r, err := disaster.Retired(dir)
	if err != nil || r == nil {
		return nil
	}
	aside := dir + ".retired-" + time.Now().UTC().Format("20060102T150405Z")
	if err := os.Rename(dir, aside); err != nil {
		return fmt.Errorf("set the retired panel data %s aside: %w", dir, err)
	}
	return nil
}

// fetchAgents downloads the agents the old panel serves into dir and checks each against the
// digest the bundle carries; a binary already there with that digest is kept.
func (a *autoMoveIn) fetchAgents(ctx context.Context, b *panelmove.Bundle, dir string, deadline time.Time) error {
	if len(b.AgentBinaries) == 0 {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	client := &http.Client{Timeout: 2 * time.Minute}
	for name, sum := range b.AgentBinaries {
		if !panelmove.ValidAgentBinaryName(name) {
			return fmt.Errorf("invalid agent binary name %q", name)
		}
		dst := filepath.Join(dir, name)
		if got, err := fileSHA256(dst); err == nil && got == sum {
			continue
		}
		var last error
		for done := false; !done; {
			for _, base := range a.from {
				if last = downloadChecked(ctx, client, strings.TrimSuffix(base, "/")+"/downloads/"+name, dst, sum); last == nil {
					done = true
					break
				}
			}
			if !done {
				if time.Now().After(deadline) {
					return fmt.Errorf("%s: %w", name, last)
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(5 * time.Second):
				}
			}
		}
	}
	return nil
}

// downloadChecked writes url to dst when its SHA-256 is sum.
func downloadChecked(ctx context.Context, client *http.Client, url, dst, sum string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, res.Status)
	}
	tmp := dst + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), io.LimitReader(res.Body, 512<<20))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != sum {
		err = fmt.Errorf("%s: checksum mismatch", url)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// installAgents moves the fetched agents to where the new panel serves them from.
func (a *autoMoveIn) installAgents(b *panelmove.Bundle, from, to string) error {
	if len(b.AgentBinaries) == 0 {
		return nil
	}
	if err := os.MkdirAll(to, 0o755); err != nil {
		return err
	}
	for name, sum := range b.AgentBinaries {
		if !panelmove.ValidAgentBinaryName(name) {
			return fmt.Errorf("invalid agent binary name %q", name)
		}
		src := filepath.Join(from, name)
		if got, err := fileSHA256(src); err != nil || got != sum {
			return fmt.Errorf("agent binary %s was not fetched before the switch", name)
		}
		if err := os.Rename(src, filepath.Join(to, name)); err != nil {
			return err
		}
	}
	_ = os.RemoveAll(from)
	return a.host.Chown(to, b.User)
}

// sources are the old panel's addresses to fetch a snapshot stage from. Only the retired panel
// itself serves the final snapshot, and an ingress relay holds a request for a healthy panel
// origin, which no relay has once the old panel is retired: trying the public URL then costs a
// minute per round while the private address would answer at once. So the final stage uses
// the private addresses when there are any.
func (a *autoMoveIn) sources(stage string) []string {
	if stage != "final" {
		return a.from
	}
	var private []string
	for _, u := range a.from {
		if strings.HasPrefix(u, "http://") {
			private = append(private, u)
		}
	}
	if len(private) == 0 {
		return a.from
	}
	return private
}
