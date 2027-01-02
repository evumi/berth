package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agent/dbimport"
	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/eastwest"
	"github.com/evumi/berth/internal/agent/edge"
	"github.com/evumi/berth/internal/agent/edgelog"
	"github.com/evumi/berth/internal/agent/geoplugin"
	"github.com/evumi/berth/internal/agent/health"
	"github.com/evumi/berth/internal/agent/mesh"
	"github.com/evumi/berth/internal/agent/moeplugin"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agent/otelplugin"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agent/traefik"
	"github.com/evumi/berth/internal/agent/wafplugin"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/buildwire"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/moewire"
	"google.golang.org/protobuf/proto"
)

// dispatcher executes panel commands. It outlives sessions: a command keeps running across a
// reconnect and its result goes to whichever session is current when it finishes (and stays in
// the cache for a retried request_id).
type dispatcher struct {
	log      *slog.Logger
	edgeLogs *edgelog.Buffer
	rt       Runtime
	builder  Builder
	backup   BackupRunner
	// pitr runs the point-in-time recovery commands; nil: refused.
	pitr   PitrRunner
	health *health.Checker
	routes *traefik.Writer
	mesh   *mesh.Joiner
	cache  *resultCache
	cmdSem chan struct{}
	logSem chan struct{}
	send   func(ctx context.Context, m *agentpb.AgentMessage) bool

	streamsMu sync.Mutex
	streams   map[string]context.CancelFunc

	cleanupMu sync.Mutex // one NodeCleanup (or real StorageCleanup) at a time
	storage   storageCache
	dataDir   string // statted for the Storage page when Docker's data root is not reachable

	// P1 multi-node; all optional (nil/empty in single-node tests).
	meshNode *meshNode
	nodeID   string
	certsDir string        // Docker certs.d: the registry CA goes here
	caPEM    func() []byte // panel CA from node.json
	pusher   ImagePusher   // pushes built images to the panel registry

	envProxies EnvProxies // east-west proxies; nil: ApplyEnvProxies is refused

	exec      *execManager    // interactive terminals; nil: refused
	sandboxes *sandboxManager // isolated sandboxes; nil: refused
	runnerRt  EphemeralRunnerRuntime
	runnerOpt func() docker.RunnerRuntimeOpts

	edge          EdgeApplier                 // ingress edge proxy; nil: no edge on this node
	edgeIngestCfg *edge.RawIngestRuntimeConfig // cached SetEdgeIngestConfig for late-bound edge listeners
	relay         PanelRelayApplier           // ingress panel relay; nil: unavailable
	routeMu       sync.Mutex                  // orders edge, relay and Traefik together

	extPorts *externalPortGuard // refuses external ports the node uses; nil: not checked

	config ConfigServer // node-local project config; nil: SetConfig is refused

	endpoints *panelEndpoints // SetPanelEndpoints; nil: refused
	panelMove *panelMover     // PanelMoveIn; nil: refused
	headscale *headscaleOps   // PanelHeadscale; nil: refused

	geo                   *geoplugin.Manager
	waf                   *wafplugin.Manager
	moe                   *moeplugin.Manager
	otel                  *otelplugin.Manager
	otelRecover           func(ctx context.Context, containerID string)
	ingress               *ingressSetup
	ingressListenersReady func() bool
	ingressRoutesReady    bool         // guarded by routeMu, reset on restart
	updater               *selfUpdater // UpdateAgent (self-update); nil: refused

	browse    DatabaseBrowser
	control   DatabaseController // DatabaseControl (clustered database replication); nil: refused
	valkey    ValkeyRunner       // ValkeyExec (project Valkey admin commands); nil: refused
	volumes   *volumeRunner
	exportSem chan struct{}
	importSem chan struct{}
	// dbImport applies database dumps (RunImport); nil: refused.
	dbImport    DatabaseImporter
	dbImportSem chan struct{}

	// staticClient opens a gRPC client to the panel for static bundle staging & uploads.
	staticClient func() (agentpb.AgentServiceClient, error)
	staticDial   netguard.Policy

	// One-off jobs (RunJob) and HTTP deliveries (InvokeHTTP) get their own slots: a job may run
	// for hours and must not hold a command slot. nil: they share cmdSem (tests).
	jobSem    chan struct{}
	httpSem   chan struct{}
	runnerSem chan struct{}
	jobs      jobTable

	// Redaction context of recently invoked containers, by backend address (invoke.go).
	invokeMu     sync.Mutex
	invokeByAddr map[string]*invokeTarget

	// Verified staged static .site metadata cache (static.go).
	staticCacheMu sync.Mutex
	staticCache   map[string]verifiedStaticEntry
}

// DatabaseImporter runs RunImport (*dbimport.Runner).
type DatabaseImporter interface {
	Run(ctx context.Context, req *agentpb.RunImport, open func(context.Context) (dbimport.Source, error), logf dbimport.LogFunc) (*agentpb.ImportResult, error)
}

// EphemeralRunnerRuntime executes one-shot GitHub Actions runner containers (*docker.Runtime).
type EphemeralRunnerRuntime interface {
	RunEphemeralRunner(ctx context.Context, req *agentpb.RunEphemeralRunner, opts docker.RunnerRuntimeOpts) (*agentpb.EphemeralRunnerResult, error)
	StopEphemeralRunner(ctx context.Context, jobID, orgID string) error
}

type DatabaseBrowser interface {
	Browse(context.Context, *agentpb.DatabaseBrowse) (*agentpb.DatabaseBrowseResult, error)
}

// DatabaseController runs DatabaseControl (*dbcontrol.Runner).
type DatabaseController interface {
	Control(context.Context, *agentpb.DatabaseControl) (*agentpb.DatabaseControlResult, error)
}

// ValkeyRunner runs ValkeyExec (*valkey.Runner).
type ValkeyRunner interface {
	Exec(ctx context.Context, req *agentpb.ValkeyExec) (*agentpb.ValkeyResult, error)
}

func (d *dispatcher) result(ctx context.Context, res *agentpb.CommandResult) {
	d.send(ctx, &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Result{Result: res}})
}

