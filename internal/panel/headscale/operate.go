package headscale

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/core"
)

// Input is an operation's input from the panel.
type Input struct {
	ID string `json:"id"`
	// Fingerprint is the container the panel has on record; another one is not touched.
	Fingerprint string `json:"fingerprint,omitempty"`

	// Certificate and install.
	Domain  string `json:"domain,omitempty"`
	CertPEM string `json:"cert_pem,omitempty"`
	KeyPEM  string `json:"key_pem,omitempty"`
	// InstalledCert is the SHA-256 of the certificate Berth installed last ("": none): files
	// something else changed since are not overwritten.
	InstalledCert string `json:"installed_cert,omitempty"`

	// Cleanup.
	UndoSetup bool `json:"undo_setup,omitempty"`
	// SetupDone: the platform uses the new Headscale; it can no longer be undone.
	SetupDone bool `json:"setup_done,omitempty"`
}

const (
	noRestart    = container.RestartPolicyDisabled
	undoTimeout  = 10 * time.Minute
	dockerWait   = 10 * time.Minute
	imageReserve = 300 << 20

	// A Headscale that cannot be brought back is tried again with every recover, up to this:
	// the panel holds other maintenance back meanwhile. unwellAttempts is for one that Docker
	// starts and that does not work: waiting rarely changes that.
	openAttempts   = 5
	openFor        = time.Hour
	unwellAttempts = 3

	startTries = 10
	startPause = 3 * time.Second
)

// finalError: trying again cannot help.
type finalError struct{ error }

func (e *finalError) Unwrap() error { return e.error }

func final(err error) error { return &finalError{err} }

// unwellError: Docker did its part, and Headscale does not work. exited: it ended by itself with
// an error, so it may refuse its database (a stop or a kill, as when Docker restarts, is none).
type unwellError struct {
	error
	exited bool
	gone   bool // it does not run, for whatever reason
}

func (e *unwellError) Unwrap() error { return e.error }

// op is one running operation.
type op struct {
	*Helper
	j *Journal
}

func (o *op) step(name string) error {
	o.j.Step = name
	o.Log("%s: %s", o.j.Kind, name)
	return o.save(o.j)
}

func (o *op) phase(name string) error {
	o.j.Phase = name
	return o.save(o.j)
}

// run is the frame of every operation that changes something: one at a time, an interrupted
// one is settled first, and how it ended is recorded whatever happens. body returns an error
// with the journal's phase telling whether something has to be undone.
func (h *Helper) run(ctx context.Context, kind string, in Input, body func(*op) error) error {
	if err := h.defaults(); err != nil {
		return err
	}
	if in.ID == "" {
		return errors.New("headscale: the operation has no id")
	}
	if err := privateDir(h.Dir); err != nil {
		return err
	}
	unlock, err := h.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := h.recoverLocked(ctx); err != nil {
		h.Log("recover the interrupted operation: %v", err)
	}
	if j := ReadJournal(h.Dir); j != nil && j.State == StateRunning {
		return errors.New("an interrupted operation could not be settled yet; try again")
	}
	o := &op{Helper: h, j: &Journal{ID: in.ID, Kind: kind, State: StateRunning, Phase: phasePrepared, Container: h.Container, StartedAt: h.Now().UTC()}}
	if err := h.save(o.j); err != nil {
		return err
	}
	err = body(o)
	return o.finish(ctx, err)
}

