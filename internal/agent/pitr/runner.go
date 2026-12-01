package pitr

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/backup"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agent/volcopy"
	"github.com/evumi/berth/internal/agentpb"
)

// Engine is the part of the container engine client the runner uses (*client.Client).
type Engine interface {
	Exec
	ContainerInspect(ctx context.Context, id string, opts client.ContainerInspectOptions) (client.ContainerInspectResult, error)
}

// Runner executes the PITR commands of the panel on this node. It owns the running archivers.
type Runner struct {
	Docker  Engine
	Volumes *volcopy.Runner
	// Dial limits the storage endpoints the node connects to (the endpoint is tenant input).
	Dial netguard.Policy
	Log  *slog.Logger

	// objects builds the storage client (tests fake it).
	objects func(ctx context.Context, t *agentpb.S3Target) (Objects, error)

	ensureMu  sync.Mutex // one ensure at a time
	mu        sync.Mutex
	archivers map[string]*running
	ctx       context.Context
	cancel    context.CancelFunc
}

type running struct {
	a  *Archiver
	fp string // of the settings it was started with
}

// NewRunner connects a runner to the engine client. Close stops its archivers.
func NewRunner(cli Engine, vol *volcopy.Runner, dial netguard.Policy, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &Runner{Docker: cli, Volumes: vol, Dial: dial, Log: log, archivers: map[string]*running{}, ctx: ctx, cancel: cancel}
	r.objects = func(ctx context.Context, t *agentpb.S3Target) (Objects, error) { return NewObjects(ctx, t, r.Dial) }
	return r
}

// Close stops every archiver (their slots stay: the panel starts them again).
func (r *Runner) Close() {
	r.cancel()
	r.mu.Lock()
	all := make([]*running, 0, len(r.archivers))
	for _, x := range r.archivers {
		all = append(all, x)
	}
	r.mu.Unlock()
	for _, x := range all {
		x.a.Stop()
	}
}

// managed inspects a container the command names and refuses one that is not a running,
// Berth-managed instance.
func (r *Runner) managed(ctx context.Context, id string) (container.InspectResponse, error) {
	ins, err := r.Docker.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return container.InspectResponse{}, fmt.Errorf("database container: %w", err)
	}
	c := ins.Container
	if c.Config == nil || c.Config.Labels[backup.LabelInstance] == "" {
		return c, errors.New("the container is not managed by Berth")
	}
	if c.State == nil || !c.State.Running {
		return c, errors.New("the database container is not running")
	}
	return c, nil
}

// backendAddr is the host address of the container's PostgreSQL port: the binding with a
// specific host IP (loopback or the mesh address), never one that is open to the world.
func backendAddr(c container.InspectResponse) (string, bool) {
	if c.NetworkSettings == nil {
		return "", false
	}
	port, _ := network.PortFrom(5432, network.TCP)
	for _, b := range c.NetworkSettings.Ports[port] {
		if !b.HostIP.IsValid() || b.HostIP.IsUnspecified() {
			continue
		}
		hp, err := strconv.Atoi(b.HostPort)
		if err != nil || hp <= 0 || hp > 65535 {
			continue
		}
		return netip.AddrPortFrom(b.HostIP, uint16(hp)).String(), true
	}
	return "", false
}

func secrets(env map[string]string, t *agentpb.S3Target) []string {
	var out []string
	for _, v := range env {
		if v != "" {
			out = append(out, v)
		}
	}
	return append(out, t.GetSecretKey())
}

func (r *Runner) scrubber(env map[string]string, t *agentpb.S3Target) func(string) string {
	red := redact.New(secrets(env, t))
	return func(s string) string {
		if strings.Contains(s, netguard.ErrNotAllowed.Error()) {
			return "backup target: " + netguard.ErrNotAllowed.Error() // the dial error names the resolved address
		}
		return red.String(s)
	}
}

func validPrefix(p string) error {
	if p == "" || !strings.HasSuffix(p, "/") {
		return errors.New("invalid archive prefix")
	}
	return backup.ValidateKey(p + "x")
}