// handle is called by the session reader for each PanelMessage; it never blocks on work.
// agentCtx lives as long as the agent, sessCtx as long as the current stream.
func (d *dispatcher) handle(agentCtx, sessCtx context.Context, msg *agentpb.PanelMessage) {
	id := msg.GetRequestId()
	// Terminal traffic bypasses the command cache and semaphore: sessions belong to the stream
	// and answer with ExecOutput, never a CommandResult.
	if isExec(msg) {
		d.handleExec(sessCtx, id, msg)
		return
	}
	// Sandbox streaming execs bypass the command cache and semaphore like terminals.
	if isSandboxExec(msg) {
		d.handleSandboxExec(sessCtx, id, msg)
		return
	}
	// OtelBatchAck may arrive with or without a request_id and must never block behind cmdSem.
	if ack := msg.GetOtelBatchAck(); ack != nil {
		if d.otel != nil {
			d.otel.HandleAck(ack)
		}
		if id != "" {
			d.result(sessCtx, &agentpb.CommandResult{RequestId: id, Ok: true})
		}
		return
	}
	if id == "" {
		d.log.Warn("panel message without request_id ignored")
		return
	}
	switch c := msg.GetCmd().(type) {
	case *agentpb.PanelMessage_Ping:
		d.result(sessCtx, &agentpb.CommandResult{RequestId: id, Ok: true})
		return
	case *agentpb.PanelMessage_StopStream:
		d.stopStream(c.StopStream.GetStreamId())
		d.result(sessCtx, &agentpb.CommandResult{RequestId: id, Ok: true})
		return
	case *agentpb.PanelMessage_CancelJob:
		if c.CancelJob.GetOrgId() == "" {
			res := d.cancelJob(agentCtx, c.CancelJob)
			res.RequestId = id
			d.result(agentCtx, res)
			return
		}
		go func() { res := d.cancelJob(agentCtx, c.CancelJob); res.RequestId = id; d.result(agentCtx, res) }()
		return
	case *agentpb.PanelMessage_InspectJob:
		go func() { res := d.inspectJob(sessCtx, c.InspectJob); res.RequestId = id; d.result(sessCtx, res) }()
		return
	case nil:
		d.result(sessCtx, &agentpb.CommandResult{RequestId: id, Error: "unknown command"})
		return
	}

	entry, owner := d.cache.begin(id)
	if !owner {
		go func() {
			if res, ok := entry.wait(agentCtx); ok {
				d.result(agentCtx, res)
			}
		}()
		return
	}

	_, isLogs := msg.GetCmd().(*agentpb.PanelMessage_Logs)
	// Browsing is ephemeral: queue time consumes its budget, and a disconnected
	// requester must not start a database client later. Durable commands keep agentCtx.
	browseCtx := sessCtx
	var browseCancel context.CancelFunc
	if msg.GetDatabaseBrowse() != nil || msg.GetDatabaseQuery() != nil || msg.GetExecuteMoe() != nil || msg.GetEdgeLogs() != nil || msg.GetSandboxUsage() != nil {
		browseCtx, browseCancel = context.WithTimeout(sessCtx, 10*time.Second)
		if msg.GetDatabaseQuery() != nil {
			d.addStream(id, browseCancel)
		}
	}
	// StopStream with the request id stops an import (registered before it waits for a slot,
	// so a stop that arrives early is not lost). The session's end stops it too.
	var importCtx context.Context
	var importCancel context.CancelFunc
	if msg.GetRunImport() != nil {
		importCtx, importCancel = context.WithCancel(sessCtx)
		d.addStream(id, importCancel)
	}
	// The same for a CI runner: until its image is there, no container shows that it is coming.
	runner, runnerCtx := "", agentCtx
	var runnerCancel context.CancelFunc
	if r := msg.GetRunEphemeralRunner(); r != nil {
		runnerCtx, runnerCancel = context.WithCancel(agentCtx)
		runner = runnerStream(r.GetOrgId(), r.GetJobId())
		d.addStream(runner, runnerCancel)
	}
	go func() {
		if importCancel != nil {
			defer importCancel()
			defer d.removeStream(id)
		}
		if runnerCancel != nil {
			defer runnerCancel()
			defer d.removeStream(runner)
		}
		sem := d.cmdSem
		ctx := agentCtx
		if browseCancel != nil {
			defer browseCancel()
			if msg.GetDatabaseQuery() != nil {
				defer d.removeStream(id)
			}
			ctx = browseCtx
		}
		if isLogs {
			// log streams belong to the stream that asked for them
			sem, ctx = d.logSem, sessCtx
		}
		switch msg.GetCmd().(type) {
		case *agentpb.PanelMessage_ExportVolume:
			sem, ctx = d.exportSem, sessCtx
		case *agentpb.PanelMessage_ImportVolume:
			sem, ctx = d.importSem, sessCtx
		case *agentpb.PanelMessage_RunImport:
			// The dump streams over this session's connection (FetchImport); a reconnect ends
			// the import instead of splicing two streams. It may run for hours: own slots.
			sem, ctx = d.dbImportSem, importCtx
		case *agentpb.PanelMessage_RunJob:
			if d.jobSem != nil {
				sem = d.jobSem
			}
		case *agentpb.PanelMessage_RunEphemeralRunner:
			// Ephemeral CI jobs may run for up to an hour and must not starve deployment cmdSem slots.
			ctx = runnerCtx
			if d.runnerSem != nil {
				sem = d.runnerSem
			} else {
				sem = nil
			}
		case *agentpb.PanelMessage_StopEphemeralRunner:
			// Cancelling a running CI job must never wait behind running jobs or deploy slots.
			sem = nil
		case *agentpb.PanelMessage_InvokeHttp, *agentpb.PanelMessage_InvokeWorkerHttp:
			if d.httpSem != nil {
				sem = d.httpSem
			}
		case *agentpb.PanelMessage_NodeCleanup, *agentpb.PanelMessage_StorageCleanup, *agentpb.PanelMessage_StorageReport:
			// Minutes of pruning (or measuring) must not hold a command slot deploys need;
			// cleanupMu serializes cleanups and the report cache measurements instead.
			sem = nil
		case *agentpb.PanelMessage_WafBans, *agentpb.PanelMessage_WafAppEventsJson, *agentpb.PanelMessage_WafSightingsJson:
			// Lifting a ban must not wait for the deploys that hold the command slots.
			sem = nil
		case *agentpb.PanelMessage_VolumeUsage:
			// Sizing volumes walks them; the measurement cache serializes it instead.
			sem = nil
		case *agentpb.PanelMessage_PitrArchive, *agentpb.PanelMessage_PitrBaseBackup,
			*agentpb.PanelMessage_PitrRestorePrepare, *agentpb.PanelMessage_PitrRestoreFinish,
			*agentpb.PanelMessage_RunRestore, *agentpb.PanelMessage_RunVolumeBackup,
			*agentpb.PanelMessage_RunVolumeRestore:
			// Base backups, restores and volume snapshots may run for hours and must not hold
			// the command slots deployments need.
			sem = nil
		case *agentpb.PanelMessage_DatabaseControl:
			// A switchover runs while the deploy holding command slots waits for it, and a
			// MySQL clone takes as long as the copy; the runner serializes per container.
			sem = nil
		case *agentpb.PanelMessage_SandboxFileOp, *agentpb.PanelMessage_SandboxSnapshotOp, *agentpb.PanelMessage_SandboxPoolSync, *agentpb.PanelMessage_SandboxUsage,
			*agentpb.PanelMessage_StartSandbox, *agentpb.PanelMessage_StopSandbox, *agentpb.PanelMessage_DestroySandbox, *agentpb.PanelMessage_PauseSandbox, *agentpb.PanelMessage_ResumeSandbox, *agentpb.PanelMessage_RevertSandbox, *agentpb.PanelMessage_ForkSandbox,
			*agentpb.PanelMessage_SyncSandboxAuth, *agentpb.PanelMessage_SandboxProcessOp, *agentpb.PanelMessage_SandboxCodeOp:
			// Sandbox file/usage/checkpoint/auth/process/code ops use their own bounded semaphores
			// and must not hold deploy command slots. A stop waits up to 20 s for its process.
			// Start, stop and destroy take the sandbox lock instead. None of them may wait for a
			// slot alone: a queued start would run after the destroy that was sent to undo it.
			sem = nil
		}
		abortCanceled := func() {
			res := &agentpb.CommandResult{RequestId: id, Error: "agent shutting down"}
			if browseCancel != nil && ctx.Err() != nil {
				res.Error = "command expired"
			}
			if importCtx != nil {
				res = canceledImport(nil)
				res.RequestId = id
			}
			stopped := runner != "" && d.streamStopped(runner)
			if stopped {
				res.Error = "the runner was stopped"
			}
			d.cache.finish(id, entry, res, stopped)
			d.result(agentCtx, res)
		}
		if ctx.Err() != nil {
			abortCanceled()
			return
		}
		if sem != nil {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				abortCanceled()
				return
			}
			defer func() { <-sem }()
		}
		if ctx.Err() != nil {
			abortCanceled()
			return
		}

		if isLogs {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			d.addStream(id, cancel)
			defer cancel()
		}
		res := d.execute(ctx, id, msg)
		res.RequestId = id
		// A command cut short by shutdown/disconnect is not cached, so its retry runs again.
		// StopStream on a log stream is a normal end.
		keep := ctx.Err() == nil
		if msg.GetDatabaseBrowse() != nil || msg.GetDatabaseQuery() != nil || msg.GetExecuteMoe() != nil || msg.GetEdgeLogs() != nil || msg.GetStorageReport() != nil || msg.GetDiagnoseInstance() != nil || msg.GetSandboxFileOp() != nil || msg.GetSandboxUsage() != nil {
			keep = false
		} // database rows, live sandbox stats, and sandbox file contents must not remain in the result cache; reports have their own
		if isLogs {
			keep = keep || d.streamStopped(id)
			d.removeStream(id)
		}
		if runner != "" {
			keep = keep || d.streamStopped(runner) // a repeated request must not start it after all
		}
		d.cache.finish(id, entry, res, keep)
		d.result(agentCtx, res)
	}()
}

// externalChanged rewrites the external port rules right after a container is removed, so a
// deleted database's allowlist entries and overrides go at once instead of at the next 30 s
// pass (its port is closed with the container anyway).
func (d *dispatcher) externalChanged() {
	rf, okRF := d.envProxies.(interface{ Refresh(context.Context) error })
	if !okRF {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := rf.Refresh(ctx); err != nil {
			d.log.Warn("rewrite external port rules after a removal", "err", err)
		}
	}()
}

func isExec(msg *agentpb.PanelMessage) bool {
	switch msg.GetCmd().(type) {
	case *agentpb.PanelMessage_ExecStart, *agentpb.PanelMessage_ExecInput,
		*agentpb.PanelMessage_ExecResize, *agentpb.PanelMessage_ExecClose:
		return true
	}
	return false
}

