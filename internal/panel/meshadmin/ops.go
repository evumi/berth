package meshadmin

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/headscale"
	"github.com/evumi/berth/internal/panel/maintenance"
	"github.com/evumi/berth/internal/panel/mesh"
)

const (
	auditTarget = "headscale"

	// notStarted is how long the journal may be seen without the operation after it was sent;
	// lost how long the agent may stay away before the panel stops waiting.
	notStarted = time.Minute
	lost       = 45 * time.Minute
	// agentWait is how long a step waits for an agent that is not connected.
	agentWait = 5 * time.Minute
	// recoverEvery is the pause between attempts to have an interrupted operation settled.
	recoverEvery = time.Minute

	keyRenewBefore  = 30 * 24 * time.Hour
	keyValidity     = 90 * 24 * time.Hour
	keyRetry        = 6 * time.Hour
	certRetry       = 6 * time.Hour
	certUrgent      = 10 * 24 * time.Hour // installed at once, not only in the update window
	certWait        = 15 * time.Minute
	previousMaxLook = time.Hour
)

// errCancelled ends a set-up the admin gave up.
var errCancelled = errors.New("it was cancelled")

// begin takes the maintenance lock and stores the new operation.
func (m *Manager) begin(ctx context.Context, o *opRecord) error {
	release, err := m.cfg.Maintenance.Acquire(maintenance.Headscale)
	if err != nil {
		var b *maintenance.Busy
		code := "operation_running"
		if errors.As(err, &b) {
			switch b.Holder {
			case maintenance.PanelUpgrade:
				code = "panel_updating"
			case maintenance.Agents:
				code = "agents_updating"
			case maintenance.PanelMove:
				code = "panel_moving"
			}
		}
		return refuse(why(code, upper(err.Error())+"."))
	}
	if m.moving(ctx) {
		release()
		return errMoving()
	}
	o.ID, o.State, o.StartedAt, o.MissingNodes = newID(), OpRunning, m.now(), []NodeRef{}
	m.saveMu.Lock()
	if err := save(ctx, m.cfg.Store, keyOperation, o); err != nil {
		m.saveMu.Unlock()
		release()
		return err
	}
	m.mu.Lock()
	m.op, m.release = o, release
	run := m.ctx
	m.mu.Unlock()
	m.saveMu.Unlock()
	m.audit(ctx, "started", o)
	go m.drive(run)
	return nil
}

func upper(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func (m *Manager) audit(ctx context.Context, what string, o *opRecord) {
	meta := map[string]any{"operation": o.ID, "automatic": o.Actor == ""}
	if o.From != "" || o.To != "" {
		meta["from"], meta["to"] = o.From, o.To
	}
	if o.Domain != "" {
		meta["domain"] = o.Domain
	}
	if what == "finished" {
		meta["state"] = o.State
		if o.Error != "" {
			meta["error"] = o.Error
		}
	}
	m.cfg.Audit(ctx, o.Actor, "mesh."+o.Kind+"_"+what, auditTarget, meta)
}

// current is a copy of the running operation.
func (m *Manager) current() opRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return *m.op
}

// update changes the operation and stores it.
func (m *Manager) update(ctx context.Context, f func(*opRecord)) {
	m.updateIf(ctx, func(o *opRecord) bool { f(o); return true })
}

// updateIf decides and changes in one: f returns false to leave the operation as it is.
func (m *Manager) updateIf(ctx context.Context, f func(*opRecord) bool) bool {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	m.mu.Lock()
	if m.op == nil { // a cancelled set-up that just ended
		m.mu.Unlock()
		return false
	}
	next := *m.op
	if !f(&next) {
		m.mu.Unlock()
		return false
	}
	changed := !reflect.DeepEqual(next, *m.op)
	m.op = &next
	m.mu.Unlock()
	if changed {
		// Decided, so stored: also when the request that decided it is given up.
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := save(sctx, m.cfg.Store, keyOperation, &next); err != nil {
			m.log.Error("store the mesh operation", "err", err)
		}
	}
	return true
}

// forget drops the operation, if it is still this one.
func (m *Manager) forget(ctx context.Context, id string) {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	m.mu.Lock()
	mine := m.op != nil && m.op.ID == id
	if mine {
		m.op = nil
	}
	m.mu.Unlock()
	if !mine {
		return
	}
	if err := m.cfg.Store.DeleteSystemSetting(ctx, keyOperation); err != nil && !errors.Is(err, core.ErrNotFound) {
		m.log.Error("forget the cancelled set-up", "err", err)
	}
}

