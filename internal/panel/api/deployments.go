package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/previews"
	"github.com/evumi/berth/internal/panel/releasepolicy"
	"github.com/evumi/berth/internal/panel/store"
)

type createDeploymentReq struct {
	Mode          string `json:"mode"`
	EnvironmentID string `json:"environment_id"`
	Ref           string `json:"ref"`
	// OverrideReason releases past the project's release policy (owners; release.go).
	OverrideReason string `json:"override_reason"`
}

func deployableEnv(env *core.Environment) error {
	switch env.Status {
	case core.EnvDeleted, core.EnvArchiving, core.EnvArchived:
		return conflict("environment must be resumed before deploying")
	case core.EnvPending:
		return conflict("environment is waiting for a member to approve it")
	}
	return nil
}

// enqueue stores d as queued, supersedes older queued deployments of the same service and
// environment (one active deployment per pair), records an event, and kicks the orchestrator.
func (s *server) enqueue(r *http.Request, os store.OrgStore, d *core.Deployment) error {
	ctx := r.Context()
	// Every release the API queues passes the release policy here (release.go).
	if err := s.releaseGuard(r, os, d); err != nil {
		return err
	}
	if err := s.checkDeployQuota(ctx, os, d.ServiceID); err != nil {
		return err
	}
	err := s.d.Store.Tx(ctx, func(st store.Store) error {
		return s.queueDeployment(ctx, st.Org(os.OrgID()), d)
	})
	if err != nil {
		return err
	}
	s.kick()
	s.releaseQueued(r, os, d)
	return nil
}

// queueDeployment is enqueue's write inside the caller's transaction; the caller checks the
// deploy quota first and kicks the orchestrator after commit.
func (s *server) queueDeployment(ctx context.Context, tos store.OrgStore, d *core.Deployment) error {
	d.Status, d.CreatedAt = core.DeployQueued, s.now()
	older, err := tos.Deployments(ctx, d.ServiceID, d.EnvironmentID, 20)
	if err != nil {
		return err
	}
	if err := tos.CreateDeployment(ctx, d); err != nil {
		return err
	}
	for _, o := range older {
		if o.Status != core.DeployQueued {
			continue
		}
		err := tos.UpdateDeploymentStatus(ctx, o.ID, core.DeployQueued, core.DeployCancelled, "superseded by "+d.ID, s.now())
		if err != nil && !errors.Is(err, core.ErrConflict) {
			return err
		}
		if err == nil {
			if err := tos.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: o.ID, At: s.now(), Status: core.DeployCancelled, Message: "Cancelled: a newer deployment was queued"}); err != nil {
				return err
			}
		}
	}
	msg := "Deployment queued"
	if d.RollbackOf != "" {
		msg = "Rollback to " + d.RollbackOf + " queued"
	}
	return tos.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: d.ID, At: s.now(), Status: core.DeployQueued, Message: msg})
}