func (d *dispatcher) handleExec(sessCtx context.Context, id string, msg *agentpb.PanelMessage) {
	m := d.exec
	if m == nil {
		m = newExecManager(d.log, nil, execLimits{}, d.send)
	}
	switch c := msg.GetCmd().(type) {
	case *agentpb.PanelMessage_ExecStart:
		if id == "" {
			d.log.Warn("exec start without request_id ignored")
			return
		}
		m.start(sessCtx, id, c.ExecStart)
	case *agentpb.PanelMessage_ExecInput:
		m.input(c.ExecInput)
	case *agentpb.PanelMessage_ExecResize:
		m.resize(c.ExecResize)
	case *agentpb.PanelMessage_ExecClose:
		m.close(c.ExecClose.GetStreamId())
	}
}

func isSandboxExec(msg *agentpb.PanelMessage) bool {
	switch msg.GetCmd().(type) {
	case *agentpb.PanelMessage_SandboxExecStart, *agentpb.PanelMessage_SandboxExecCancel:
		return true
	}
	return false
}

func (d *dispatcher) handleSandboxExec(sessCtx context.Context, id string, msg *agentpb.PanelMessage) {
	m := d.sandboxes
	if m == nil {
		m = newSandboxManager(d.log, nil, nil, nil, nil, netguard.Policy{}, d.send)
	}
	switch c := msg.GetCmd().(type) {
	case *agentpb.PanelMessage_SandboxExecStart:
		m.StartExec(sessCtx, id, c.SandboxExecStart)
	case *agentpb.PanelMessage_SandboxExecCancel:
		m.CancelExec(c.SandboxExecCancel.GetStreamId())
	}
}

func (d *dispatcher) addStream(id string, cancel context.CancelFunc) {
	d.streamsMu.Lock()
	d.streams[id] = cancel
	d.streamsMu.Unlock()
}

// removeStream unregisters a stream; it reports whether it was still registered.
func (d *dispatcher) removeStream(id string) bool {
	d.streamsMu.Lock()
	defer d.streamsMu.Unlock()
	_, ok := d.streams[id]
	delete(d.streams, id)
	return ok
}

// stopStream cancels a log stream. The entry is replaced by nil so streamStopped can tell an
// explicit stop from a disconnect.
func (d *dispatcher) stopStream(id string) {
	d.streamsMu.Lock()
	cancel, ok := d.streams[id]
	if ok && cancel != nil {
		d.streams[id] = nil
	}
	d.streamsMu.Unlock()
	if ok && cancel != nil {
		cancel()
	}
}

// runnerStream is the stream id under which a CI runner can be stopped. The panel names the
// runner, not the request that started it.
func runnerStream(orgID, jobID string) string { return "runner\x00" + orgID + "\x00" + jobID }

func (d *dispatcher) streamStopped(id string) bool {
	d.streamsMu.Lock()
	defer d.streamsMu.Unlock()
	c, ok := d.streams[id]
	return ok && c == nil
}

func fail(err error, red *redact.Redactor) *agentpb.CommandResult {
	// errors never carry secret values: scrub anything a lower layer echoed back
	return &agentpb.CommandResult{Error: red.String(err.Error())}
}

func ok() *agentpb.CommandResult { return &agentpb.CommandResult{Ok: true} }

func authSecrets(a *agentpb.RegistryAuth) []string {
	if a == nil {
		return nil
	}
	return []string{a.GetPassword()}
}

// runContainerRedactor builds a split redactor for a RunContainer request: non-env secrets
// (redact list, registry auth password, container file contents) stay strict substring patterns
// and are never downgraded by core.SplitLogValues even if a short non-secret env var shares the
// same value.
func runContainerRedactor(req *agentpb.RunContainer) *redact.Redactor {
	if req == nil {
		return nil
	}
	strict := append(append([]string(nil), req.GetRedact()...), authSecrets(req.GetRegistryAuth())...)
	for _, f := range req.GetFiles() {
		if len(f.GetContent()) > 0 {
			strict = append(strict, string(f.GetContent()))
		}
	}
	var envVals []string
	for k, v := range req.GetEnv() {
		if !systemEnvKey(k) && !core.PublicLogVariable(k, v) {
			envVals = append(envVals, v)
		}
	}
	envStrict, tokenOnly := core.SplitLogValues(envVals, req.GetEnv())
	strict = append(strict, envStrict...)
	return redact.NewSplit(strict, tokenOnly)
}

func (d *dispatcher) execute(ctx context.Context, id string, msg *agentpb.PanelMessage) (res *agentpb.CommandResult) {
	defer func() {
		if r := recover(); r != nil {
			// the panic value may contain request data; log only its type
			d.log.Error("command panicked", "request_id", id, "panic_type", fmt.Sprintf("%T", r))
			res = &agentpb.CommandResult{Error: "internal agent error"}
		}
	}()
	start := time.Now()
	res = d.run(ctx, id, msg)
	d.log.Debug("command done", "request_id", id, "ok", res.GetOk(), "took", time.Since(start))
	return res
}