func (m *Manager) step(ctx context.Context, step string) {
	m.update(ctx, func(o *opRecord) { o.Step = step })
}

// drive carries the stored operation to its end. It is also how one goes on after the panel
// restarted: every part looks at what is there before it does anything.
func (m *Manager) drive(ctx context.Context) {
	o := m.current()
	var err error
	switch o.Kind {
	case OpSetup:
		err = m.driveSetup(ctx)
	case OpCertificate:
		err = m.driveCertificate(ctx)
	default:
		op := map[string]string{OpUpgrade: "upgrade", OpRollback: "rollback", OpRestart: "restart"}[o.Kind]
		var j *headscale.Journal
		if j, err = m.onMachine(ctx, op, m.input); err == nil {
			err = m.record(ctx, j)
		}
	}
	if ctx.Err() != nil {
		return // the panel stops; it goes on after the start
	}
	if errors.Is(err, errRestarting) {
		return
	}
	m.finish(ctx, err)
}

// errRestarting: the panel restarts and continues the operation then.
var errRestarting = errors.New("the panel restarts")

// ended is an operation root finished without success.
type ended struct{ j *headscale.Journal }

func (e *ended) Error() string { return e.j.Error }

func (m *Manager) finish(ctx context.Context, err error) {
	m.update(ctx, func(o *opRecord) {
		now := m.now()
		o.FinishedAt, o.State, o.Error, o.DNS = &now, OpDone, "", nil
		if err != nil {
			o.State, o.Error = OpFailed, err.Error()
			var e *ended
			if errors.As(err, &e) && e.j.State == headscale.StateRolledBack {
				o.State = OpRolledBack
			}
		}
	})
	o := m.current()
	m.audit(ctx, "finished", &o)
	if err == errCancelled {
		// What the admin gave up, and is gone again, is no failure to show.
		m.forget(ctx, o.ID)
	}
	m.mu.Lock()
	release := m.release
	m.release = nil
	m.v.descAt, m.v.certsAt, m.v.keyAt = time.Time{}, time.Time{}, time.Time{}
	if o.Kind == OpSetup {
		// Looked at while the set-up's own container was there.
		m.v.setup, m.v.setupErr, m.v.setupAt = nil, nil, time.Unix(1, 0)
	}
	m.mu.Unlock()
	// Last: from here on the operation can be another one.
	if release != nil {
		release()
	}
	if err == errCancelled {
		m.log.Info("mesh: the set-up was cancelled")
	} else if err != nil {
		m.log.Error("mesh operation", "kind", o.Kind, "state", o.State, "err", err)
	} else {
		m.log.Info("mesh operation done", "kind", o.Kind, "from", o.From, "to", o.To)
	}
	if m.cfg.Mesh != nil {
		m.check(ctx, true)
		sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := m.cfg.Mesh.Sync(sctx); err != nil {
			m.log.Warn("mesh sync after the operation", "err", err)
		}
	}
	m.kick()
}

// input is what every operation on the managed container needs.
func (m *Manager) input(context.Context) (*headscale.Input, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	in := &headscale.Input{}
	if m.managed != nil {
		in.Fingerprint = m.managed.Fingerprint
	}
	return in, nil
}

// onMachine has the agent start an operation as root and follows its journal to the end.
func (m *Manager) onMachine(ctx context.Context, op string, input func(context.Context) (*headscale.Input, error)) (*headscale.Journal, error) {
	o := m.current()
	absent := errors.New("the operation did not start on the panel's machine (journalctl -u " + headscale.Unit + ")")
	patience := notStarted
	if o.SentAt == nil {
		in, err := input(ctx)
		if err != nil {
			return nil, err
		}
		if err := m.waitAgent(ctx, m.cancelled); err != nil {
			return nil, err
		}
		in.ID = o.ID
		// Stored first: after a restart of the panel the journal tells whether it began.
		m.update(ctx, func(o *opRecord) { o.SentAt = new(m.now()) })
		if err := m.call(ctx, op, in, time.Minute, nil); err != nil {
			var no refusal
			var lostAnswer unanswered
			switch {
			case errors.As(err, &no):
				// The command is sent again when the stream drops, and the second one is refused
				// because the first one runs: the journal knows.
				absent, patience = err, 2*m.cfg.Poll
			case errors.As(err, &lostAnswer):
				absent = err
			default:
				return nil, err
			}
		}
	}
	lastSeen := m.now()
	var absentSince, recoverAt time.Time
	for {
		var st *headscale.Journal
		err := m.call(ctx, "status", nil, 30*time.Second, &st)
		now := m.now()
		switch {
		case err != nil:
			if now.Sub(lastSeen) > lost {
				return nil, fmt.Errorf("the agent on the panel's machine no longer answers, so the result is unknown: %w", err)
			}
		case st == nil || st.ID != o.ID:
			lastSeen = now
			if absentSince.IsZero() || (st != nil && st.State == headscale.StateRunning && !st.Interrupted) {
				absentSince = now // or root is still settling an earlier one, before this one
			}
			if now.Sub(absentSince) > patience {
				return nil, absent
			}
		case st.State != headscale.StateRunning:
			if st.State != headscale.StateDone {
				return nil, &ended{j: st}
			}
			return st, nil
		default:
			lastSeen = now
			m.progress(ctx, st)
			if st.Interrupted && (recoverAt.IsZero() || now.Sub(recoverAt) >= recoverEvery) {
				// Its process died without the machine restarting; the agent settles it at its
				// own start only. That can fail too (Docker is down), until root gives up.
				if m.call(ctx, "recover", nil, time.Minute, nil) == nil {
					recoverAt = now
				}
			}
		}
		if err := pause(ctx, m.cfg.Poll); err != nil {
			return nil, err
		}
	}
}