// finish undoes what a failed operation began and records the end. While that is not done, the
// journal stays "running", so every recover (the agent's start, the panel) tries again.
func (o *op) finish(ctx context.Context, cause error) error {
	j := o.j
	bg := context.WithoutCancel(ctx)
	if j.Cause != "" {
		cause = errors.New(j.Cause) // of the first attempt
	}
	var open error // what is not in order on this machine yet
	switch {
	case cause == nil:
	case j.Phase == phasePrepared:
	case j.Phase == phaseCommitted:
		open = cause
	default:
		o.Log("%s failed, going back: %v", j.Kind, cause)
		if open = o.waitDocker(bg); open == nil {
			uctx, cancel := context.WithTimeout(bg, undoTimeout)
			open = o.undo(uctx)
			cancel()
		}
	}
	state := StateFailed
	switch {
	case cause == nil:
		state = StateDone
	case open == nil && j.Phase != phasePrepared && j.Kind != KindRestart && j.Kind != KindInstall: // those have no earlier state to go back to
		state = StateRolledBack
	case open != nil:
		if j.Phase != phaseCommitted {
			j.Cause = cause.Error()
			cause = fmt.Errorf("%s. Going back failed too: %w", strings.TrimSuffix(cause.Error(), "."), open)
		}
		if !o.giveUp(open) {
			j.Error = cause.Error()
			o.Log("not in order yet, attempt %d: %v", j.Attempts, open)
			if err := o.save(j); err != nil {
				return errors.Join(cause, err)
			}
			return cause
		}
	}
	j.State, j.Error, j.Cause = state, "", ""
	if cause != nil {
		j.Error = cause.Error()
	}
	o.tidy(bg)
	now := o.Now().UTC()
	j.FinishedAt = &now
	if err := o.save(j); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

// giveUp counts an attempt that left the machine in disorder and reports whether it was the last.
func (o *op) giveUp(err error) bool {
	j, now := o.j, o.Now().UTC()
	j.Attempts++
	if j.OpenSince == nil {
		j.OpenSince = &now
	}
	var f *finalError
	var u *unwellError
	switch {
	case errors.As(err, &f):
		return true
	case errors.As(err, &u):
		return j.Attempts >= unwellAttempts
	}
	return j.Attempts >= openAttempts && now.Sub(*j.OpenSince) >= openFor
}

// waitDocker returns once Docker answers: after a reboot or its own update it may still be
// starting, and judging then would find a failure that is none.
func (h *Helper) waitDocker(ctx context.Context) error {
	for deadline := h.Now().Add(dockerWait); ; {
		_, err := h.Docker.Inspect(ctx, h.Container)
		if err == nil || errors.Is(err, ErrNoContainer) {
			return nil
		}
		if !h.Now().Before(deadline) {
			return fmt.Errorf("Docker does not answer: %w", err)
		}
		if err := h.Sleep(ctx, 2*time.Second); err != nil {
			return err
		}
	}
}

func (o *op) tidy(ctx context.Context) {
	if err := o.discard(ctx, trialName(o.Container), false); err != nil {
		o.Log("remove the trial container: %v", err)
	}
	_ = os.RemoveAll(filepath.Join(o.Dir, "trial"))
	// Nothing was replaced yet, or the new one is trusted: the kept private key has no use.
	if o.j.Kind == KindCertificate && (o.j.Phase == phasePrepared || o.j.Phase == phaseCommitted) {
		o.dropCertificate()
	}
	if o.j.Backup != "" {
		_ = os.Remove(filepath.Join(o.j.Backup, "hot.sqlite"))
		// A backup dir an operation gave up on before it stopped anything is empty.
		_ = os.Remove(o.j.Backup)
	}
	o.pruneBackups()
}

// Recover settles an operation whose process died (power loss, a kill): it is undone, or
// finished if it was already decided. It does nothing while one runs or when none was
// interrupted.
func (h *Helper) Recover(ctx context.Context) error {
	if err := h.defaults(); err != nil {
		return err
	}
	if ReadJournal(h.Dir) == nil {
		return nil
	}
	unlock, err := h.lock(ctx)
	if errors.Is(err, ErrBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unlock()
	return h.recoverLocked(ctx)
}

func (h *Helper) recoverLocked(ctx context.Context) error {
	j := ReadJournal(h.Dir)
	if j == nil || j.State != StateRunning {
		return nil
	}
	h.Log("%s %s was interrupted at %q", j.Kind, j.ID, j.Phase)
	saved := h.Container
	h.Container = j.Container
	defer func() { h.Container = saved }()
	o := &op{Helper: h, j: j}
	switch j.Phase {
	case phaseCommitted:
		err := o.waitDocker(ctx)
		if err == nil {
			err = o.settle(ctx)
		}
		return o.finish(ctx, err)
	case phasePrepared:
		_ = o.waitDocker(ctx) // for the trial container only
	}
	return o.finish(ctx, errors.New("it was interrupted (the machine restarted, or its process was stopped)"))
}

// discard removes a container left by an earlier operation. Another one that only has the name
// is not Berth's to delete.
func (o *op) discard(ctx context.Context, name string, running bool) error {
	c, err := o.Docker.Inspect(ctx, name)
	if errors.Is(err, ErrNoContainer) {
		return nil
	}
	if err != nil {
		return err
	}
	_, known := core.KnownHeadscale(c.Image)
	if c.Config == nil || (!known && c.Config.Labels[core.HeadscaleLabel] == "") {
		return fmt.Errorf("container %s is not one of Berth's; rename or remove it", name)
	}
	if running && c.State != nil && c.State.Running {
		return fmt.Errorf("container %s runs, so it is not one Berth kept; stop or rename it", name)
	}
	return o.Docker.Remove(ctx, c.ID)
}

// ours reads the container and fails unless it is the one on record and can be recreated.
func (o *op) ours(ctx context.Context, in Input) (*look, error) {
	l, err := o.look(ctx, o.Container)
	if errors.Is(err, ErrNoContainer) {
		return nil, fmt.Errorf("there is no container %s", o.Container)
	}
	if err != nil {
		return nil, err
	}
	if in.Fingerprint == "" || l.fingerprint() != in.Fingerprint {
		return nil, fmt.Errorf("container %s was changed outside Berth; nothing was touched", o.Container)
	}
	if len(l.problems) > 0 {
		return nil, errors.New(l.problems[0].Message)
	}
	return l, nil
}

// remember records what verifying and undoing need.
func (o *op) remember(l *look) {
	j := o.j
	j.OldID, j.Policy, j.Endpoint, j.PublicKey, j.Before = l.c.ID, l.policy(), l.ep, l.pubKey, l.fingerprint()
	j.Database = l.host(l.cfg.DBPath)
	j.Keys = []string{l.noise}
	if l.cfg.DERPKey != "" {
		j.Keys = append(j.Keys, l.host(l.cfg.DERPKey))
	}
	if l.cfg.TLSCert != "" {
		j.CertFile = l.host(l.cfg.TLSCert)
	}
}

// Upgrade replaces the container by one on core.HeadscaleImage.
func (h *Helper) Upgrade(ctx context.Context, in Input) error {
	return h.run(ctx, KindUpgrade, in, func(o *op) error {
		o.j.To, o.j.Creates = core.HeadscaleVersion, true
		if err := o.step("prepare"); err != nil {
			return err
		}
		l, err := o.ours(ctx, in)
		if err != nil {
			return err
		}
		o.remember(l)
		o.j.From = l.version
		if l.version == core.HeadscaleVersion {
			return fmt.Errorf("Headscale is already %s", core.HeadscaleVersion)
		}
		if err := o.preflight(ctx, l); err != nil {
			return err
		}
		oldImage, err := o.Docker.Image(ctx, l.c.Image)
		if err != nil || oldImage == nil {
			return fmt.Errorf("its image %s cannot be read: %w", l.spec.Image, errors.Join(err, errGone(oldImage == nil)))
		}
		if err := o.step("pull"); err != nil {
			return err
		}
		ref, err := o.target(ctx)
		if err != nil {
			return err
		}
		cfg, host := onImage(l.c, *oldImage, ref)
		if err := o.step("backup"); err != nil {
			return err
		}
		if o.j.Backup, err = o.newBackup(); err != nil {
			return fmt.Errorf("make the backup directory: %w", err)
		}
		hot := filepath.Join(o.j.Backup, "hot.sqlite")
		if err := hotCopy(ctx, o.j.Database, hot); err != nil {
			return err
		}
		if err := o.step("trial"); err != nil {
			return err
		}
		if err := o.trial(ctx, l, cfg, host, hot); err != nil {
			return err
		}
		if o.j.Baseline, err = o.online(ctx, l.c.ID, l); err != nil {
			return fmt.Errorf("list the mesh's nodes: %w", err)
		}
		// A version kept from an earlier upgrade makes room: one step back is what a rollback
		// offers.
		if err := o.discard(ctx, PreviousName(o.Container), true); err != nil {
			return fmt.Errorf("remove the container of the version before: %w", err)
		}
		return o.swap(ctx, l, PreviousName(o.Container), func() (string, error) {
			host.RestartPolicy = container.RestartPolicy{Name: noRestart}
			return o.Docker.Create(ctx, client.ContainerCreateOptions{Name: o.Container, Config: cfg, HostConfig: host})
		})
	})
}

func errGone(gone bool) error {
	if gone {
		return errors.New("Docker no longer has it")
	}
	return nil
}

// Rollback starts the version an upgrade kept, on the current database.
func (h *Helper) Rollback(ctx context.Context, in Input) error {
	return h.run(ctx, KindRollback, in, func(o *op) error {
		if err := o.step("prepare"); err != nil {
			return err
		}
		l, err := o.ours(ctx, in)
		if err != nil {
			return err
		}
		o.remember(l)
		o.j.From = l.version
		kept, err := o.look(ctx, PreviousName(o.Container))
		if errors.Is(err, ErrNoContainer) {
			return errors.New("no earlier version is kept on this machine")
		}
		if err != nil {
			return err
		}
		if len(kept.problems) > 0 {
			return errors.New("the earlier version cannot be started: " + kept.problems[0].Message)
		}
		o.j.To = kept.version
		if err := o.preflight(ctx, l); err != nil {
			return err
		}
		if o.j.Baseline, err = o.online(ctx, l.c.ID, l); err != nil {
			// Headscale may be what is broken; then nothing can be compared afterwards.
			o.Log("list the mesh's nodes: %v", err)
		}
		if o.j.Backup, err = o.newBackup(); err != nil {
			return fmt.Errorf("make the backup directory: %w", err)
		}
		// One an earlier rollback could not remove.
		if err := o.discard(ctx, swapName(o.Container), true); err != nil {
			return fmt.Errorf("remove the container of an earlier rollback: %w", err)
		}
		o.j.Endpoint = kept.ep
		return o.swap(ctx, l, swapName(o.Container), func() (string, error) {
			return kept.c.ID, o.Docker.Rename(ctx, kept.c.ID, o.Container)
		})
	})
}

func swapName(container string) string { return container + "-swap" }

// preflight finds, before anything is touched, what would make a healthy new version look
// broken: Headscale's own configuration test reads neither the certificate nor the keys.
func (o *op) preflight(_ context.Context, l *look) error {
	if l.cfg.TLSCert != "" {
		certPEM, err := readMounted(l.spec, l.cfg.TLSCert)
		if err != nil {
			return fmt.Errorf("read the certificate: %w", err)
		}
		keyPEM, err := readMounted(l.spec, l.cfg.TLSKey)
		if err != nil {
			return fmt.Errorf("read the certificate's private key: %w", err)
		}
		if _, err := checkPair(certPEM, keyPEM, "", o.Now()); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(o.Backups), 0o755); err != nil {
		return err
	}
	free, err := o.FreeBytes(filepath.Dir(o.Backups))
	if err != nil {
		return fmt.Errorf("read the free disk space: %w", err)
	}
	if need := 3*l.size + 64<<20; free < need {
		return fmt.Errorf("the disk has %d MiB free, and the copies need %d MiB", free>>20, need>>20)
	}
	return nil
}

// target is the verified image to run, pulled if this machine lacks it. An image that was
// loaded from a file has no name; its id is as good, it is a content digest.
func (o *op) target(ctx context.Context) (string, error) {
	for _, ref := range append([]string{core.HeadscaleImage}, core.HeadscaleImageIDs(core.HeadscaleVersion)...) {
		if img, err := o.Docker.Image(ctx, ref); err != nil {
			return "", err
		} else if img != nil {
			if v, ok := core.KnownHeadscale(img.ID); ok && v == core.HeadscaleVersion {
				return ref, nil
			}
		}
	}
	if root, err := o.Docker.RootDir(ctx); err == nil {
		if free, err := o.FreeBytes(root); err == nil && free < imageReserve {
			return "", fmt.Errorf("the disk has %d MiB free, not enough to download the new version", free>>20)
		}
	}
	pctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if err := o.Docker.Pull(pctx, core.HeadscaleImage); err != nil {
		return "", fmt.Errorf("download %s: %w", core.HeadscaleImage, err)
	}
	img, err := o.Docker.Image(ctx, core.HeadscaleImage)
	if err != nil {
		return "", err
	}
	if img == nil {
		return "", fmt.Errorf("Docker downloaded %s but does not have it", core.HeadscaleImage)
	}
	if v, ok := core.KnownHeadscale(img.ID); !ok || v != core.HeadscaleVersion {
		return "", fmt.Errorf("the downloaded image %s is not the verified Headscale %s", img.ID, core.HeadscaleVersion)
	}
	return core.HeadscaleImage, nil
}

// trial has the new version test the configuration against a copy of the database, without a
// network. It opens the database, so it finds what its migrations would refuse.
func (o *op) trial(ctx context.Context, l *look, cfg *container.Config, host *container.HostConfig, hot string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	dir := filepath.Join(o.Dir, "trial")
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	var skip []string
	for _, s := range dbSuffixes {
		skip = append(skip, o.j.Database+s)
	}
	var binds []string
	copied := false
	for i, m := range l.spec.Mounts {
		to := filepath.Join(dir, "mount-"+strconv.Itoa(i))
		if err := copyTree(m.Source, to, skip); err != nil {
			return fmt.Errorf("copy %s for the trial: %w", m.Source, err)
		}
		if rel, err := filepath.Rel(m.Source, o.j.Database); err == nil && filepath.IsLocal(rel) {
			if err := copyFile(hot, filepath.Join(to, rel)); err != nil {
				return fmt.Errorf("copy the database for the trial: %w", err)
			}
			copied = true
		}
		bind := to + ":" + m.Target
		if m.ReadOnly {
			bind += ":ro"
		}
		binds = append(binds, bind)
	}
	if !copied {
		return errors.New("the database is in none of the mounted directories")
	}
	tc, th := *cfg, *host
	tc.Cmd, tc.Entrypoint = slices.Clone(cfg.Cmd), slices.Clone(cfg.Entrypoint)
	if i := serveArg(tc.Cmd); i >= 0 {
		tc.Cmd[i] = "configtest"
	} else if i := serveArg(tc.Entrypoint); i >= 0 {
		tc.Entrypoint[i] = "configtest"
	} else {
		return errors.New(`the container's command is not "serve"`)
	}
	tc.Labels = map[string]string{core.HeadscaleLabel: "trial"}
	tc.ExposedPorts, tc.Healthcheck, tc.Hostname, tc.Domainname = nil, nil, "", ""
	th.Binds, th.Mounts, th.PortBindings, th.PublishAllPorts = binds, nil, nil, false
	th.NetworkMode, th.RestartPolicy, th.AutoRemove = "none", container.RestartPolicy{Name: noRestart}, false
	th.ExtraHosts, th.DNS, th.Links = nil, nil, nil
	name := trialName(o.Container)
	if err := o.discard(ctx, name, false); err != nil {
		return err
	}
	id, err := o.Docker.Create(ctx, client.ContainerCreateOptions{Name: name, Config: &tc, HostConfig: &th})
	if err != nil {
		return fmt.Errorf("create the trial container: %w", err)
	}
	defer func() { _ = o.Docker.Remove(context.WithoutCancel(ctx), id) }()
	if err := o.Docker.Start(ctx, id); err != nil {
		return fmt.Errorf("start the trial container: %w", err)
	}
	exit, err := o.Docker.Wait(ctx, id)
	if err != nil {
		return fmt.Errorf("wait for the trial: %w", err)
	}
	if exit != 0 {
		return fmt.Errorf("Headscale %s refuses this configuration or database (configtest exit code %d): %s", o.j.To, exit, o.Docker.Logs(ctx, id))
	}
	return nil
}

// swap stops the running container, keeps it as parkAs, and puts the one from next in its
// place. The caller's error leads to undo by the journal's phase.
func (o *op) swap(ctx context.Context, l *look, parkAs string, next func() (string, error)) error {
	if err := o.step("switch"); err != nil {
		return err
	}
	if err := o.phase(phaseStopped); err != nil {
		return err
	}
	// The policy first: neither Docker nor a reboot may start the old one next to the new.
	if err := o.Docker.SetRestart(ctx, l.c.ID, container.RestartPolicy{Name: noRestart}); err != nil {
		return fmt.Errorf("clear the restart policy: %w", err)
	}
	if err := o.Docker.Stop(ctx, l.c.ID); err != nil {
		return fmt.Errorf("stop Headscale: %w", err)
	}
	if err := coldCopy(o.j.Backup, l.spec.Roots()); err != nil {
		return err
	}
	if err := o.Docker.Rename(ctx, l.c.ID, parkAs); err != nil {
		return fmt.Errorf("rename the old container: %w", err)
	}
	id, err := next()
	if id != "" {
		o.j.NewID = id
	}
	if err != nil {
		return fmt.Errorf("prepare the container of %s: %w", o.j.To, err)
	}
	if err := o.phase(phaseVerifying); err != nil {
		return err
	}
	if err := o.Docker.Start(ctx, id); err != nil {
		return fmt.Errorf("start Headscale %s: %w", o.j.To, err)
	}
	if err := o.step("verify"); err != nil {
		return err
	}
	if err := o.healthy(ctx, id, o.j.To, o.j.Endpoint); err != nil {
		return err
	}
	if err := o.step("nodes"); err != nil {
		return err
	}
	if err := o.nodesBack(ctx, id, l); err != nil {
		return err
	}
	if err := o.step("commit"); err != nil {
		return err
	}
	if err := o.phase(phaseCommitted); err != nil {
		return err
	}
	return o.settle(ctx)
}

// settle is what is left once the new container is trusted. Repeating it is harmless.
func (o *op) settle(ctx context.Context) error {
	j := o.j
	if j.Kind != KindUpgrade && j.Kind != KindRollback {
		return nil
	}
	// Without its policy the new one would stay down after the next reboot, and a restart of
	// Docker while it had none left it stopped.
	for try := 0; ; try++ {
		err := o.Docker.SetRestart(ctx, j.NewID, j.Policy)
		if err == nil {
			err = o.Docker.Start(ctx, j.NewID)
		}
		if err == nil {
			break
		}
		if try == 5 {
			return fmt.Errorf("Headscale %s passed, but it could not be started with its restart policy %q: %w", j.To, j.Policy.Name, err)
		}
		if err := o.Sleep(ctx, 2*time.Second); err != nil {
			return err
		}
	}
	if !j.Creates {
		// Only untidy: it is stopped, and an uninstall finds it.
		if err := o.Docker.Remove(ctx, j.OldID); err != nil {
			o.Log("remove the container of %s: %v", j.From, err)
		}
	}
	l, err := o.look(ctx, j.NewID)
	if err != nil {
		return err
	}
	j.After = l.fingerprint()
	return nil
}

// undo brings the old container back, whatever part of a swap happened. Repeating it is
// harmless.
func (o *op) undo(ctx context.Context) error {
	j := o.j
	switch j.Kind {
	case KindInstall:
		return o.undoInstall(ctx)
	case KindRestart:
		return o.startAgain(ctx, "")
	case KindCertificate:
		return o.undoCertificate(ctx)
	}
	old, err := o.Docker.Inspect(ctx, j.OldID)
	if errors.Is(err, ErrNoContainer) {
		return o.keepNew(ctx)
	}
	if err != nil {
		return fmt.Errorf("the old container: %w", err)
	}
	// A create or rename whose answer was lost: whatever holds the name now is the new one.
	if j.NewID == "" {
		if c, err := o.Docker.Inspect(ctx, o.Container); err == nil && c.ID != j.OldID && c.Config != nil &&
			(!j.Creates || c.Config.Labels[core.HeadscaleLabel] == core.HeadscaleLabelManaged) {
			j.NewID = c.ID
		} else if err != nil && !errors.Is(err, ErrNoContainer) {
			return err
		}
	}
	if j.NewID != "" {
		if j.Creates {
			if err := o.Docker.Remove(ctx, j.NewID); err != nil {
				return fmt.Errorf("remove the new container: %w", err)
			}
		} else if err := o.park(ctx, j.NewID); err != nil {
			return err
		}
	}
	if strings.TrimPrefix(old.Name, "/") != o.Container {
		if err := o.Docker.Rename(ctx, j.OldID, o.Container); err != nil {
			return fmt.Errorf("give the old container its name back: %w", err)
		}
	}
	err = o.bringBack(ctx)
	// Also when it is unwell: a Headscale that Docker keeps trying to start is better than none,
	// and it must come back after a reboot although this may not be tried again.
	if perr := o.Docker.SetRestart(context.WithoutCancel(ctx), j.OldID, j.Policy); perr != nil && err == nil {
		err = fmt.Errorf("restore the restart policy: %w", perr)
	}
	return err
}

// keepNew: something else deleted the old container, so the new one is all there is.
func (o *op) keepNew(ctx context.Context) error {
	gone := errors.New("the old container no longer exists")
	if o.j.NewID == "" {
		return final(gone)
	}
	if err := o.Docker.SetRestart(ctx, o.j.NewID, o.j.Policy); err != nil {
		return err
	}
	if err := o.Docker.Start(ctx, o.j.NewID); err != nil {
		return err
	}
	return final(fmt.Errorf("%w; Headscale %s was left running", gone, o.j.To))
}

// bringBack starts the old container, alone by now. Its data is current: the versions Berth
// switches between share one schema, and the keys nodes renewed meanwhile are in it. The copy
// made at the stop is put back only when Headscale itself gives up on that data.
func (o *op) bringBack(ctx context.Context) error {
	j := o.j
	if !j.Restoring {
		err := o.startAgain(ctx, j.From)
		var u *unwellError
		if err == nil || !errors.As(err, &u) || !u.exited || j.Restored || j.Backup == "" || inBackup(j.Backup, j.Database) == "" {
			return err
		}
		o.Log("%s does not run on the current database (%v); restoring the copy made at the stop", j.From, err)
		j.Restoring = true
		if err := o.save(j); err != nil {
			return err
		}
	}
	// An earlier attempt gave it its policy: Docker must not start it on half the files.
	if err := o.Docker.SetRestart(ctx, j.OldID, container.RestartPolicy{Name: noRestart}); err != nil {
		return fmt.Errorf("clear the restart policy: %w", err)
	}
	if err := o.Docker.Stop(ctx, j.OldID); err != nil {
		return fmt.Errorf("stop it to restore the backup: %w", err)
	}
	if err := o.restore(j.Backup, j.Database, j.Keys); err != nil {
		return fmt.Errorf("restore the backup: %w", err)
	}
	// Recorded before it writes again: a second restore would lose that.
	j.Restoring, j.Restored = false, true
	if err := o.save(j); err != nil {
		j.Restoring, j.Restored = true, false
		return err
	}
	return o.startAgain(ctx, j.From)
}

// park stops the kept version and gives it its parking name back.
func (o *op) park(ctx context.Context, id string) error {
	c, err := o.Docker.Inspect(ctx, id)
	if err != nil {
		return err
	}
	if err := o.Docker.SetRestart(ctx, id, container.RestartPolicy{Name: noRestart}); err != nil {
		return err
	}
	if err := o.Docker.Stop(ctx, id); err != nil {
		return err
	}
	if strings.TrimPrefix(c.Name, "/") != PreviousName(o.Container) {
		return o.Docker.Rename(ctx, id, PreviousName(o.Container))
	}
	return nil
}

// healthy waits until the container answers as the Headscale it should be.
func (o *op) healthy(ctx context.Context, id, version string, ep Endpoint) error {
	deadline := o.Now().Add(o.HealthWait)
	for {
		c, err := o.Docker.Inspect(ctx, id)
		if errors.Is(err, ErrNoContainer) {
			return err
		}
		if err == nil {
			if c.State == nil || !c.State.Running || c.State.Restarting {
				code := 0
				if c.State != nil {
					code = c.State.ExitCode
				}
				return &unwellError{fmt.Errorf("Headscale %s exited after the start (exit code %d): %s", version, code, o.Docker.Logs(ctx, id)), code > 0 && code < 128, true}
			}
			var a Answer
			if a, err = o.Probe(ctx, ep); err == nil {
				if err = o.judge(a, version); err != nil {
					return &unwellError{error: err} // it answers, and it is not what it should be: waiting changes nothing
				}
				return nil
			}
			err = &unwellError{error: err}
		}
		if !o.Now().Before(deadline) {
			return fmt.Errorf("Headscale %s does not answer after %s: %w", version, o.HealthWait, err)
		}
		if err := o.Sleep(ctx, time.Second); err != nil {
			return err
		}
	}
}

func (o *op) judge(a Answer, version string) error {
	if version != "" {
		got, okG := core.ReleaseNumbers(a.Version)
		want, okW := core.ReleaseNumbers(version)
		if !okG || !okW || got != want {
			return fmt.Errorf("Headscale answers as version %q, not %s", a.Version, version)
		}
	}
	if o.j.PublicKey != "" && a.PublicKey != o.j.PublicKey {
		return errors.New("Headscale answers with another noise key, which no node accepts")
	}
	if o.j.CertFile != "" {
		raw, err := readRegular(o.j.CertFile)
		if err != nil {
			return fmt.Errorf("read the certificate: %w", err)
		}
		disk, err := parseLeaf(raw)
		if err != nil {
			return err
		}
		if a.Leaf == nil || !a.Leaf.Equal(disk) {
			return errors.New("Headscale does not serve the certificate in its files")
		}
	}
	return nil
}

// listedNode is a node as "headscale nodes list" prints it.
type listedNode struct {
	ID        uint64   `json:"id"`
	Name      string   `json:"name"`
	GivenName string   `json:"given_name"`
	IPs       []string `json:"ip_addresses"`
	Online    bool     `json:"online"`
}

// list asks the running Headscale by its own command line over the socket in the container: no
// API key is needed.
func (o *op) list(ctx context.Context, id string, l *look) ([]listedNode, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	argv := []string{"headscale"}
	if c := configArg(slices.Concat(l.spec.Entrypoint, l.spec.Cmd)); c != "" {
		argv = append(argv, "--config", c)
	}
	out, stderr, exit, err := o.Docker.Exec(ctx, id, append(argv, "nodes", "list", "--output", "json"))
	if err != nil {
		return nil, err
	}
	if exit != 0 {
		return nil, fmt.Errorf("headscale nodes list: exit code %d: %s", exit, stderr)
	}
	var nodes []listedNode
	if err := json.Unmarshal(out, &nodes); err != nil {
		return nil, errors.New("headscale nodes list did not print JSON")
	}
	return nodes, nil
}

// online are the nodes connected to Headscale now.
func (o *op) online(ctx context.Context, id string, l *look) ([]MeshNode, error) {
	nodes, err := o.list(ctx, id, l)
	if err != nil {
		return nil, err
	}
	var on []MeshNode
	for _, n := range nodes {
		if !n.Online {
			continue
		}
		name := n.GivenName
		if name == "" {
			name = n.Name
		}
		on = append(on, MeshNode{ID: n.ID, Name: name, IPs: n.IPs})
	}
	return on, nil
}

// self are this machine's own mesh addresses.
func (o *op) self() map[string]bool {
	self := map[string]bool{}
	if as, err := o.LocalAddrs(); err == nil {
		for _, a := range as {
			if meshAddr(a) {
				self[a.String()] = true
			}
		}
	}
	return self
}

// nodesBack waits for the nodes that were connected before. This machine's own node, and at
// least half of all, must return; a few that do not are reported and left to the admin: going
// back would cut the others off once more, and the cause is likely on those machines.
func (o *op) nodesBack(ctx context.Context, id string, l *look) error {
	if len(o.j.Baseline) == 0 {
		return nil
	}
	self := o.self()
	deadline := o.Now().Add(o.NodesWait)
	var missing []MeshNode
	for {
		on, err := o.online(ctx, id, l)
		if err == nil {
			missing = slices.DeleteFunc(slices.Clone(o.j.Baseline), func(b MeshNode) bool {
				return slices.ContainsFunc(on, func(n MeshNode) bool { return n.ID == b.ID })
			})
			if len(missing) == 0 {
				return nil
			}
		}
		if !o.Now().Before(deadline) {
			if err != nil {
				return fmt.Errorf("list the mesh's nodes after the switch: %w", err)
			}
			break
		}
		if err := o.Sleep(ctx, 2*time.Second); err != nil {
			return err
		}
	}
	for _, n := range missing {
		if slices.ContainsFunc(n.IPs, func(ip string) bool { return self[ip] }) {
			return fmt.Errorf("this machine did not reconnect to the mesh within %s", o.NodesWait)
		}
	}
	if back := len(o.j.Baseline) - len(missing); back*2 < len(o.j.Baseline) {
		return fmt.Errorf("only %d of %d nodes reconnected within %s", back, len(o.j.Baseline), o.NodesWait)
	}
	o.j.Missing = missing
	return nil
}

// Restart restarts the container, for a renewed certificate or a changed configuration.
func (h *Helper) Restart(ctx context.Context, in Input) error {
	return h.run(ctx, KindRestart, in, func(o *op) error {
		if err := o.step("restart"); err != nil {
			return err
		}
		l, err := o.ours(ctx, in)
		if err != nil {
			return err
		}
		o.remember(l)
		if err := o.preflight(ctx, l); err != nil {
			return err
		}
		if err := o.phase(phaseStopped); err != nil {
			return err
		}
		return o.restart(ctx, l.c.ID, l.version)
	})
}

func (o *op) restart(ctx context.Context, id, version string) error {
	if err := o.Docker.Stop(ctx, id); err != nil {
		return fmt.Errorf("stop Headscale: %w", err)
	}
	if err := o.Docker.Start(ctx, id); err != nil {
		return fmt.Errorf("start Headscale: %w", err)
	}
	if err := o.step("verify"); err != nil {
		return err
	}
	if err := o.healthy(ctx, id, version, o.j.Endpoint); err != nil {
		return err
	}
	o.j.After = o.j.Before
	return nil
}

// startAgain starts the container as it was before (version "": whatever it is). A start that
// Docker refuses is tried for a while: a port may not be free yet. So is one that ended: once can
// be chance, or Docker restarting; twice with an error is Headscale's own verdict.
func (o *op) startAgain(ctx context.Context, version string) error {
	refused := false
	for try := 1; ; try++ {
		err := o.Docker.Start(ctx, o.j.OldID)
		if err != nil {
			err = fmt.Errorf("start Headscale: %w", err)
		} else if err = o.healthy(ctx, o.j.OldID, version, o.j.Endpoint); err == nil {
			return nil
		}
		var u *unwellError
		if errors.As(err, &u) && (!u.gone || (u.exited && refused)) {
			return err
		}
		if errors.Is(err, ErrNoContainer) {
			return final(err)
		}
		refused = u != nil && u.exited
		if try == startTries {
			return err
		}
		if serr := o.Sleep(ctx, startPause); serr != nil {
			return err
		}
	}
}

// Cleanup removes the kept version once its time is over, and old copies.
func (h *Helper) Cleanup(ctx context.Context, in Input) error {
	if err := h.defaults(); err != nil {
		return err
	}
	if err := privateDir(h.Dir); err != nil {
		return err
	}
	unlock, err := h.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if in.UndoSetup {
		return h.undoSetup(ctx)
	}
	if in.SetupDone {
		if err := os.Remove(h.setupPath()); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	h.pruneBackups()
	if p := h.previous(ctx); p != nil && !h.Now().Before(p.Until) {
		return (&op{Helper: h}).discard(ctx, PreviousName(h.Container), true)
	}
	return nil
}