func (d *dispatcher) run(ctx context.Context, id string, msg *agentpb.PanelMessage) *agentpb.CommandResult {
	switch c := msg.GetCmd().(type) {
	case *agentpb.PanelMessage_Run:
		req := d.withDatabaseHosts(ctx, d.withS3Host(d.withKVURL(ctx, d.withConfigURL(ctx, c.Run))))
		req, otelReg := d.withOtelEnv(ctx, req)
		started := false
		defer func() {
			if otelReg && !started && d.otel != nil {
				d.otel.UnregisterInstance(req.GetInstanceId())
			}
		}()
		red := runContainerRedactor(req)
		if err := d.trustRegistry(req.GetRegistryAuth()); err != nil {
			return fail(fmt.Errorf("trust registry: %w", err), red)
		}
		if len(req.GetExternalPorts()) > 0 {
			ext, okExt := d.envProxies.(ExternalPorts)
			if !okExt {
				return &agentpb.CommandResult{Error: "database external access is not available on this node"}
			}
			if err := d.extPorts.check(req.GetExternalPorts()); err != nil {
				return fail(err, red)
			}
			done, err := ext.PrepareExternal(ctx, req.GetInstanceId(), req.GetNetwork(), req.GetExternalPorts())
			if err != nil {
				if slices.ContainsFunc(req.GetExternalPorts(), eastwest.Restricted) {
					// Publishing without the rules would admit every source.
					done()
					return fail(fmt.Errorf("external port allowlist: %w", err), red)
				}
				d.log.Warn("external port rules not written before start", "instance", req.GetInstanceId(), "err", err)
			}
			defer done()
		}
		if w := req.GetRequiredWriter(); w != "" {
			v, okW := d.rt.(ImageWriterVerifier)
			if !okW {
				return fail(fmt.Errorf("DuckDB writer verification is not available on this node"), red)
			}
			if err := v.VerifyImageWriter(ctx, req.GetImage(), w); err != nil {
				return fail(err, red)
			}
		}
		r, err := d.rt.RunContainer(ctx, req)
		if err != nil {
			return fail(err, red)
		}
		started = true
		if d.config != nil && req.GetNetwork() != "" {
			// On Podman (netavark), the bridge device appears only once the first container on
			// that network starts; bind :7300/:7303 and refresh isolation rules immediately.
			_ = d.config.Network(ctx, req.GetNetwork())
		}
		r.VerifiedWriter = req.GetRequiredWriter()
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Run{Run: r}}

	case *agentpb.PanelMessage_Stop:
		d.invalidateInvoke(c.Stop.GetContainerId())
		if err := d.rt.StopContainer(ctx, c.Stop); err != nil {
			return fail(err, nil)
		}
		return ok()

	case *agentpb.PanelMessage_RecoverContainer:
		rc, okRC := d.rt.(ContainerRecoverer)
		if !okRC {
			return &agentpb.CommandResult{Error: "container recovery is not available on this node"}
		}
		r, err := rc.RecoverContainer(ctx, c.RecoverContainer)
		if err != nil {
			return fail(err, nil)
		}
		if d.otelRecover != nil && c.RecoverContainer.GetContainerId() != "" &&
			(r.GetOutcome() == docker.RecoverStarted || r.GetOutcome() == docker.RecoverRunning || r.GetOutcome() == "") &&
			(c.RecoverContainer.GetInstanceId() == "" || d.otel == nil || !d.otel.HasInstance(c.RecoverContainer.GetInstanceId())) {
			d.otelRecover(ctx, c.RecoverContainer.GetContainerId())
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_RecoverContainer{RecoverContainer: r}}

	case *agentpb.PanelMessage_Remove:
		if c.Remove.GetContainerId() != "" {
			d.invalidateInvoke(c.Remove.GetContainerId())
		}
		if c.Remove.GetContainerId() == "" && c.Remove.GetInstanceId() == "" && c.Remove.GetJobRunId() != "" {
			return d.removeJob(ctx, c.Remove.GetJobRunId(), c.Remove.GetOrgId())
		}
		if c.Remove.GetContainerId() == "" && c.Remove.GetInstanceId() != "" {
			ri, okRI := d.rt.(InstanceRemover)
			if !okRI {
				return &agentpb.CommandResult{Error: "removing by instance id is not available on this node"}
			}
			if err := ri.RemoveInstance(ctx, c.Remove.GetInstanceId()); err != nil {
				return fail(err, nil)
			}
		} else if err := d.rt.RemoveContainer(ctx, c.Remove.GetContainerId()); err != nil {
			return fail(err, nil)
		}
		if c.Remove.GetInstanceId() != "" && d.otel != nil {
			d.otel.UnregisterInstance(c.Remove.GetInstanceId())
		}
		d.externalChanged()
		return ok()

	case *agentpb.PanelMessage_NodeCleanup:
		return d.nodeCleanup(ctx, c.NodeCleanup)
	case *agentpb.PanelMessage_StorageReport:
		return d.storageReport(ctx, c.StorageReport)
	case *agentpb.PanelMessage_StorageCleanup:
		return d.storageCleanup(ctx, c.StorageCleanup)

	case *agentpb.PanelMessage_VolumeUsage:
		return d.volumeUsage(ctx, c.VolumeUsage)

	case *agentpb.PanelMessage_DiagnoseInstance:
		return d.diagnoseInstance(ctx, c.DiagnoseInstance)

	case *agentpb.PanelMessage_ExportVolume:
		if d.volumes == nil {
			return &agentpb.CommandResult{Error: "volume transfers are not available on this node"}
		}
		out, err := d.volumes.Export(ctx, c.ExportVolume)
		if err != nil {
			return &agentpb.CommandResult{Error: err.Error()}
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_VolumeTransfer{VolumeTransfer: out}}

	case *agentpb.PanelMessage_ImportVolume:
		if d.volumes == nil {
			return &agentpb.CommandResult{Error: "volume transfers are not available on this node"}
		}
		out, err := d.volumes.Import(ctx, c.ImportVolume)
		if err != nil {
			return &agentpb.CommandResult{Error: err.Error()}
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_VolumeTransfer{VolumeTransfer: out}}

	case *agentpb.PanelMessage_PanelMoveIn:
		if d.panelMove == nil {
			return &agentpb.CommandResult{Error: "taking the panel is not available on this node"}
		}
		// The token in the command is never logged: failures carry the mover's own messages.
		if err := d.panelMove.handle(ctx, c.PanelMoveIn); err != nil {
			return &agentpb.CommandResult{Error: err.Error()}
		}
		if c.PanelMoveIn.GetCancel() {
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PanelMoveJson{PanelMoveJson: []byte(cancelAck)}}
		}
		return ok()

	case *agentpb.PanelMessage_PanelMoveStatus:
		if d.panelMove == nil {
			return &agentpb.CommandResult{Error: "taking the panel is not available on this node"}
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PanelMoveJson{PanelMoveJson: d.panelMove.status(ctx)}}

	case *agentpb.PanelMessage_PanelMoveHeadscale:
		if d.panelMove == nil {
			return &agentpb.CommandResult{Error: "moving Headscale is not available on this node"}
		}
		out, err := d.panelMove.headscale(ctx, c.PanelMoveHeadscale)
		if err != nil {
			return &agentpb.CommandResult{Error: err.Error()}
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PanelMoveJson{PanelMoveJson: out}}

	case *agentpb.PanelMessage_PanelHeadscale:
		if d.headscale == nil {
			return &agentpb.CommandResult{Error: "managing Headscale is not available on this node"}
		}
		out, err := d.headscale.handle(ctx, c.PanelHeadscale)
		if err != nil {
			return &agentpb.CommandResult{Error: err.Error()}
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_HeadscaleJson{HeadscaleJson: out}}

	case *agentpb.PanelMessage_RemoveOrphanVolume:
		nc, okNC := d.rt.(NodeCleaner)
		if !okNC {
			return &agentpb.CommandResult{Error: "removing volumes is not available on this node"}
		}
		if err := nc.RemoveOrphanVolume(ctx, c.RemoveOrphanVolume.GetName()); err != nil {
			return fail(err, nil)
		}
		return ok()

	case *agentpb.PanelMessage_RemoveVolumes:
		dr, okDR := d.rt.(DataRemover)
		if !okDR {
			return &agentpb.CommandResult{Error: "removing volumes is not available on this node"}
		}
		removed, err := dr.RemoveVolumes(ctx, c.RemoveVolumes)
		res := &agentpb.CommandResult{Ok: err == nil, Result: &agentpb.CommandResult_RemoveVolumes{
			RemoveVolumes: &agentpb.RemoveVolumesResult{Removed: removed}}}
		if err != nil {
			res.Error = err.Error()
		}
		return res

	case *agentpb.PanelMessage_RemoveNetwork:
		dr, okDR := d.rt.(DataRemover)
		if !okDR {
			return &agentpb.CommandResult{Error: "removing networks is not available on this node"}
		}
		if err := dr.RemoveNetwork(ctx, c.RemoveNetwork); err != nil {
			return fail(err, nil)
		}
		return ok()

	case *agentpb.PanelMessage_Pull:
		if err := d.trustRegistry(c.Pull.GetAuth()); err != nil {
			return fail(fmt.Errorf("trust registry: %w", err), redact.New(authSecrets(c.Pull.GetAuth())))
		}
		red := redact.New(authSecrets(c.Pull.GetAuth()))
		pctx := docker.WithPullOrg(ctx, c.Pull.GetOrgId(), c.Pull.GetProjectId())
		var err error
		if c.Pull.GetProgress() {
			err = d.pullWithProgress(pctx, id, c.Pull, red)
		} else {
			err = d.rt.PullImage(pctx, c.Pull.GetImage(), c.Pull.GetAuth())
		}
		if err != nil {
			return fail(err, red)
		}
		if expected := c.Pull.GetExpectedRevision(); expected != "" {
			verifier, supported := d.rt.(interface {
				VerifyImageRevision(context.Context, string, string) error
			})
			if !supported {
				return fail(fmt.Errorf("image revision verification is not available on this node"), red)
			}
			if err := verifier.VerifyImageRevision(ctx, c.Pull.GetImage(), expected); err != nil {
				return fail(err, red)
			}
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Pull{
				Pull: &agentpb.PullImageResult{VerifiedRevision: expected},
			}}
		}
		return ok()

	case *agentpb.PanelMessage_Network:
		if err := d.rt.EnsureNetwork(ctx, c.Network); err != nil {
			return fail(err, nil)
		}
		if d.config != nil {
			d.config.Network(ctx, c.Network.GetName()) // its apps read config from its gateway
		}
		return ok()

	case *agentpb.PanelMessage_Config:
		if d.config == nil {
			return &agentpb.CommandResult{Error: "project config is not served on this node"}
		}
		if err := d.config.Apply(ctx, c.Config); err != nil {
			return fail(err, nil)
		}
		return ok()

	case *agentpb.PanelMessage_PanelEndpoints:
		if d.endpoints == nil {
			return &agentpb.CommandResult{Error: "panel endpoints are not available on this node"}
		}
		if err := d.endpoints.apply(c.PanelEndpoints.GetAddrs(), c.PanelEndpoints.GetMeshControlAddr(), c.PanelEndpoints.GetRetired()); err != nil {
			return fail(err, nil)
		}
		return ok()

	case *agentpb.PanelMessage_Health:
		var h *agentpb.HealthResult
		if c.Health.GetStreamOutput() && c.Health.GetContainerId() != "" {
			h = d.checkHealthWithOutput(ctx, id, c.Health)
		} else {
			h = d.health.Check(ctx, c.Health)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Health{Health: h}}

	case *agentpb.PanelMessage_Routes:
		d.routeMu.Lock()
		defer d.routeMu.Unlock()
		if d.routes == nil || c.Routes.GetVersion() == "" {
			return fail(errors.New("route writer and version are required"), nil)
		}
		if err := ctx.Err(); err != nil {
			return fail(err, nil)
		}
		if err := validateRouteClientIP(c.Routes); err != nil {
			return fail(err, nil)
		}
		staleRoutes := d.routes.Stale(c.Routes.GetVersion())
		if err := d.applyRelay(c.Routes); err != nil {
			return fail(err, nil)
		}
		if err := d.applyEdge(c.Routes); err != nil {
			return fail(err, nil)
		}
		if d.ingress != nil && !staleRoutes {
			d.ingress.updateTrustedProxies(deriveTrustedProxies(clientIPFromRoutes(c.Routes)))
		}
		d.ingressRoutesReady = false
		upgrading := d.ingress.upgradePending()
		r, warn, err := d.routes.Apply(ctx, c.Routes)
		if err != nil {
			return fail(err, nil)
		}
		if upgrading && d.ingress.awaitTraefikUpgrade(ctx) {
			// The Traefik that confirmed is gone: ask the one that took its place.
			if r, warn, err = d.routes.Apply(ctx, c.Routes); err != nil {
				return fail(err, nil)
			}
		}
		d.ingressRoutesReady = r.GetConfirmed()
		return &agentpb.CommandResult{Ok: true, Error: warn, Result: &agentpb.CommandResult_Routes{Routes: r}}

	case *agentpb.PanelMessage_EnvProxies:
		if d.envProxies == nil {
			return &agentpb.CommandResult{Error: "east-west proxies are not available on this node"}
		}
		r, warn, err := d.envProxies.Apply(ctx, c.EnvProxies)
		if err != nil {
			res := fail(err, nil)
			if r != nil {
				res.Result = &agentpb.CommandResult_EnvProxies{EnvProxies: r}
			}
			return res
		}
		return &agentpb.CommandResult{Ok: true, Error: warn, Result: &agentpb.CommandResult_EnvProxies{EnvProxies: r}}

	case *agentpb.PanelMessage_DbIngress:
		ing, okIng := d.envProxies.(DBIngress)
		if !okIng || !ing.Ingress() {
			return &agentpb.CommandResult{Error: "database external ingress is not available on this node"}
		}
		st, err := ing.ApplyDBIngress(ctx, c.DbIngress)
		if err != nil {
			res := fail(err, nil)
			if st != nil {
				res.Result = &agentpb.CommandResult_DbIngress{DbIngress: st}
			}
			return res
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_DbIngress{DbIngress: st}}

	case *agentpb.PanelMessage_PublicTcpProxy:
		pt, okPT := d.envProxies.(PublicTCPProxy)
		if !okPT || !pt.PublicTCPForwarder() {
			return &agentpb.CommandResult{Error: "public tcp forwarder is not available on this node"}
		}
		st, err := pt.ApplyPublicTCPProxy(ctx, c.PublicTcpProxy)
		if err != nil {
			res := fail(err, nil)
			if st != nil {
				res.Result = &agentpb.CommandResult_PublicTcpProxy{PublicTcpProxy: st}
			}
			return res
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PublicTcpProxy{PublicTcpProxy: st}}

	case *agentpb.PanelMessage_ExternalAllowlist:
		ext, okExt := d.envProxies.(ExternalPorts)
		if !okExt {
			return &agentpb.CommandResult{Error: "database external access is not available on this node"}
		}
		if err := ext.SetExternalAllowlist(ctx, c.ExternalAllowlist); err != nil {
			return fail(err, nil)
		}
		return ok()

	case *agentpb.PanelMessage_Logs:
		return d.streamLogs(ctx, id, c.Logs)

	case *agentpb.PanelMessage_RunJob:
		return d.runJob(ctx, id, c.RunJob)

	case *agentpb.PanelMessage_InvokeHttp:
		return d.invokeHTTP(ctx, c.InvokeHttp)
	case *agentpb.PanelMessage_InvokeWorkerHttp:
		if c.InvokeWorkerHttp.GetExpectedContainerId() == "" {
			return &agentpb.CommandResult{Error: "worker invocation requires a container identity"}
		}
		return d.invokeHTTP(ctx, c.InvokeWorkerHttp)

	case *agentpb.PanelMessage_Build:
		return d.build(ctx, id, c.Build)

	case *agentpb.PanelMessage_RunImport:
		return d.runImport(ctx, id, c.RunImport)

	case *agentpb.PanelMessage_StageStaticBundle:
		return d.stageStaticBundle(ctx, c.StageStaticBundle)

	case *agentpb.PanelMessage_PruneStaticBundles:
		return d.pruneStaticBundles(c.PruneStaticBundles)

	case *agentpb.PanelMessage_Backup:
		req := c.Backup
		defer clearBackupEnc(req.GetEncryption())
		vals := []string{req.GetTarget().GetSecretKey()}
		for _, v := range req.GetDbEnv() {
			vals = append(vals, v)
		}
		red := redact.New(vals)
		if d.backup == nil {
			return &agentpb.CommandResult{Error: "backups are not available on this node"}
		}
		r, err := d.backup.Run(ctx, req)
		if err != nil {
			return fail(err, red)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Backup{Backup: r}}

	case *agentpb.PanelMessage_RunRestore:
		req := c.RunRestore
		defer clearBackupEnc(req.GetEncryption())
		vals := []string{req.GetTarget().GetSecretKey()}
		for _, v := range req.GetDbEnv() {
			vals = append(vals, v)
		}
		red := redact.New(vals)
		runner, ok := d.backup.(interface {
			RunRestore(context.Context, *agentpb.RunRestore) (*agentpb.RestoreResult, error)
		})
		if !ok {
			return &agentpb.CommandResult{Error: "database restore requires an updated node agent"}
		}
		r, err := runner.RunRestore(ctx, req)
		if err != nil {
			return fail(err, red)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Restore{Restore: r}}

	case *agentpb.PanelMessage_RunVolumeBackup:
		req := c.RunVolumeBackup
		defer clearBackupEnc(req.GetEncryption())
		red := redact.New([]string{req.GetTarget().GetSecretKey()})
		runner, ok := d.backup.(interface {
			RunVolumeBackup(context.Context, *agentpb.RunVolumeBackup) (*agentpb.VolumeBackupResult, error)
		})
		if !ok {
			return &agentpb.CommandResult{Error: "volume backups require an updated node agent"}
		}
		r, err := runner.RunVolumeBackup(ctx, req)
		if err != nil {
			return fail(err, red)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_VolumeBackup{VolumeBackup: r}}

	case *agentpb.PanelMessage_RunVolumeRestore:
		req := c.RunVolumeRestore
		defer clearBackupEnc(req.GetEncryption())
		red := redact.New([]string{req.GetTarget().GetSecretKey()})
		runner, ok := d.backup.(interface {
			RunVolumeRestore(context.Context, *agentpb.RunVolumeRestore) (*agentpb.VolumeRestoreResult, error)
		})
		if !ok {
			return &agentpb.CommandResult{Error: "volume restore requires an updated node agent"}
		}
		r, err := runner.RunVolumeRestore(ctx, req)
		if err != nil {
			return fail(err, red)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_VolumeRestore{VolumeRestore: r}}

	case *agentpb.PanelMessage_PitrArchive, *agentpb.PanelMessage_PitrBaseBackup,
		*agentpb.PanelMessage_PitrRestorePrepare, *agentpb.PanelMessage_PitrRestoreFinish:
		return d.pitrCommand(ctx, msg)

	case *agentpb.PanelMessage_DatabaseQuery:
		runner, ok := d.browse.(interface {
			Query(context.Context, *agentpb.DatabaseQuery) (*agentpb.DatabaseQueryResult, error)
		})
		if !ok {
			return &agentpb.CommandResult{Error: "database queries require an updated node agent"}
		}
		out, err := runner.Query(ctx, c.DatabaseQuery)
		if err != nil {
			return &agentpb.CommandResult{Error: "database query failed"}
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_DatabaseQuery{DatabaseQuery: out}}
	case *agentpb.PanelMessage_DatabaseControl:
		if d.control == nil {
			return &agentpb.CommandResult{Error: "database clusters require an updated node agent"}
		}
		var hide []string
		if p := c.DatabaseControl.GetPosition(); p != "" {
			hide = append(hide, p)
		}
		out, err := d.control.Control(ctx, c.DatabaseControl)
		if err != nil {
			return fail(err, redact.New(hide))
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_DatabaseControl{DatabaseControl: out}}
	case *agentpb.PanelMessage_DatabaseBrowse:
		if d.browse == nil {
			return &agentpb.CommandResult{Error: "database browsing requires an updated node agent"}
		}
		out, err := d.browse.Browse(ctx, c.DatabaseBrowse)
		if err != nil {
			return fail(err, nil)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_DatabaseBrowse{DatabaseBrowse: out}}
	case *agentpb.PanelMessage_Valkey:
		if d.valkey == nil {
			return &agentpb.CommandResult{Error: "the project Valkey is not available on this node"}
		}
		r, err := d.valkey.Exec(ctx, c.Valkey)
		if err != nil {
			return fail(err, nil)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Valkey{Valkey: r}}

	case *agentpb.PanelMessage_MoePlugin:
		if d.moe == nil {
			return &agentpb.CommandResult{Error: "execution plugin unavailable"}
		}
		if err := d.moe.Set(ctx, c.MoePlugin); err != nil {
			return &agentpb.CommandResult{Error: "execution plugin configuration failed"}
		}
		return ok()
	case *agentpb.PanelMessage_ExecuteMoe:
		if d.moe == nil {
			return &agentpb.CommandResult{Error: "execution plugin unavailable"}
		}
		var in moewire.Request
		if len(c.ExecuteMoe.RequestJson) > moewire.MaxRequest || json.Unmarshal(c.ExecuteMoe.RequestJson, &in) != nil {
			return &agentpb.CommandResult{Error: "invalid execution request"}
		}
		cctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
		out, err := d.moe.Execute(cctx, in)
		code := ""
		if err != nil {
			code = "execution_failed"
			if e, ok := errors.AsType[*moewire.Error](err); ok {
				code = e.Code
			}
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Moe{Moe: &agentpb.ExecuteMoeResult{OutputJson: out, ErrorCode: code}}}
	case *agentpb.PanelMessage_EdgeLogs:
		if d.edgeLogs == nil {
			return &agentpb.CommandResult{Error: "Edge logs are unavailable on this node"}
		}
		data, err := json.Marshal(d.edgeLogs.SnapshotFor(c.EdgeLogs.GetDetailedBackendErrors()))
		if err != nil {
			return &agentpb.CommandResult{Error: "cannot read Edge logs"}
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_EdgeLogsJson{EdgeLogsJson: data}}
	case *agentpb.PanelMessage_GeoIp:
		if d.geo == nil {
			return &agentpb.CommandResult{Error: "GeoIP requires an ingress node"}
		}
		if err := d.geo.Configure(c.GeoIp.Enabled, c.GeoIp.City, c.GeoIp.Version, c.GeoIp.Revision); err != nil {
			return &agentpb.CommandResult{Error: err.Error()}
		}
		return &agentpb.CommandResult{Ok: true}
	case *agentpb.PanelMessage_WafPlugin:
		if d.waf == nil {
			return &agentpb.CommandResult{Error: "WAF requires an ingress node"}
		}
		if err := d.waf.Set(ctx, c.WafPlugin); err != nil {
			return fail(err, nil)
		}
		return ok()
	case *agentpb.PanelMessage_WafBans:
		d.routeMu.Lock()
		e, running := d.edge.(banApplier)
		d.routeMu.Unlock()
		if !running {
			return &agentpb.CommandResult{Error: "the edge proxy is not running on this node"}
		}
		held, err := e.ApplyBans(c.WafBans)
		res := &agentpb.CommandResult{Ok: err == nil, Result: &agentpb.CommandResult_WafBans{WafBans: held}}
		if err != nil {
			res.Error = err.Error()
		}
		return res
	case *agentpb.PanelMessage_WafAppEventsJson:
		d.routeMu.Lock()
		e, running := d.edge.(appEventApplier)
		d.routeMu.Unlock()
		if !running {
			return &agentpb.CommandResult{Error: "the edge proxy is not running on this node"}
		}
		if err := e.ApplyAppEvents(c.WafAppEventsJson); err != nil {
			return &agentpb.CommandResult{Error: err.Error()}
		}
		return ok()
	case *agentpb.PanelMessage_WafSightingsJson:
		d.routeMu.Lock()
		e, running := d.edge.(interface{ ApplySightings([]byte) error })
		d.routeMu.Unlock()
		if !running {
			return &agentpb.CommandResult{Error: "the edge proxy is not running on this node"}
		}
		if err := e.ApplySightings(c.WafSightingsJson); err != nil {
			return &agentpb.CommandResult{Error: err.Error()}
		}
		return ok()
	case *agentpb.PanelMessage_OtelPlugin:
		if d.otel == nil {
			return &agentpb.CommandResult{Error: "OTel plugin unavailable"}
		}
		if err := d.otel.SetPlugin(ctx, c.OtelPlugin); err != nil {
			return fail(err, nil)
		}
		if d.ingress != nil {
			d.ingress.updateTracingEndpoint(d.otel.EdgeLoopbackURL())
		}
		return ok()
	case *agentpb.PanelMessage_OtelConfig:
		if d.otel == nil {
			return &agentpb.CommandResult{Error: "OTel plugin unavailable"}
		}
		if err := d.otel.SetConfig(ctx, c.OtelConfig); err != nil {
			return fail(err, nil)
		}
		if d.ingress != nil {
			d.ingress.updateTracingEndpoint(d.otel.EdgeLoopbackURL())
		}
		return ok()
	case *agentpb.PanelMessage_OtelBatchAck:
		if d.otel != nil {
			d.otel.HandleAck(c.OtelBatchAck)
		}
		return ok()
	case *agentpb.PanelMessage_ConfigureIngress:
		// Held for the whole call, including ingress.configure's synchronous Traefik image
		// pull on a node's first prepare (no existing owned container yet): a route push
		// (PanelMessage_Routes, which also takes routeMu) must never interleave with
		// installing or replacing the owned Traefik container, or ingressRoutesReady and the
		// container it describes could disagree. The pull is a one-time, per-node cost; a
		// route push queued behind it just waits a little longer, not forever.
		d.routeMu.Lock()
		defer d.routeMu.Unlock()
		if d.ingress == nil {
			return fail(errors.New("ingress upgrade unavailable"), nil)
		}
		if c.ConfigureIngress.GetReset_() {
			d.ingressRoutesReady = false
			if err := d.ingress.reset(ctx); err != nil {
				res := fail(err, nil)
				res.IngressCommitted = errors.Is(err, errIngressCommitted)
				return res
			}
			return ok()
		}
		if c.ConfigureIngress.Public && (!d.ingressRoutesReady || d.edge == nil || d.relay == nil || d.ingressListenersReady == nil || !d.ingressListenersReady()) {
			return fail(errors.New("Edge, relay and confirmed routes are required before opening ingress"), nil)
		}
		if c.ConfigureIngress.Public {
			if err := d.ingressPluginsReady(c.ConfigureIngress); err != nil {
				return fail(err, nil)
			}
		}
		if !c.ConfigureIngress.Public {
			d.ingressRoutesReady = false
		}
		_, err := d.ingress.configure(ctx, c.ConfigureIngress.Public, c.ConfigureIngress.Commit)
		if err != nil {
			return fail(err, nil)
		}
		// Rollback removes the marker, but the current process keeps its listeners.
		// Recreating that marker must not restart a healthy process after it confirms
		// the retry's routes: opening would then reach a new, unprepared dispatcher.
		if !c.ConfigureIngress.Public && (d.ingressListenersReady == nil || !d.ingressListenersReady()) {
			d.updater.restartSoon()
		}
		return ok()
	case *agentpb.PanelMessage_UpdateAgent:
		if d.updater == nil {
			return &agentpb.CommandResult{Error: "self-update is not available on this agent"}
		}
		restart, err := d.updater.apply(ctx, c.UpdateAgent)
		if err != nil {
			return &agentpb.CommandResult{Error: err.Error()}
		}
		if restart {
			// The result is queued right after this returns; the restart waits a second for it.
			d.updater.restartSoon()
		}
		return ok()

	case *agentpb.PanelMessage_CreateSandbox:
		req := c.CreateSandbox
		defer func() {
			clearBackupEnc(req.GetSnapshotEncryption())
			for _, dk := range req.GetSnapshotDecryptionKeys() {
				clearBackupEnc(dk)
			}
		}()
		vals := collectCreateSandboxSecrets(req)
		red := redact.New(vals)
		if d.sandboxes == nil {
			return &agentpb.CommandResult{Error: "sandboxes are not available on this node"}
		}
		if err := d.trustRegistry(req.GetRegistryAuth()); err != nil {
			return fail(fmt.Errorf("trust registry: %w", err), red)
		}
		r, err := d.sandboxes.Create(ctx, req)
		if err != nil {
			return fail(err, red)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_CreateSandbox{CreateSandbox: r}}

	case *agentpb.PanelMessage_DestroySandbox:
		if d.sandboxes == nil {
			return &agentpb.CommandResult{Error: "sandboxes are not available on this node"}
		}
		if err := d.sandboxes.Destroy(ctx, c.DestroySandbox); err != nil {
			return fail(err, nil)
		}
		return ok()

	case *agentpb.PanelMessage_StopSandbox:
		if d.sandboxes == nil {
			return &agentpb.CommandResult{Error: "sandboxes are not available on this node"}
		}
		if err := d.sandboxes.Stop(ctx, c.StopSandbox); err != nil {
			return fail(err, nil)
		}
		return ok()

	case *agentpb.PanelMessage_StartSandbox:
		req := c.StartSandbox
		spec := req.GetSpec()
		vals := collectCreateSandboxSecrets(spec)
		red := redact.New(vals)
		if d.sandboxes == nil {
			return &agentpb.CommandResult{Error: "sandboxes are not available on this node"}
		}
		if err := d.trustRegistry(spec.GetRegistryAuth()); err != nil {
			return fail(fmt.Errorf("trust registry: %w", err), red)
		}
		r, err := d.sandboxes.Start(ctx, req)
		if err != nil {
			return fail(err, red)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_StartSandbox{StartSandbox: r}}

	case *agentpb.PanelMessage_PauseSandbox:
		req := c.PauseSandbox
		defer clearBackupEnc(req.GetArchiveEncryption())
		red := redact.New([]string{req.GetArchiveS3().GetSecretKey()})
		if d.sandboxes == nil {
			return &agentpb.CommandResult{Error: "sandboxes are not available on this node"}
		}
		r, err := d.sandboxes.Pause(ctx, req)
		if err != nil {
			return fail(err, red)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PauseSandbox{PauseSandbox: r}}

	case *agentpb.PanelMessage_ResumeSandbox:
		req := c.ResumeSandbox
		defer func() {
			clearBackupEnc(req.GetArchiveEncryption())
			for _, dk := range req.GetArchiveDecryptionKeys() {
				clearBackupEnc(dk)
			}
		}()
		vals := collectCreateSandboxSecrets(req.GetFallbackSpec())
		if s3 := req.GetArchiveS3(); s3 != nil && s3.GetSecretKey() != "" {
			vals = append(vals, s3.GetSecretKey())
		}
		red := redact.New(vals)
		if d.sandboxes == nil {
			return &agentpb.CommandResult{Error: "sandboxes are not available on this node"}
		}
		if err := d.trustRegistry(req.GetFallbackSpec().GetRegistryAuth()); err != nil {
			return fail(fmt.Errorf("trust registry: %w", err), red)
		}
		r, err := d.sandboxes.Resume(ctx, req)
		if err != nil {
			return fail(err, red)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_ResumeSandbox{ResumeSandbox: r}}

	case *agentpb.PanelMessage_RevertSandbox:
		req := c.RevertSandbox
		defer func() {
			clearBackupEnc(req.GetSnapshotEncryption())
			for _, dk := range req.GetSnapshotDecryptionKeys() {
				clearBackupEnc(dk)
			}
		}()
		red := redact.New([]string{req.GetSnapshotS3().GetSecretKey()})
		if d.sandboxes == nil {
			return &agentpb.CommandResult{Error: "sandboxes are not available on this node"}
		}
		if err := d.sandboxes.Revert(ctx, req); err != nil {
			return fail(err, red)
		}
		return ok()

	case *agentpb.PanelMessage_ForkSandbox:
		req := c.ForkSandbox
		red := redact.New(collectCreateSandboxSecrets(req.GetTarget()))
		if d.sandboxes == nil {
			return &agentpb.CommandResult{Error: "sandboxes are not available on this node"}
		}
		if err := d.trustRegistry(req.GetTarget().GetRegistryAuth()); err != nil {
			return fail(fmt.Errorf("trust registry: %w", err), red)
		}
		r, err := d.sandboxes.Fork(ctx, req)
		if err != nil {
			return fail(err, red)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_CreateSandbox{CreateSandbox: r}}

	case *agentpb.PanelMessage_SandboxFileOp:
		if d.sandboxes == nil {
			return &agentpb.CommandResult{Error: "sandboxes are not available on this node"}
		}
		if c.SandboxFileOp.GetOp() == "publish-static" {
			return d.publishSandboxStatic(ctx, c.SandboxFileOp)
		}
		r, err := d.sandboxes.FileOp(ctx, c.SandboxFileOp)
		if err != nil {
			return fail(err, nil)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_SandboxFile{SandboxFile: r}}

	case *agentpb.PanelMessage_SandboxExposePort:
		if d.sandboxes == nil {
			return &agentpb.CommandResult{Error: "sandboxes are not available on this node"}
		}
		r, err := d.sandboxes.ExposePort(ctx, c.SandboxExposePort)
		if err != nil {
			return fail(err, nil)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_SandboxExposePort{SandboxExposePort: r}}

	case *agentpb.PanelMessage_SandboxSnapshotOp:
		req := c.SandboxSnapshotOp
		defer clearBackupEnc(req.GetEncryption())
		red := redact.New([]string{req.GetTarget().GetSecretKey()})
		if d.sandboxes == nil {
			return &agentpb.CommandResult{Error: "sandboxes are not available on this node"}
		}
		r, err := d.sandboxes.Snapshot(ctx, req)
		if err != nil {
			return fail(err, red)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_SandboxSnapshot{SandboxSnapshot: r}}

	case *agentpb.PanelMessage_SandboxPoolSync:
		if d.sandboxes == nil {
			return &agentpb.CommandResult{Error: "sandboxes are not available on this node"}
		}
		if err := d.sandboxes.SyncPool(ctx, c.SandboxPoolSync); err != nil {
			return fail(err, nil)
		}
		return ok()

	case *agentpb.PanelMessage_SandboxUsage:
		if d.sandboxes == nil {
			return &agentpb.CommandResult{Error: "sandboxes are not available on this node"}
		}
		r, err := d.sandboxes.Usage(ctx, c.SandboxUsage)
		if err != nil {
			return fail(err, nil)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_SandboxUsage{SandboxUsage: r}}

	case *agentpb.PanelMessage_SyncSandboxAuth:
		if d.sandboxes == nil {
			return &agentpb.CommandResult{Error: "sandboxes are not available on this node"}
		}
		d.sandboxes.SyncAuth(c.SyncSandboxAuth)
		return ok()

	case *agentpb.PanelMessage_SandboxProcessOp:
		if d.sandboxes == nil {
			return &agentpb.CommandResult{Error: "sandboxes are not available on this node"}
		}
		var vals []string
		for _, v := range c.SandboxProcessOp.GetEnv() {
			if v != "" {
				vals = append(vals, v)
			}
		}
		r, err := d.sandboxes.ProcessOp(ctx, c.SandboxProcessOp)
		if err != nil {
			return fail(err, redact.New(vals))
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_SandboxProcess{SandboxProcess: r}}

	case *agentpb.PanelMessage_SandboxCodeOp:
		if d.sandboxes == nil {
			return &agentpb.CommandResult{Error: "sandboxes are not available on this node"}
		}
		var vals []string
		for _, v := range c.SandboxCodeOp.GetEnv() {
			if v != "" {
				vals = append(vals, v)
			}
		}
		r, err := d.sandboxes.CodeOp(ctx, c.SandboxCodeOp)
		if err != nil {
			return fail(err, redact.New(vals))
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_SandboxCode{SandboxCode: r}}

	case *agentpb.PanelMessage_RunEphemeralRunner:
		req := c.RunEphemeralRunner
		red := redact.New([]string{req.GetEncodedJitConfig(), req.GetCacheToken()})
		if d.runnerRt == nil {
			return &agentpb.CommandResult{Error: "ephemeral runners are not available on this node"}
		}
		var opts docker.RunnerRuntimeOpts
		if d.runnerOpt != nil {
			opts = d.runnerOpt()
		}
		r, err := d.runnerRt.RunEphemeralRunner(ctx, req, opts)
		if err != nil {
			return fail(err, red)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_EphemeralRunner{EphemeralRunner: r}}

	case *agentpb.PanelMessage_StopEphemeralRunner:
		if d.runnerRt == nil {
			return &agentpb.CommandResult{Error: "ephemeral runners are not available on this node"}
		}
		d.stopStream(runnerStream(c.StopEphemeralRunner.GetOrgId(), c.StopEphemeralRunner.GetJobId()))
		if err := d.runnerRt.StopEphemeralRunner(ctx, c.StopEphemeralRunner.GetJobId(), c.StopEphemeralRunner.GetOrgId()); err != nil {
			return fail(err, nil)
		}
		return ok()

	case *agentpb.PanelMessage_EdgeIngestConfig:
		ec := c.EdgeIngestConfig
		if ec == nil {
			return ok()
		}
		cfg := edge.RawIngestRuntimeConfig{
			Enabled:              ec.GetRawIngestEnabled(),
			EdgeHLLPrecision:     int(ec.GetHllPrecision()),
			FlushIntervalSeconds: int(ec.GetFlushIntervalSeconds()),
			FlushMaxRows:         int(ec.GetFlushMaxRows()),
			MaxBufferMB:          int(ec.GetMaxBufferMb()),
		}
		d.routeMu.Lock()
		d.edgeIngestCfg = &cfg
		ed := d.edge
		d.routeMu.Unlock()
		if cfgEdge, okCfg := ed.(interface {
			ConfigureEdgeIngest(edge.RawIngestRuntimeConfig)
		}); okCfg {
			cfgEdge.ConfigureEdgeIngest(cfg)
		}
		return ok()

	case *agentpb.PanelMessage_Mesh:
		if d.meshNode != nil {
			r, err := d.meshNode.join(ctx, c.Mesh, meshHostname(d.nodeID))
			if err != nil {
				return fail(err, redact.New([]string{c.Mesh.GetAuthKey()}))
			}
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Mesh{Mesh: r}}
		}
		err := d.mesh.Join(ctx, &mesh.Request{
			LoginServer: c.Mesh.GetLoginServer(), AuthKey: c.Mesh.GetAuthKey(), Tags: c.Mesh.GetTags(),
		})
		if err != nil {
			return fail(err, redact.New([]string{c.Mesh.GetAuthKey()}))
		}
		return ok()
	}
	return &agentpb.CommandResult{Error: "unsupported command"}
}