func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// progress shows root's steps, where the operation's own list has them.
func (m *Manager) progress(ctx context.Context, st *headscale.Journal) {
	o := m.current()
	if o.Kind == OpSetup || st.Step == "" {
		return
	}
	step := st.Step
	if o.Kind == OpRollback && step == "nodes" {
		step = "verify"
	}
	m.update(ctx, func(o *opRecord) {
		o.Step = step
		if st.From != "" {
			o.From = st.From
		}
		if st.To != "" {
			o.To = st.To
		}
	})
}

// record takes over what a finished operation left: the container's new fingerprint, and the
// nodes that are still away.
func (m *Manager) record(ctx context.Context, j *headscale.Journal) error {
	nodes, _ := m.cfg.Store.ListNodes(ctx)
	var missing []NodeRef
	for _, n := range j.Missing {
		ref := NodeRef{ID: strconv.FormatUint(n.ID, 10), Name: n.Name}
		for _, b := range nodes {
			if slices.Contains(n.IPs, b.BackendIP) {
				ref = nodeRef(b)
			}
		}
		missing = append(missing, ref)
	}
	m.update(ctx, func(o *opRecord) {
		o.From, o.To = j.From, j.To
		if missing != nil {
			o.MissingNodes = missing
		}
	})
	return m.setManaged(ctx, func(r *managedRecord) {
		if j.After != "" {
			r.Fingerprint = j.After
		}
	})
}

// setManaged changes the record of the managed Headscale (no-op without one).
func (m *Manager) setManaged(ctx context.Context, f func(*managedRecord)) error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	m.mu.Lock()
	if m.managed == nil {
		m.mu.Unlock()
		return nil
	}
	next := *m.managed
	m.mu.Unlock()
	f(&next)
	if err := save(ctx, m.cfg.Store, keyManaged, &next); err != nil {
		return err
	}
	m.mu.Lock()
	m.managed = &next
	m.mu.Unlock()
	return nil
}

// setRecord replaces the record; nil removes it.
func (m *Manager) setRecord(ctx context.Context, r *managedRecord) error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	var err error
	if r != nil {
		err = save(ctx, m.cfg.Store, keyManaged, r)
	} else if err = m.cfg.Store.DeleteSystemSetting(ctx, keyManaged); errors.Is(err, core.ErrNotFound) {
		err = nil
	}
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.managed = r
	m.mu.Unlock()
	return nil
}