func (s *server) createOneDeployment(r *http.Request, os store.OrgStore, svc *core.Service, req createDeploymentReq) (*core.Deployment, bool, error) {
	ctx := r.Context()
	if role := core.NormalizeRole(s.effectiveRole(r, svc.ProjectID)); role == "" || role == core.RoleViewer {
		return nil, false, forbidden("viewers cannot perform write operations")
	}
	if svc.Paused {
		return nil, false, errServicePaused
	}
	env, err := s.envForService(ctx, os, svc, req.EnvironmentID)
	if err == nil {
		err = deployableEnv(env)
	}
	if err != nil {
		return nil, false, err
	}
	if s.d.Deploys == nil {
		// Without an orchestrator a queued deployment would never move; say so instead.
		return nil, false, unavailable("the deployment orchestrator")
	}
	d := &core.Deployment{ServiceID: svc.ID, EnvironmentID: env.ID, Trigger: "manual", CreatedBy: s.user(r).ID, OverrideReason: req.OverrideReason}
	switch req.Mode {
	case "", "rebuild":
		if svc.IsUploadStatic() {
			return nil, false, invalid("source.repo_url", "This static site has no Git repository configured. Deploy a local directory with 'berth deploy --service <id> --dir ./dist' or connect a repository.")
		}
	case "redeploy":
		if req.Ref != "" {
			return nil, false, invalid("ref", "redeploy uses the live image; omit ref")
		}
		live, err := os.LiveDeployment(ctx, svc.ID, env.ID)
		if err != nil {
			return nil, false, err
		}
		if live.Image == "" && live.StaticBundleSHA256 == "" {
			return nil, false, conflict("the live deployment has no artifact to reuse")
		}
		d.Image, d.CommitSHA, d.CommitMessage = live.Image, live.CommitSHA, live.CommitMessage
		if live.StaticBundleSHA256 != "" {
			d.RollbackOf = live.ID
			d.StaticBundleID = live.StaticBundleID
			d.StaticBundleSHA256 = live.StaticBundleSHA256
			d.StaticBundleSize = live.StaticBundleSize
			d.StaticFileCount = live.StaticFileCount
			d.StaticStorageBackend = live.StaticStorageBackend
			d.StaticStorageKey = live.StaticStorageKey
			d.StaticRulesJSON = live.StaticRulesJSON
		}
	default:
		return nil, false, invalid("mode", "mode must be rebuild or redeploy")
	}

	if req.Mode != "redeploy" && svc.Source.Type == core.SourceWorker && !svc.Source.WorkerApp() {
		doc, err := os.WorkerDocument(ctx, svc.ProjectID)
		if err != nil {
			return nil, false, err
		}
		d.CommitSHA = doc.Revision
	}
	if req.Ref != "" {
		if svc.Source.Type != core.SourceGit && !svc.Source.WorkerApp() || !shaRe.MatchString(req.Ref) {
			return nil, false, invalid("ref", "ref must be a commit SHA (7 to 40 lowercase hex characters) of a git service or Git Worker")
		}
		d.CommitSHA = req.Ref
	}
	// Rule 7: a preview deployment names its commit now (the environment's approved head for
	// the pull request's repository), never "whatever the environment points at" at build time.
	if env.Kind == core.EnvPreview && svc.Source.Type != core.SourceWorker {
		var err error
		if s.d.Previews != nil {
			_, err = s.d.Previews.PinDeployment(ctx, os, env, svc, d)
		} else {
			_, err = previews.PinDeployment(ctx, os, env, svc, d, nil)
		}
		if err != nil {
			return nil, false, githubErr(err)
		}
	}
	// Enforce release policy before creating any generated domain side effect.
	if err := s.releaseGuard(r, os, d); err != nil {
		return nil, false, err
	}
	created, err := s.ensureGeneratedDomain(ctx, os, svc, env)
	if err != nil {
		return nil, false, err
	}
	if err := s.enqueue(r, os, d); err != nil {
		return nil, false, err
	}
	return d, created, nil
}

func (s *server) createDeployment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req createDeploymentReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	d, created, err := s.createOneDeployment(r, os, svc, req)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if created {
		s.routesChanged(ctx)
	}
	s.audit(r, os, "deployment.create", "deployment:"+d.ID, map[string]any{"service_id": svc.ID, "environment_id": d.EnvironmentID})
	s.emitOrgEvent(os.OrgID(), orgEvent{Kind: "deployment", ProjectID: svc.ProjectID, ServiceID: svc.ID})
	writeJSON(w, http.StatusCreated, d)
}