func collectCreateSandboxSecrets(req *agentpb.CreateSandbox) []string {
	if req == nil {
		return nil
	}
	vals := append([]string(nil), req.GetRedact()...)
	vals = append(vals, authSecrets(req.GetRegistryAuth())...)
	if s3 := req.GetSnapshotS3(); s3 != nil && s3.GetSecretKey() != "" {
		vals = append(vals, s3.GetSecretKey())
	}
	for _, es := range req.GetEgressSecrets() {
		if es.GetSecretValue() != "" {
			vals = append(vals, es.GetSecretValue())
		}
	}
	netMode := req.GetNetworkMode()
	if netMode == "" {
		netMode = string(core.SandboxNetworkIsolated)
	}
	for k, v := range req.GetEnv() {
		if k == "HOME" || k == "TMPDIR" || (netMode == string(core.SandboxNetworkAllowlist) && (k == "NO_PROXY" || k == "no_proxy")) {
			continue
		}
		if !core.PublicLogVariable(k, v) && v != "" {
			vals = append(vals, v)
		}
	}
	for k, v := range req.GetStartup().GetEnv() {
		if !core.PublicLogVariable(k, v) && v != "" {
			vals = append(vals, v)
		}
	}
	return vals
}

const (
	buildLogBatchBytes = 32 << 10
	buildLogWindow     = 30 * time.Millisecond
)