// settleFrom corrects the panel's record from the machine's journal when the panel missed the
// end of an operation (the agent was away for too long, or this database is an older copy).
func (m *Manager) settleFrom(ctx context.Context, d *headscale.Description) {
	j := d.Operation
	if j == nil || j.State != headscale.StateDone || j.After == "" || j.After != d.Fingerprint {
		return
	}
	m.mu.Lock()
	r, op := m.managed, m.op
	follows := r != nil && r.Fingerprint != d.Fingerprint && r.Fingerprint == j.Before && (r.PublicKey == "" || r.PublicKey == d.PublicKey)
	// A set-up is more than what root did: the journal cannot say that the machine joined.
	mine := op != nil && op.ID == j.ID && op.Kind != OpSetup && op.State == OpFailed && r != nil && (follows || r.Fingerprint == d.Fingerprint)
	var o opRecord
	if mine {
		o = *op
	}
	m.mu.Unlock()
	if !follows && !mine {
		return
	}
	installed := o.Kind == OpCertificate && o.Cert != "" && d.CertDisk != nil && d.CertDisk.SHA256 == o.Cert
	if err := m.setManaged(ctx, func(r *managedRecord) {
		r.Fingerprint = d.Fingerprint
		if installed {
			r.took(&o)
		}
	}); err != nil {
		m.log.Error("store the mesh record", "err", err)
		return
	}
	if installed {
		if err := m.trust(ctx, o.Cert); err != nil {
			m.log.Error("store the mesh settings", "err", err)
		}
	}
	if mine {
		m.updateIf(ctx, func(o *opRecord) bool {
			if o.ID != j.ID {
				return false
			}
			o.State, o.Error, o.FinishedAt = OpDone, "", j.FinishedAt
			return true
		})
	}
	m.log.Info("mesh: took over the result of an operation the panel did not see end", "operation", j.ID)
}

// took records the certificate a finished operation installed.
func (r *managedRecord) took(o *opRecord) {
	r.Installed, r.CertHost, r.Overwritten = o.Cert, o.Domain, false
	if o.CertMode != "" {
		r.CertMode = o.CertMode
	}
}

// settleCertificate records Berth's own certificate when Headscale serves it and this database,
// an older copy, does not know: sent with the wrong predecessor it would look overwritten. One
// that is only on the disk is installed again: Headscale still has to load it.
func (m *Manager) settleCertificate(ctx context.Context, d *headscale.Description) {
	m.mu.Lock()
	r := m.managed
	m.mu.Unlock()
	if r == nil || r.CertMode != CertBerth || m.cfg.Certs == nil || d.CertDisk == nil || d.CertServed == nil || d.CertDisk.SHA256 != d.CertServed.SHA256 {
		return
	}
	now := d.CertDisk.SHA256
	set := m.cfg.Settings
	if now == r.Installed && !r.Overwritten && (set.trusted == nil || set.trusts(now)) {
		return
	}
	c, err := m.cfg.Certs.MeshCertificate(ctx, r.CertHost)
	if err != nil {
		return
	}
	if sha, _ := leafSHA(c.CertPEM); sha != now {
		return
	}
	err = m.setManaged(ctx, func(r *managedRecord) { r.Installed, r.Overwritten = now, false })
	if err == nil {
		err = m.trust(ctx, now)
	}
	if err != nil {
		m.log.Error("store the mesh record", "err", err)
	}
}

// ---------- requests ----------

// guard refuses an operation on a Headscale that Berth does not manage, or does not
// recognize any more. It looks at the machine again first.
func (m *Manager) guard(ctx context.Context) (managedRecord, error) {
	m.mu.Lock()
	managed := m.managed != nil && m.cfg.Mesh != nil
	m.mu.Unlock()
	if !managed {
		return managedRecord{}, refuse(why("not_managed", "Berth does not manage this Headscale."))
	}
	if h := m.cfg.Maintenance.Holder(); h != "" {
		return managedRecord{}, m.busyWith(h)
	}
	if m.moving(ctx) {
		return managedRecord{}, errMoving()
	}
	m.checkMu.Lock()
	m.look(context.WithoutCancel(ctx)) // the page shows what it finds
	m.checkMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.v.descErr; r != nil {
		return managedRecord{}, refuse(*r)
	}
	if r := driftOf(m.managed, m.v.desc); r != nil {
		return managedRecord{}, refuse(why("drift", r.Message+" Look at it and take it over again."))
	}
	return *m.managed, nil
}

func (m *Manager) moving(ctx context.Context) bool {
	return m.cfg.PanelMoving != nil && m.cfg.PanelMoving(ctx)
}

func errMoving() error {
	return refuse(why("panel_moving", "The panel is being moved to another node. Finish or cancel the move first."))
}

func (m *Manager) busyWith(holder string) error {
	return refuse(why(map[string]string{maintenance.PanelUpgrade: "panel_updating", maintenance.Agents: "agents_updating", maintenance.PanelMove: "panel_moving"}[holder]+
		map[bool]string{true: "operation_running"}[holder == maintenance.Headscale], upper((&maintenance.Busy{Holder: holder}).Error())+"."))
}