func fingerprint(req *agentpb.PitrArchive) string {
	h := sha256.New()
	t := req.GetTarget()
	keys := make([]string, 0, len(req.GetDbEnv()))
	for k := range req.GetDbEnv() {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00", req.GetContainerId(), req.GetPrefix(), t.GetEndpoint(), t.GetBucket(), t.GetAccessKey(), t.GetSecretKey(), t.GetRegion())
	for _, k := range keys {
		fmt.Fprintf(h, "%s=%s\x00", k, req.GetDbEnv()[k])
	}
	if enc := req.GetEncryption(); enc != nil && len(enc.GetKey()) > 0 {
		kh := sha256.Sum256(enc.GetKey())
		fmt.Fprintf(h, "enc=%d:%x:%s:%s\x00", enc.GetKeyVersion(), kh, enc.GetOrgId(), enc.GetServiceId())
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Archive handles PitrArchive: ensure (start or keep the archiver, answer with its status),
// status, stop.
func (r *Runner) Archive(ctx context.Context, req *agentpb.PitrArchive) (*agentpb.PitrArchiveStatus, error) {
	id := req.GetContainerId()
	if id == "" {
		return nil, errors.New("container required")
	}
	switch req.GetOp() {
	case "status":
		r.mu.Lock()
		x := r.archivers[id]
		r.mu.Unlock()
		if x == nil {
			return &agentpb.PitrArchiveStatus{State: StateStopped}, nil
		}
		return statusProto(x.a.Snapshot(), x.a.Alive()), nil
	case "stop":
		return r.stopArchiver(ctx, req)
	case "ensure":
		return r.ensure(ctx, req)
	}
	return nil, fmt.Errorf("unknown operation %q", req.GetOp())
}

func (r *Runner) stopArchiver(ctx context.Context, req *agentpb.PitrArchive) (*agentpb.PitrArchiveStatus, error) {
	id := req.GetContainerId()
	r.mu.Lock()
	x := r.archivers[id]
	delete(r.archivers, id)
	r.mu.Unlock()
	if x != nil {
		x.a.Stop()
	}
	if req.GetDropSlot() {
		// The slot is the only thing that makes the primary keep WAL for the archive: dropping
		// it is what lets a disabled archive stop costing disk.
		c, err := r.managed(ctx, id)
		if err != nil {
			return nil, err
		}
		a := r.newArchiver(req, c, nil, nil)
		if err := DropSlot(ctx, a); err != nil {
			return nil, fmt.Errorf("drop the replication slot: %s", a.cfg.Scrub(err.Error()))
		}
	}
	return &agentpb.PitrArchiveStatus{State: StateStopped}, nil
}

func (r *Runner) newArchiver(req *agentpb.PitrArchive, c container.InspectResponse, objs Objects, enc *EncConfig) *Archiver {
	env := req.GetDbEnv()
	rl, _ := ParseLSN(req.GetResumeLsn())
	cfg := ArchiverConfig{
		Addr: func(ctx context.Context) (string, error) {
			// Looked up for every session: a restarted container may have a new port.
			cur, err := r.managed(ctx, req.GetContainerId())
			if err != nil {
				return "", err
			}
			addr, ok := backendAddr(cur)
			if !ok {
				return "", errors.New("the database container has no backend port binding")
			}
			return addr, nil
		},
		User:           env["PGUSER"],
		Password:       env["PGPASSWORD"],
		Database:       env["PGDATABASE"],
		Objects:        objs,
		Prefix:         req.GetPrefix(),
		ResumeTLI:      uint32(max(req.GetResumeTimeline(), 0)),
		ResumeLSN:      rl,
		PartialEvery:   time.Duration(req.GetPartialIntervalSeconds()) * time.Second,
		HeartbeatEvery: 0,
		Scrub:          r.scrubber(env, req.GetTarget()),
		Log:            r.Log,
		Encryption:     enc,
	}
	_ = c
	return NewArchiver(cfg)
}

func (r *Runner) ensure(ctx context.Context, req *agentpb.PitrArchive) (*agentpb.PitrArchiveStatus, error) {
	id := req.GetContainerId()
	if err := validPrefix(req.GetPrefix()); err != nil {
		return nil, err
	}
	env := req.GetDbEnv()
	if env["PGUSER"] == "" || env["PGPASSWORD"] == "" {
		return nil, errors.New("database credentials required")
	}
	scrub := r.scrubber(env, req.GetTarget())
	c, err := r.managed(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, ok := backendAddr(c); !ok {
		return nil, errors.New("the database container has no backend port binding")
	}
	fp := fingerprint(req)
	r.ensureMu.Lock()
	defer r.ensureMu.Unlock()
	r.mu.Lock()
	x := r.archivers[id]
	if x != nil && x.fp == fp && x.a.Alive() {
		r.mu.Unlock()
		return statusProto(x.a.Snapshot(), true), nil
	}
	delete(r.archivers, id)
	r.mu.Unlock()
	// New settings (a rotated key) or a dead archiver: start a new one.
	if x != nil {
		x.a.Stop()
	}
	enc, err := encConfigFromProto(req.GetEncryption())
	if err != nil {
		return nil, err
	}
	objs, err := r.objects(ctx, req.GetTarget())
	if err != nil {
		enc.Clear()
		return nil, errors.New(scrub(err.Error()))
	}
	a := r.newArchiver(req, c, objs, enc)
	a.Start(r.ctx)
	r.mu.Lock()
	r.archivers[id] = &running{a: a, fp: fp}
	r.mu.Unlock()
	return statusProto(a.Snapshot(), true), nil
}

func statusProto(s Status, alive bool) *agentpb.PitrArchiveStatus {
	out := &agentpb.PitrArchiveStatus{
		Running:              alive,
		State:                s.State,
		Timeline:             int32(s.Timeline),
		LagBytes:             max(0, int64(s.Server)-int64(s.Archived)),
		LastError:            s.LastError,
		SlotWalStatus:        s.SlotWALStatus,
		UploadedBytes:        s.UploadedBytes,
		MaxSlotWalKeepSizeMb: int32(s.MaxSlotKeepMB),
	}
	if s.Archived != 0 {
		out.ArchivedLsn = s.Archived.String()
	}
	if s.Server != 0 {
		out.ServerLsn = s.Server.String()
	}
	if !s.RecoverableUntil.IsZero() {
		out.RecoverableUntilUnix = s.RecoverableUntil.Unix()
	}
	for _, g := range s.Gaps {
		pg := &agentpb.PitrGap{Timeline: g.Timeline, FromLsn: g.From.String(), ToLsn: g.To.String(), Reason: g.Reason}
		if !g.FromAt.IsZero() {
			pg.FromUnix = g.FromAt.Unix()
		}
		if !g.ToAt.IsZero() {
			pg.ToUnix = g.ToAt.Unix()
		}
		out.Gaps = append(out.Gaps, pg)
	}
	return out
}

// BaseBackup handles PitrBaseBackup.
func (r *Runner) BaseBackup(ctx context.Context, req *agentpb.PitrBaseBackup) (*agentpb.PitrBaseResult, error) {
	scrub := r.scrubber(req.GetDbEnv(), req.GetTarget())
	if _, err := r.managed(ctx, req.GetContainerId()); err != nil {
		return nil, err
	}
	for _, k := range []string{req.GetObjectKey(), req.GetMetaKey()} {
		if err := backup.ValidateKey(k); err != nil {
			return nil, err
		}
	}
	if req.GetDbEnv()["PGUSER"] == "" || req.GetDbEnv()["PGPASSWORD"] == "" {
		return nil, errors.New("database credentials required")
	}
	enc, err := encConfigFromProto(req.GetEncryption())
	if err != nil {
		return nil, err
	}
	defer enc.Clear()
	objs, err := r.objects(ctx, req.GetTarget())
	if err != nil {
		return nil, errors.New(scrub(err.Error()))
	}
	ctx, cancel := context.WithTimeout(ctx, backup.MaxDuration)
	defer cancel()
	res, err := BaseBackupEncrypted(ctx, r.Docker, req.GetContainerId(), req.GetDbEnv(), objs, req.GetObjectKey(), req.GetMetaKey(), enc, nil)
	if err != nil {
		return nil, errors.New(scrub(err.Error()))
	}
	return &agentpb.PitrBaseResult{ObjectKey: req.GetObjectKey(), SizeBytes: res.Size, StartLsn: res.StartLSN, EndLsn: res.EndLSN, Timeline: int32(res.Timeline),
		ServerVersion: res.ServerVersion, StartedUnix: res.Started.Unix(), FinishedUnix: res.Finished.Unix()}, nil
}

// RestorePrepare handles PitrRestorePrepare.
func (r *Runner) RestorePrepare(ctx context.Context, req *agentpb.PitrRestorePrepare) (*agentpb.PitrRestoreResult, error) {
	scrub := r.scrubber(nil, req.GetTarget())
	if r.Volumes == nil {
		return nil, errors.New("volume import is not available on this node")
	}
	for _, k := range append([]string{req.GetBaseKey()}, req.GetWalKeys()...) {
		if err := backup.ValidateKey(k); err != nil {
			return nil, err
		}
	}
	objs, err := r.objects(ctx, req.GetTarget())
	if err != nil {
		return nil, errors.New(scrub(err.Error()))
	}
	res, err := Prepare(ctx, r.Volumes, objs, req)
	if err != nil {
		return nil, errors.New(scrub(err.Error()))
	}
	return res, nil
}

// RestoreFinish handles PitrRestoreFinish.
func (r *Runner) RestoreFinish(ctx context.Context, req *agentpb.PitrRestoreFinish) (*agentpb.PitrRestoreResult, error) {
	c, err := r.managed(ctx, req.GetContainerId())
	if err != nil {
		return nil, err
	}
	user := req.GetDbEnv()["PGUSER"]
	switch req.GetOp() {
	case "status":
		return RestoreStatus(ctx, r.Docker, req.GetContainerId(), user)
	case "finish":
		pgdata := ""
		for _, e := range c.Config.Env {
			if v, ok := strings.CutPrefix(e, "PGDATA="); ok {
				pgdata = v
			}
		}
		if err := RestoreFinish(ctx, r.Docker, req.GetContainerId(), user, req.GetDbEnv()["PGPASSWORD"], pgdata); err != nil {
			// The password is in the message of a failed statement only through the server, which
			// never echoes it, but scrub regardless.
			return nil, errors.New(r.scrubber(req.GetDbEnv(), nil)(err.Error()))
		}
		return &agentpb.PitrRestoreResult{Done: true}, nil
	}
	return nil, fmt.Errorf("unknown operation %q", req.GetOp())
}

var _ = net.JoinHostPort