// buildLogBatcher joins build log lines into chunks. Only build logs: their lines have no time
// of their own, while a chunk of container logs carries the one timestamp the panel stores and
// resumes from.
type buildLogBatcher struct {
	emit func([]byte)

	mu     sync.Mutex // held while emitting, so batches and Close keep their order
	buf    []byte
	timer  *time.Timer
	closed bool
}

func (b *buildLogBatcher) Add(line []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || len(line) == 0 {
		return
	}
	if len(b.buf)+len(line) > buildLogBatchBytes {
		b.flushLocked()
	}
	b.buf = append(b.buf, line...)
	if len(b.buf) >= buildLogBatchBytes {
		b.flushLocked()
	} else if b.timer == nil {
		b.timer = time.AfterFunc(buildLogWindow, func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.flushLocked()
		})
	}
}

func (b *buildLogBatcher) flushLocked() {
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	if len(b.buf) > 0 {
		b.emit(bytes.Clone(b.buf))
		b.buf = b.buf[:0]
	}
}

// Close emits what is left; nothing is emitted after it returns.
func (b *buildLogBatcher) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.flushLocked()
	b.closed = true
}

func (d *dispatcher) streamLogs(ctx context.Context, id string, req *agentpb.StreamLogs) *agentpb.CommandResult {
	err := d.rt.Logs(ctx, req, func(l docker.LogLine) {
		d.send(ctx, &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Log{Log: &agentpb.LogChunk{
			StreamId:   id,
			Kind:       agentpb.LogKind_LOG_KIND_CONTAINER,
			InstanceId: l.InstanceID,
			AtUnixNano: l.At.UnixNano(),
			Stderr:     l.Stderr,
			Data:       l.Data,
		}}})
	})
	d.send(ctx, &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Log{Log: &agentpb.LogChunk{
		StreamId: id, Kind: agentpb.LogKind_LOG_KIND_CONTAINER, InstanceId: req.GetInstanceId(),
		AtUnixNano: time.Now().UnixNano(), Eof: true,
	}}})
	if err != nil && ctx.Err() == nil {
		return fail(err, redact.New(req.GetRedact()))
	}
	return ok()
}