// Adopt takes the Headscale over: Berth may upgrade and restart it from now on. Nothing on the
// machine changes.
func (m *Manager) Adopt(ctx context.Context, actor string) (*Status, error) {
	if m.cfg.Mesh == nil {
		return nil, refuse(why("not_found", "No Headscale is configured."))
	}
	if h := m.cfg.Maintenance.Holder(); h != "" {
		return nil, m.busyWith(h)
	}
	m.mu.Lock()
	again := m.managed != nil
	m.mu.Unlock()
	if again && m.drift() == nil {
		return nil, refuse(why("already_managed", "Berth already manages this Headscale."))
	}
	m.checkMu.Lock()
	m.look(context.WithoutCancel(ctx))
	m.checkMu.Unlock()
	m.mu.Lock()
	d, reasons, not, old := m.v.desc, m.v.adopt, m.v.descErr, m.managed
	m.mu.Unlock()
	switch {
	case not != nil:
		return nil, refuse(*not)
	case d == nil:
		return nil, refuse(why("check_failed", "The check failed; try again."))
	case len(reasons) > 0:
		return nil, refuse(reasons[0])
	}
	r := &managedRecord{Container: d.Container, Fingerprint: d.Fingerprint, PublicKey: d.PublicKey, CertMode: CertFiles, By: actor, At: m.now()}
	if old != nil && old.PublicKey == r.PublicKey {
		r.CertMode, r.CertHost, r.Installed, r.Overwritten = old.CertMode, old.CertHost, old.Installed, old.Overwritten
	}
	if err := m.setRecord(ctx, r); err != nil {
		return nil, err
	}
	m.cfg.Audit(ctx, actor, "mesh.adopted", auditTarget, map[string]any{"container": r.Container, "version": d.Version, "again": again})
	return m.Status(ctx)
}

// Release hands it back: Berth only watches it again. It keeps running as it is.
func (m *Manager) Release(ctx context.Context, actor string) (*Status, error) {
	if h := m.cfg.Maintenance.Holder(); h == maintenance.Headscale {
		return nil, m.busyWith(h)
	}
	m.mu.Lock()
	r := m.managed
	m.mu.Unlock()
	if r == nil {
		return nil, refuse(why("not_managed", "Berth does not manage this Headscale."))
	}
	if err := m.setRecord(ctx, nil); err != nil {
		return nil, err
	}
	m.cfg.Audit(ctx, actor, "mesh.released", auditTarget, map[string]any{"container": r.Container})
	m.kick()
	return m.Status(ctx)
}

func (m *Manager) start(ctx context.Context, o *opRecord) (*Status, error) {
	if err := m.begin(ctx, o); err != nil {
		return nil, err
	}
	return m.Status(ctx)
}

// Upgrade moves Headscale to the version this release is verified with.
func (m *Manager) Upgrade(ctx context.Context, actor string) (*Status, error) {
	if _, err := m.guard(ctx); err != nil {
		return nil, err
	}
	m.mu.Lock()
	from := m.v.desc.Version
	m.mu.Unlock()
	if atLeast(from, core.HeadscaleVersion) {
		return nil, refuse(why("already_current", "Headscale is already "+from+"."))
	}
	return m.start(ctx, &opRecord{Operation: Operation{Kind: OpUpgrade, Step: "prepare", From: from, To: core.HeadscaleVersion}, Actor: actor})
}

// Rollback starts the version kept from the last upgrade.
func (m *Manager) Rollback(ctx context.Context, actor string) (*Status, error) {
	if _, err := m.guard(ctx); err != nil {
		return nil, err
	}
	m.mu.Lock()
	from, prev := m.v.desc.Version, m.v.desc.Previous
	m.mu.Unlock()
	if prev == nil {
		return nil, refuse(why("no_previous", "No earlier version is kept on the panel's machine."))
	}
	return m.start(ctx, &opRecord{Operation: Operation{Kind: OpRollback, Step: "prepare", From: from, To: prev.Version}, Actor: actor})
}

// Restart restarts Headscale.
func (m *Manager) Restart(ctx context.Context, actor string) (*Status, error) {
	if _, err := m.guard(ctx); err != nil {
		return nil, err
	}
	return m.start(ctx, &opRecord{Operation: Operation{Kind: OpRestart, Step: "restart"}, Actor: actor})
}

// ---------- certificate ----------