func (s *server) rollbackDeployment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	target, err := os.Deployment(ctx, chi.URLParam(r, "deployment"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if target.Image == "" && target.StaticBundleSHA256 == "" {
		s.writeError(w, r, invalid("", "this deployment has no image or static bundle to roll back to"))
		return
	}
	env, err := os.Environment(ctx, target.EnvironmentID)
	if err == nil {
		err = deployableEnv(env)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Deploys == nil {
		s.writeError(w, r, unavailable("the deployment orchestrator"))
		return
	}
	var req struct {
		OverrideReason string `json:"override_reason"`
	}
	if err := decodeOptional(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	d := &core.Deployment{ServiceID: target.ServiceID, EnvironmentID: target.EnvironmentID, Trigger: "rollback",
		Image: target.Image, CommitSHA: target.CommitSHA, CommitMessage: target.CommitMessage, RollbackOf: target.ID,
		StaticBundleID: target.StaticBundleID, StaticBundleSHA256: target.StaticBundleSHA256,
		StaticBundleSize: target.StaticBundleSize, StaticFileCount: target.StaticFileCount,
		StaticStorageBackend: target.StaticStorageBackend, StaticStorageKey: target.StaticStorageKey,
		StaticRulesJSON: target.StaticRulesJSON,
		CreatedBy:       s.user(r).ID, OverrideReason: req.OverrideReason}
	if err := s.enqueue(r, os, d); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "deployment.rollback", "deployment:"+d.ID, map[string]any{"rollback_of": target.ID})
	s.emitOrgEvent(os.OrgID(), orgEvent{Kind: "deployment", ProjectID: target.ProjectID, ServiceID: target.ServiceID})
	writeJSON(w, http.StatusCreated, d)
}

// cancelDeployment is a CAS from any pre-switching active state to cancelled.
func (s *server) cancelDeployment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	id := chi.URLParam(r, "deployment")
	cur, err := os.Deployment(ctx, id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	svc, err := os.Service(ctx, cur.ServiceID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := os.Environment(ctx, cur.EnvironmentID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	effRole := s.effectiveRole(r, svc.ProjectID)
	if env.Kind == core.EnvProduction && releasepolicy.Applies(svc) {
		p, err := releasepolicy.Effective(ctx, os, svc.ProjectID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if !releasepolicy.CanDeploy(p, effRole) && !core.CanWriteEnv(effRole, env.Kind) {
			s.writeError(w, r, forbidden(releasepolicy.DeployDenyMessage(p)))
			return
		}
	} else if err := s.checkEnvWrite(r, env); err != nil {
		s.writeError(w, r, err)
		return
	}
	done := false
	for _, from := range []core.DeployStatus{core.DeployQueued, core.DeployDispatching, core.DeployWaitingRunner, core.DeployArtifactReady, core.DeployBuilding, core.DeployStaging, core.DeployStarting} {
		err := os.UpdateDeploymentStatus(ctx, id, from, core.DeployCancelled, "cancelled by user", s.now())
		if err == nil {
			done = true
			break
		}
		if !errors.Is(err, core.ErrConflict) {
			s.writeError(w, r, err)
			return
		}
	}
	if !done {
		s.writeError(w, r, conflict("the deployment can no longer be cancelled"))
		return
	}
	if err := os.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: id, At: s.now(), Status: core.DeployCancelled, Message: "Cancelled by " + s.user(r).Email}); err != nil {
		s.log.WarnContext(ctx, "deploy event", "err", err)
	}
	s.kick()
	s.audit(r, os, "deployment.cancel", "deployment:"+id, nil)
	d, err := os.Deployment(ctx, id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *server) listDeployments(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	envID := r.URL.Query().Get("environment")
	if envID != "" {
		if _, err := s.envForService(ctx, os, svc, envID); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	limit, err := queryInt(r, "limit", 20, 1, 100)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	f := store.DeploymentFilter{EnvironmentID: envID, Limit: limit}
	if v := r.URL.Query().Get("status"); v != "" {
		for st := range strings.SplitSeq(v, ",") {
			ds := core.DeployStatus(strings.TrimSpace(st))
			if !knownDeployStatus(ds) {
				s.writeError(w, r, invalid("status", "status must be a comma-separated list of deployment statuses"))
				return
			}
			f.Statuses = append(f.Statuses, ds)
		}
	}
	if v := r.URL.Query().Get("before"); v != "" {
		c, err := parseDeploymentCursor(v)
		if err != nil {
			s.writeError(w, r, invalid("before", "before must be the next cursor of the previous page"))
			return
		}
		f.Before = c
	}
	ds, err := os.DeploymentPage(ctx, svc.ID, f)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := items(ds)
	if len(ds) == limit {
		out.Next = deploymentCursor(ds[len(ds)-1])
	}
	writeJSON(w, http.StatusOK, out)
}

func knownDeployStatus(s core.DeployStatus) bool {
	switch s {
	case core.DeployQueued, core.DeployDispatching, core.DeployWaitingRunner, core.DeployArtifactReady, core.DeployBuilding, core.DeployStarting, core.DeployHealthy, core.DeploySwitching,
		core.DeployLive, core.DeployFailed, core.DeployRolledBack, core.DeploySuperseded, core.DeployCancelled:
		return true
	}
	return false
}

// Deployment cursors are opaque like audit cursors: "d1." + base64url("<unix nanos>.<id>").
const deploymentCursorPrefix = "d1."

func deploymentCursor(d core.Deployment) string {
	return deploymentCursorPrefix + base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(d.CreatedAt.UnixNano(), 10)+"."+d.ID))
}

func parseDeploymentCursor(v string) (store.DeploymentCursor, error) {
	enc, ok := strings.CutPrefix(v, deploymentCursorPrefix)
	if !ok {
		return store.DeploymentCursor{}, errors.New("malformed cursor")
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return store.DeploymentCursor{}, err
	}
	ns, id, ok := strings.Cut(string(raw), ".")
	n, err := strconv.ParseInt(ns, 10, 64)
	if !ok || err != nil || n <= 0 || !ids.Valid(ids.Deployment, id) {
		return store.DeploymentCursor{}, errors.New("malformed cursor")
	}
	return store.DeploymentCursor{At: time.Unix(0, n).UTC(), ID: id}, nil
}

func (s *server) getDeployment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	d, err := os.Deployment(ctx, chi.URLParam(r, "deployment"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ev, err := os.DeployEvents(ctx, d.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ins, err := os.Instances(ctx, d.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if ev == nil {
		ev = []core.DeployEvent{}
	}
	if ins == nil {
		ins = []core.Instance{}
	}
	var build *core.RemoteBuild
	build, err = os.RemoteBuildForDeployment(ctx, d.ID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deployment": d, "events": ev, "instances": ins, "build": build})
}

func (s *server) buildLog(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	id := chi.URLParam(r, "deployment")
	d, err := os.Deployment(ctx, id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	log, err := os.BuildLog(ctx, id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if d.Status.Terminal() && !d.LogsPruned {
		sum := sha256.Sum256(log)
		etag := `"` + hex.EncodeToString(sum[:16]) + `"`
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
		if etagMatches(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(log)
}

// streamDeployment relays orchestrator updates as SSE until the deployment is terminal or the
// client leaves. It subscribes before reading the stored status and build log so no transition
// is missed; a chunk published while the stored log is read can therefore appear twice.
//
// Order on connect: `status` {status, error?}; for a non-terminal deployment with a stored build
// log, one `build_log` {chunk} holding the log so far; then live `status`, `event` and
// `build_log` events. A reconnecting client should discard its build log text when the stream
// opens, since the replay starts from the beginning.
func (s *server) streamDeployment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	id := chi.URLParam(r, "deployment")
	d, err := os.Deployment(ctx, id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Deploys == nil && !d.Status.Terminal() {
		s.writeError(w, r, unavailable("deployment stream"))
		return
	}
	var updates <-chan core.DeployUpdate
	unsubscribe := func() {}
	if s.d.Deploys != nil {
		updates, unsubscribe = s.d.Deploys.Subscribe(os.OrgID(), id)
	}
	defer unsubscribe()
	if d, err = os.Deployment(ctx, id); err != nil {
		s.writeError(w, r, err)
		return
	}
	var replay []byte
	if !d.Status.Terminal() || d.StaticBundleID != "" {
		if replay, err = os.BuildLog(ctx, id); err != nil && !errors.Is(err, core.ErrNotFound) {
			s.writeError(w, r, err)
			return
		}
	}
	es, err := startSSE(w)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if es.send("status", statusEvent(d.Status, d.Error)) != nil {
		return
	}
	if len(replay) > 0 && es.send("build_log", map[string]string{"chunk": string(replay)}) != nil || d.Status.Terminal() {
		return
	}
	s.pump(ctx, es, updates, func(u core.DeployUpdate) (bool, error) {
		switch {
		case u.Status != "":
			msg := ""
			if u.Status.Terminal() {
				// The failure reason is on the row; it is human readable and secret-free.
				if cur, err := os.Deployment(ctx, id); err == nil {
					msg = cur.Error
				}
			}
			return u.Status.Terminal(), es.send("status", statusEvent(u.Status, msg))
		case u.Event != nil:
			return false, es.send("event", u.Event)
		case u.BuildLog != nil:
			return false, es.send("build_log", map[string]string{"chunk": string(u.BuildLog)})
		}
		return false, nil
	})
}

type statusData struct {
	Status core.DeployStatus `json:"status"`
	Error  string            `json:"error,omitempty"`
}

func statusEvent(st core.DeployStatus, errMsg string) statusData {
	return statusData{Status: st, Error: errMsg}
}

// pump forwards channel values to fn with a heartbeat until ctx ends, the channel closes, fn
// returns done, or a write fails.
func pump[T any](ctx context.Context, es *eventStream, hb time.Duration, ch <-chan T, fn func(T) (bool, error)) {
	t := time.NewTicker(hb)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if es.comment("ping") != nil {
				return
			}
		case v, ok := <-ch:
			if !ok {
				return
			}
			done, err := fn(v)
			if err != nil || done {
				return
			}
		}
	}
}

func (s *server) pump(ctx context.Context, es *eventStream, ch <-chan core.DeployUpdate, fn func(core.DeployUpdate) (bool, error)) {
	pump(ctx, es, s.heartbeat, ch, fn)
}