func (d *dispatcher) build(ctx context.Context, id string, req *agentpb.Build) *agentpb.CommandResult {
	vals := append([]string(nil), req.GetRedact()...)
	if tok := req.GetGitToken(); tok != "" {
		vals = append(vals, tok, buildwire.BasicAuthUser+":"+tok)
		if u := req.GetGitUser(); u != "" && u != buildwire.BasicAuthUser {
			vals = append(vals, u+":"+tok)
		}
	}
	for k, v := range req.GetBuildSecrets() {
		if !core.PublicLogVariable(k, v) {
			vals = append(vals, v)
		}
	}
	vals = append(vals, authSecrets(req.GetPush())...)
	red := redact.New(vals)
	if d.builder == nil {
		return &agentpb.CommandResult{Error: "builder not available on this node"}
	}
	// StopStream with this request id cancels the build (a cancelled or deleted deployment):
	// the panel no longer waits for it, so BuildKit must not keep working for nothing.
	sctx := ctx // log chunks still go out after a stop
	ctx, cancel := context.WithCancel(ctx)
	d.addStream(id, cancel)
	defer func() {
		cancel()
		d.removeStream(id)
	}()
	// When push.CaPem is supplied, pass Push through to berth-builder so BuildKit pushes
	// directly via ExporterImage (+ remoteRegistryCache) without redundant docker load + PushImage.
	// Legacy panels without CaPem build locally and push through dockerd via certs.d.
	push := req.GetPush()
	if push.GetServer() != "" && d.pusher != nil {
		if err := d.trustRegistry(push); err != nil {
			return fail(fmt.Errorf("trust registry: %w", err), red)
		}
		if push.GetCaPem() == "" {
			local := proto.Clone(req).(*agentpb.Build)
			local.Push = nil
			req = local
		} else {
			push = nil
		}
	} else {
		push = nil
	}
	batch := &buildLogBatcher{emit: func(data []byte) {
		d.send(sctx, &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Log{Log: &agentpb.LogChunk{
			StreamId: id, Kind: agentpb.LogKind_LOG_KIND_BUILD,
			AtUnixNano: time.Now().UnixNano(), Data: data,
		}}})
	}}
	var mu sync.Mutex // the builder may log from several goroutines
	lw := redact.NewLineWriter(red, batch.Add)
	res, err := d.builder.Build(ctx, req, func(chunk []byte) {
		mu.Lock()
		_, _ = lw.Write(chunk)
		mu.Unlock()
	})
	mu.Lock()
	lw.Flush()
	mu.Unlock()
	batch.Close()
	d.send(sctx, &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Log{Log: &agentpb.LogChunk{
		StreamId: id, Kind: agentpb.LogKind_LOG_KIND_BUILD, AtUnixNano: time.Now().UnixNano(), Eof: true,
	}}})
	if err != nil {
		if d.streamStopped(id) {
			return &agentpb.CommandResult{Error: "build cancelled by the panel"}
		}
		return fail(err, red)
	}
	if res == nil {
		return fail(errors.New("builder returned no result"), nil)
	}
	if push != nil {
		image := res.GetImage()
		if image == "" {
			image = req.GetImage()
		}
		if err := d.pusher.PushImage(ctx, image, push); err != nil {
			return fail(err, red)
		}
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Build{Build: res}}
}