// SetCertificate changes who renews Headscale's certificate.
func (m *Manager) SetCertificate(ctx context.Context, mode, actor string) (*Status, error) {
	if mode != CertFiles && mode != CertBerth {
		return nil, &Error{Kind: core.ErrInvalid, Field: "mode", Reason: why("invalid", "mode is \"files\" or \"berth\".")}
	}
	r, err := m.guard(ctx)
	if err != nil {
		return nil, err
	}
	if mode == CertFiles {
		if err := m.setManaged(ctx, func(r *managedRecord) { r.CertMode, r.Overwritten = CertFiles, false }); err != nil {
			return nil, err
		}
		m.cfg.Audit(ctx, actor, "mesh.certificate_mode", auditTarget, map[string]any{"mode": mode})
		return m.Status(ctx)
	}
	host := hostOf(m.cfg.Settings.LoginServer)
	m.mu.Lock()
	no := m.certBlocked(m.v.desc)
	m.mu.Unlock()
	if no == nil {
		no = m.dnsElsewhere(ctx, host)
	}
	if no != nil {
		return nil, refuse(*no)
	}
	if r.Overwritten || r.CertMode == CertFiles {
		// The admin says the files are Berth's now, whoever wrote them last.
		if err := m.setManaged(ctx, func(r *managedRecord) { r.Installed, r.Overwritten = "", false }); err != nil {
			return nil, err
		}
	}
	return m.start(ctx, &opRecord{Operation: Operation{Kind: OpCertificate, Step: "issue"}, Actor: actor, Domain: host, CertMode: CertBerth})
}

// dnsElsewhere: the CA's challenge for the name would not reach this platform. An answer that
// cannot be had is no obstacle: the order says what is wrong.
func (m *Manager) dnsElsewhere(ctx context.Context, host string) *Reason {
	if m.cfg.Resolve == nil {
		return nil
	}
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	addrs, err := m.cfg.Resolve(rctx, host)
	if err != nil {
		return nil
	}
	nodes, err := m.cfg.Store.ListNodes(ctx)
	if err != nil {
		return nil
	}
	known := false
	for i := range nodes {
		if !nodes[i].Ingress {
			continue
		}
		if ip, ok := publicIP(&nodes[i]); ok {
			known = true
			if slices.Contains(addrs, ip) {
				return nil
			}
		}
	}
	if !known {
		return nil
	}
	return new(why("dns_not_here", host+" does not point to an ingress node of this platform."))
}

func leafSHA(certPEM []byte) (string, *x509.Certificate) {
	b, _ := pem.Decode(certPEM)
	if b == nil {
		return "", nil
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return "", nil
	}
	sum := sha256.Sum256(c.Raw)
	return hex.EncodeToString(sum[:]), c
}

// issued waits until the certificate manager has a usable certificate for the host. The first
// failure ends the wait: repeating a failing order only uses up the CA's limits.
func (m *Manager) issued(ctx context.Context, host string, cancelled func() bool) (certs.MeshCertificate, error) {
	deadline := m.now().Add(certWait)
	for {
		c, err := m.cfg.Certs.MeshCertificate(ctx, host)
		if err != nil {
			return c, err
		}
		if len(c.CertPEM) > 0 && c.NotAfter.After(m.now().Add(24*time.Hour)) {
			return c, nil
		}
		switch {
		case cancelled != nil && cancelled():
			return c, errCancelled
		case c.Error != "":
			return c, fmt.Errorf("no certificate for %s could be issued: %s", host, c.Error)
		case m.now().After(deadline):
			return c, fmt.Errorf("no certificate for %s was issued within %s", host, certWait)
		}
		if err := pause(ctx, m.cfg.Poll); err != nil {
			return c, err
		}
	}
}

func (m *Manager) driveCertificate(ctx context.Context) error {
	o := m.current()
	if o.Step == "issue" {
		// Only now does MeshHosts name the host: asked any earlier, the certificate manager
		// finds nothing to order and sleeps until its next pass.
		m.cfg.Certs.RetryMesh(o.Domain)
	}
	j, err := m.onMachine(ctx, "cert", func(ctx context.Context) (*headscale.Input, error) {
		c, err := m.issued(ctx, o.Domain, nil)
		if err != nil {
			return nil, err
		}
		sha, _ := leafSHA(c.CertPEM)
		m.update(ctx, func(o *opRecord) { o.Step, o.Cert = "install", sha })
		in, err := m.input(ctx)
		if err != nil {
			return nil, err
		}
		m.mu.Lock()
		if m.managed != nil {
			in.InstalledCert = m.managed.Installed
		}
		m.mu.Unlock()
		in.CertPEM, in.KeyPEM = string(c.CertPEM), string(c.KeyPEM)
		return in, nil
	})
	var e *ended
	if errors.As(err, &e) && e.j.ErrorCode == "cert_overwritten" {
		if serr := m.setManaged(ctx, func(r *managedRecord) { r.Overwritten = true }); serr != nil {
			m.log.Error("store the mesh record", "err", serr)
		}
	}
	if err != nil {
		return err
	}
	o = m.current()
	if err := m.setManaged(ctx, func(r *managedRecord) {
		r.took(&o)
		if j.After != "" {
			r.Fingerprint = j.After
		}
	}); err != nil {
		return err
	}
	return m.trust(ctx, o.Cert)
}

// trust makes the panel accept the certificate that a Headscale set up from the page serves
// now, whoever signed it.
func (m *Manager) trust(ctx context.Context, sha string) error {
	m.cfg.Settings.trust(sha)
	var conf *configRecord
	if err := load(ctx, m.cfg.Store, keyConfig, &conf); err != nil || conf == nil {
		return err
	}
	conf.Cert = sha
	return save(ctx, m.cfg.Store, keyConfig, conf)
}

// ---------- API key ----------

// RotateKey replaces the panel's API key by one Berth keeps, encrypted, in its database.
func (m *Manager) RotateKey(ctx context.Context, actor string) (*Status, error) {
	r, err := m.guard(ctx)
	if err != nil {
		return nil, err
	}
	release, err := m.cfg.Maintenance.Acquire(maintenance.Headscale)
	if err != nil {
		return nil, m.busyWith(m.cfg.Maintenance.Holder())
	}
	defer release()
	if m.moving(ctx) { // the new panel gets the key as it is now
		return nil, errMoving()
	}
	if err := m.rotate(ctx, r, actor); err != nil {
		return nil, &Error{Kind: core.ErrConflict, Reason: why("rotate_failed", upper(err.Error())+".", "detail", err.Error())}
	}
	return m.Status(ctx)
}

func (m *Manager) rotate(ctx context.Context, r managedRecord, actor string) error {
	c := m.cfg.Mesh.Client()
	expires := m.now().Add(keyValidity)
	plain, err := c.CreateAPIKey(ctx, expires)
	var ae *mesh.APIError
	if errors.As(err, &ae) && (ae.Status == 401 || ae.Status == 403) {
		// The present key is no good any more: root makes one on the machine.
		var k headscale.Key
		if err := m.call(ctx, "apikey", &headscale.Input{Fingerprint: r.Fingerprint}, time.Minute, &k); err != nil {
			return fmt.Errorf("make an API key: %w", err)
		}
		plain, expires, err = k.Key, k.ExpiresAt, nil
	}
	if err != nil {
		return fmt.Errorf("make an API key: %w", err)
	}
	return m.useKey(ctx, plain, expires, actor)
}

// useKey verifies, stores and switches to a new key, then ends the one it replaces.
func (m *Manager) useKey(ctx context.Context, plain string, expires time.Time, actor string) error {
	probe, err := mesh.NewClient(m.settings.URL, plain, m.cfg.HTTPClient)
	if err != nil {
		return err
	}
	keys, err := probe.APIKeys(ctx)
	if err != nil {
		return fmt.Errorf("the new API key does not work: %w", err)
	}
	m.mu.Lock()
	old, fromDB, env := m.settings.APIKey, m.settings.KeySource == "database", m.settings.EnvKey
	m.mu.Unlock()
	var last *keyRecord
	if err := load(ctx, m.cfg.Store, keyAPIKey, &last); err != nil {
		return err
	}
	rec := keyRecord{ExpiresAt: expires.UTC(), EnvHash: hashKey(env)}
	for _, k := range keys {
		if k.Names(plain) {
			rec.Prefix = strings.TrimSuffix(k.Prefix, "-***")
		}
		// A key from the environment stays valid until it expires by itself: a panel put back
		// to its earlier version or configuration still needs it.
		if (fromDB && k.Names(old)) || (last != nil && slices.Contains(last.Replaced, k.ID)) {
			rec.Replaced = append(rec.Replaced, k.ID)
		}
	}
	if err := storeKey(ctx, m.cfg.Store, m.cfg.Seal, plain, rec); err != nil {
		return err
	}
	if err := m.cfg.Mesh.Client().SetAPIKey(plain); err != nil {
		return err
	}
	m.mu.Lock()
	m.settings.APIKey, m.settings.KeySource = plain, "database"
	m.v.key = APIKey{Prefix: rec.Prefix, ExpiresAt: &rec.ExpiresAt}
	m.mu.Unlock()
	m.cfg.Audit(ctx, actor, "mesh.api_key_rotated", auditTarget, map[string]any{"prefix": rec.Prefix, "expires_at": rec.ExpiresAt, "automatic": actor == ""})
	m.expireOld(ctx)
	return nil
}

func storeKey(ctx context.Context, st Store, seal Sealer, plain string, rec keyRecord) error {
	var err error
	if rec.Cipher, rec.Nonce, err = seal.SealCertKey(apiKeySealID, []byte(plain)); err != nil {
		return fmt.Errorf("encrypt the API key: %w", err)
	}
	return save(ctx, st, keyAPIKey, &rec)
}

// expireOld ends the replaced keys; it is tried again with every round of maintenance.
func (m *Manager) expireOld(ctx context.Context) {
	var rec *keyRecord
	if err := load(ctx, m.cfg.Store, keyAPIKey, &rec); err != nil || rec == nil || len(rec.Replaced) == 0 {
		return
	}
	before := len(rec.Replaced)
	rec.Replaced = slices.DeleteFunc(rec.Replaced, func(id string) bool {
		err := m.cfg.Mesh.Client().ExpireAPIKey(ctx, id)
		if ae, ok := errors.AsType[*mesh.APIError](err); ok && ae.Status == 404 {
			return true // deleted
		}
		if err != nil {
			m.log.Warn("mesh: expire the replaced API key", "err", err)
		}
		return err == nil
	})
	if len(rec.Replaced) == before {
		return
	}
	if err := save(ctx, m.cfg.Store, keyAPIKey, rec); err != nil {
		m.log.Warn("mesh: store the API key record", "err", err)
	}
}

// ---------- what Berth does by itself ----------

func (m *Manager) renewKey(ctx context.Context, r managedRecord, now time.Time) {
	release, err := m.cfg.Maintenance.Acquire(maintenance.Headscale)
	if err != nil {
		return
	}
	defer release()
	if m.moving(ctx) {
		return
	}
	m.mu.Lock()
	m.keyTry = now
	m.mu.Unlock()
	if err := m.rotate(ctx, r, ""); err != nil {
		m.log.Error("mesh: renew the API key", "err", err)
	}
}

// maintain renews the key and the certificate and removes what an upgrade kept. Nothing here
// changes Headscale's version.
func (m *Manager) maintain(ctx context.Context) {
	if m.cfg.Mesh == nil || m.cfg.Maintenance.Holder() != "" || m.moving(ctx) {
		return
	}
	m.mu.Lock()
	r, v, set, now := m.managed, m.v, m.settings, m.now()
	idle := m.op == nil || m.op.State != OpRunning
	drift := driftOf(r, v.desc)
	keyTry, certTry := m.keyTry, m.certTry
	m.mu.Unlock()
	if r == nil || !idle || drift != nil || v.health != HealthOK || v.desc == nil {
		return
	}
	if set.KeySource == "database" {
		refused := v.key.Error != ""
		if !refused {
			m.expireOld(ctx)
		}
		at := v.key.ExpiresAt
		if (refused || (at != nil && at.Sub(now) < keyRenewBefore)) && now.Sub(keyTry) >= keyRetry {
			m.renewKey(ctx, *r, now)
		}
	}
	if p := v.desc.Previous; p != nil && now.After(p.Until) {
		if err := m.call(ctx, "cleanup", &headscale.Input{}, time.Minute, nil); err != nil {
			m.log.Warn("mesh: remove the version kept from the last upgrade", "err", err)
		} else {
			m.mu.Lock()
			m.v.descAt = time.Time{}
			m.mu.Unlock()
		}
	}
	if r.CertMode != CertBerth || r.Overwritten || m.cfg.Certs == nil || now.Sub(certTry) < certRetry {
		return
	}
	c, err := m.cfg.Certs.MeshCertificate(ctx, r.CertHost)
	if err != nil || len(c.CertPEM) == 0 || !c.NotAfter.After(now) {
		return
	}
	sha, _ := leafSHA(c.CertPEM)
	if sha == "" || sha == r.Installed {
		return
	}
	// One failed handshake says nothing about the time left; the file does.
	present := v.desc.CertServed
	if present == nil {
		present = v.desc.CertDisk
	}
	urgent := present == nil || present.NotAfter.Sub(now) < certUrgent
	if !urgent && (m.cfg.Window == nil || !m.cfg.Window(ctx)) {
		return
	}
	m.mu.Lock()
	m.certTry = now
	m.mu.Unlock()
	if err := m.begin(ctx, &opRecord{Operation: Operation{Kind: OpCertificate, Step: "issue"}, Domain: r.CertHost}); err != nil {
		m.log.Warn("mesh: install the renewed certificate", "err", err)
	}
}
