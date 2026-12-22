package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploymentvars"
	"github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

// StaticStore abstracts static bundle storage (satisfied by *staticstore.Manager).
type StaticStore interface {
	PutFileForService(ctx context.Context, orgID, projectID, bundleID, localPath, expectedSHA256 string, svcStatic *core.StaticConfig, by string) (*core.StaticBundleLocation, error)
	Open(ctx context.Context, bundle *core.StaticBundle) (io.ReadCloser, error)
	Delete(ctx context.Context, bundle *core.StaticBundle) error
	DirectUploadTargetForService(ctx context.Context, orgID, bundleID string, svcStatic *core.StaticConfig) (*agentpb.S3Target, *core.StaticBundleLocation, bool, error)
	DirectFetchTarget(ctx context.Context, bundle *core.StaticBundle) (*agentpb.S3Target, string, bool, error)
	RetainCount(ctx context.Context, orgID string) int
}

// StaticUploadOffer is a one-time upload handle offered to a builder node.
type StaticUploadOffer struct {
	ID, Token string
	Result    func() (path string, size int64, sha256 string, ok bool)
	Release   func()
}

// StaticFetchOffer is a one-time fetch handle offered to an ingress node.
type StaticFetchOffer struct {
	ID, Token string
	Release   func()
}

// StaticTransfer abstracts agentsrv static bundle transfer offers.
type StaticTransfer interface {
	OfferStaticUpload(ctx context.Context, nodeID string) (*StaticUploadOffer, error)
	OfferStaticFetch(ctx context.Context, nodeID string, open func() (io.ReadCloser, error)) (*StaticFetchOffer, error)
}

// StaticIngress lists online ingress nodes (satisfied by *scheduler.Scheduler).
type StaticIngress interface {
	IngressNodes(ctx context.Context) ([]core.Node, error)
}

// StaticQuota enforces per-org static bundle storage quota (satisfied by *quota.Checker).
type StaticQuota interface {
	CheckStaticStorage(ctx context.Context, os store.OrgStore, addBytes int64) error
}

// StaticCaps reports node static site capabilities (satisfied by *agentsrv.Registry).
type StaticCaps interface {
	SupportsStaticEdge(nodeID string) bool
	SupportsStaticBuild(nodeID string) bool
}

// canRunStaticWithoutWorker reports whether dep belongs to a static site that can execute on an
// ingress-only cluster (no worker nodes online). Pre-uploaded bundles and rollbacks require only
// an online static_edge ingress node; Git builds additionally require any build-capable node.
func (o *Orchestrator) canRunStaticWithoutWorker(ctx context.Context, dep *core.Deployment) bool {
	svc, err := o.store.Org(dep.OrgID).Service(ctx, dep.ServiceID)
	if err != nil || svc.Kind != core.ServiceKindStatic {
		return false
	}
	if o.staticIngress == nil {
		return false
	}
	nodes, err := o.staticIngress.IngressNodes(ctx)
	if err != nil {
		return false
	}
	hasEdge := false
	for _, n := range nodes {
		if n.Status == core.NodeOnline && o.supportsStaticEdge(n.ID) {
			hasEdge = true
			break
		}
	}
	if !hasEdge {
		return false
	}
	if dep.StaticBundleID != "" || dep.RollbackOf != "" {
		return true
	}
	_, err = o.placer.BuildNode(ctx, scheduler.BuildOpts{NeedWorker: false, AllowCordoned: true})
	return !errors.Is(err, scheduler.ErrNoNode)
}

func (o *Orchestrator) supportsStaticEdge(nodeID string) bool {
	if o.staticCaps != nil {
		return o.staticCaps.SupportsStaticEdge(nodeID)
	}
	if c, ok := o.agents.(interface{ SupportsStaticEdge(string) bool }); ok {
		return c.SupportsStaticEdge(nodeID)
	}
	return true
}

func (o *Orchestrator) supportsStaticBuild(nodeID string) bool {
	if o.staticCaps != nil {
		return o.staticCaps.SupportsStaticBuild(nodeID)
	}
	if c, ok := o.agents.(interface{ SupportsStaticBuild(string) bool }); ok {
		return c.SupportsStaticBuild(nodeID)
	}
	return true
}

// executeStatic runs the zero-container static site deployment pipeline:
// queued -> building (unless direct upload or rollback) -> staging -> switching -> live.
func (r *run) executeStatic(ctx context.Context) error {
	if r.o.staticStore == nil {
		return errors.New("static site storage is not configured on this panel")
	}

	var (
		bundle    *core.StaticBundle
		rulesJSON string
		err       error
	)

	switch {
	case r.dep.RollbackOf != "":
		bundle, rulesJSON, err = r.prepareStaticRollback(ctx)
		if err != nil {
			return err
		}
	case r.dep.StaticBundleID != "" && r.dep.StaticBundleSHA256 != "":
		// Direct CLI/API upload already validated, packed, stored, and recorded the bundle.
		bundle, err = r.os.StaticBundle(ctx, r.dep.StaticBundleID)
		if err != nil {
			return fmt.Errorf("load uploaded static bundle: %w", err)
		}
		rulesJSON = r.dep.StaticRulesJSON
	default:
		bundle, rulesJSON, err = r.buildStatic(ctx)
		if err != nil {
			return err
		}
	}

	if err := r.checkEnv(ctx); err != nil {
		return err
	}

	// Stage the .site bundle in parallel to all online ingress nodes with Hello.static_edge.
	fileCount := fmt.Sprintf("%d files", bundle.FileCount)
	if bundle.FileCount == 1 {
		fileCount = "1 file"
	}
	if err := r.to(ctx, core.DeployStaging, fmt.Sprintf("Staging static bundle (%s, %s) to ingress nodes.", fileCount, humanBytes(bundle.SizeBytes))); err != nil {
		return err
	}
	if err := r.stageStaticBundleToAll(ctx, bundle); err != nil {
		return err
	}

	// Commit atomically: switching -> live + RefreshRoutes (zero containers started!).
	r.noCancel.Store(true)
	if err := r.to(ctx, core.DeploySwitching, "Switching ingress edge routes to new static bundle."); err != nil {
		return err
	}

	prev, prevErr := r.os.LiveDeployment(ctx, r.svc.ID, r.env.ID)
	if prevErr != nil && !errors.Is(prevErr, core.ErrNotFound) {
		return fmt.Errorf("load current live deployment: %w", prevErr)
	}
	if prev != nil && prev.ID == r.dep.ID {
		prev = nil
	}

	now := r.now()
	if err := r.o.store.Tx(ctx, func(tx store.Store) error {
		tos := tx.Org(r.dep.OrgID)
		if prev != nil {
			if err := tos.UpdateDeploymentStatus(ctx, prev.ID, core.DeployLive, core.DeploySuperseded, "", now); err != nil && !errors.Is(err, core.ErrConflict) {
				return err
			}
		}
		return tos.UpdateDeploymentStatus(ctx, r.dep.ID, core.DeploySwitching, core.DeployLive, "", now)
	}); err != nil {
		return fmt.Errorf("mark static deployment live: %w", err)
	}

	if err := r.o.refresh(ctx); err != nil && !errors.Is(err, routing.ErrUnconfirmed) {
		// Revert live pointer if routes could not be pushed at all.
		rctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = r.o.store.Tx(rctx, func(tx store.Store) error {
			tos := tx.Org(r.dep.OrgID)
			_ = tos.UpdateDeploymentStatus(rctx, r.dep.ID, core.DeployLive, core.DeploySwitching, "", r.now())
			if prev != nil {
				_ = tos.UpdateDeploymentStatus(rctx, prev.ID, core.DeploySuperseded, core.DeployLive, "", r.now())
			}
			return nil
		})
		_ = r.o.refresh(rctx)
		cancel()
		return fmt.Errorf("push static routes: %w", err)
	}

	r.status = core.DeployLive
	msg := fmt.Sprintf("Static site live (%s, %s, backend %s).", fileCount, humanBytes(bundle.SizeBytes), bundle.Backend)
	r.logStatus(ctx, core.DeployLive, msg)
	r.event(ctx, core.DeployLive, msg)
	r.o.hub.publish(r.dep.OrgID, r.dep.ID, core.DeployUpdate{Status: core.DeployLive})
	r.finished(core.DeployLive, msg)
	r.cancelHeldOlder(ctx)

	// Retain last N bundles per (service, env) and prune older ones in storage + ingress nodes.
	r.o.pruneRetainedStaticBundles(context.WithoutCancel(ctx), r.os, r.svc.ID, r.env.ID, bundle.DeploymentID)
	_ = rulesJSON
	return nil
}

func (r *run) prepareStaticRollback(ctx context.Context) (*core.StaticBundle, string, error) {
	target, err := r.os.Deployment(ctx, r.dep.RollbackOf)
	if err != nil {
		return nil, "", fmt.Errorf("rollback target deployment not found: %w", err)
	}
	bundleID := target.StaticBundleID
	if bundleID == "" {
		bundleID = target.ID
	}
	bundle, err := r.os.StaticBundle(ctx, bundleID)
	if err != nil {
		return nil, "", fmt.Errorf("rollback target static bundle is no longer retained: %w", err)
	}
	if err := r.os.SetDeploymentStaticBundle(ctx, r.dep.ID, bundle.DeploymentID, bundle.SHA256, bundle.SizeBytes, bundle.FileCount, bundle.Backend, bundle.StorageKey, target.StaticRulesJSON); err != nil {
		return nil, "", fmt.Errorf("record rollback static bundle: %w", err)
	}
	r.dep.StaticBundleID = bundle.DeploymentID
	r.dep.StaticBundleSHA256 = bundle.SHA256
	r.dep.StaticBundleSize = bundle.SizeBytes
	r.dep.StaticFileCount = bundle.FileCount
	r.dep.StaticStorageBackend = bundle.Backend
	r.dep.StaticStorageKey = bundle.StorageKey
	r.dep.StaticRulesJSON = target.StaticRulesJSON
	return bundle, target.StaticRulesJSON, nil
}

func (r *run) buildStatic(ctx context.Context) (*core.StaticBundle, string, error) {
	if r.o.staticQuota != nil {
		if err := r.o.staticQuota.CheckStaticStorage(ctx, r.os, 0); err != nil {
			return nil, "", err
		}
	}
	node, done, err := r.o.builds.pick(ctx, r.o.placer, scheduler.BuildOpts{NeedWorker: false, Preview: r.env.Kind == core.EnvPreview})
	if err != nil {
		return nil, "", fmt.Errorf("no node is available to build on: %w", err)
	}
	defer done()
	if !r.o.supportsStaticBuild(node.ID) {
		return nil, "", fmt.Errorf("static site build refused on node %s: upgrade its agent to support static builds", nodeName(node))
	}
	if r.env.Kind == core.EnvPreview {
		capable, ok := r.o.placer.(interface{ PreviewBuildIsolation(string) bool })
		if !ok || !capable.PreviewBuildIsolation(node.ID) {
			return nil, "", fmt.Errorf("preview build refused on node %s: upgrade its agent to support preview build cache isolation", nodeName(node))
		}
	}
	if err := r.to(ctx, core.DeployBuilding, fmt.Sprintf("Building static site on node %s.", nodeName(node))); err != nil {
		return nil, "", err
	}

	repoURL, token, gitUser := r.svc.Source.RepoURL, "", ""
	minted := false
	if bc, ok := r.o.git.(GitBuildCredentials); ok {
		var release func()
		repoURL, gitUser, token, release, minted, err = bc.GitBuildCredentials(ctx, r.svc, r.dep.ID)
		if release != nil {
			defer release()
		}
	}
	if !minted && err == nil {
		if cs, ok := r.o.git.(GitCloneSource); ok {
			repoURL, token, err = cs.GitClone(ctx, r.svc)
		} else {
			token, err = r.o.git.GitToken(ctx, r.svc)
		}
	}
	if err != nil {
		return nil, "", fmt.Errorf("could not get access to the repository: %w", err)
	}

	buildSecrets, bred, err := r.o.secrets.ResolveBuild(ctx, r.os, r.env.ID, r.svc.ID)
	if err != nil {
		return nil, "", fmt.Errorf("could not load build variables: %w", err)
	}
	r.red = r.red.Add(append(bred, token)...)

	ref := r.dep.CommitSHA
	if ref == "" && r.env.Kind == core.EnvPreview && r.previewOfThisRepo(ctx) {
		if live, err := r.os.LiveDeployment(ctx, r.svc.ID, r.env.ID); err == nil && live.CommitSHA != "" {
			ref = live.CommitSHA
		} else {
			return nil, "", errors.New("this preview deployment names no commit to build; deploy the preview again from the pull request")
		}
	}
	if ref == "" {
		ref = r.svc.Source.Branch
	}

	buildEnv, err := deploymentvars.Resolve(ctx, r.os, r.dep, r.svc, r.env)
	if err != nil {
		return nil, "", fmt.Errorf("load build metadata: %w", err)
	}
	for key := range buildSecrets {
		if core.DeploymentVariable(key) {
			delete(buildSecrets, key)
		}
	}

	sc := r.svc.Static
	if sc == nil {
		sc = core.DefaultStaticConfig()
	}
	scJSON, _ := json.Marshal(sc)

	uploadTarget := &agentpb.StaticBundleTarget{StaticConfigJson: scJSON}
	var (
		directS3  bool
		directLoc *core.StaticBundleLocation
		upOffer   *StaticUploadOffer
	)
	if s3t, loc, ok, err := r.o.staticStore.DirectUploadTargetForService(ctx, r.dep.OrgID, r.dep.ID, sc); err != nil {
		return nil, "", fmt.Errorf("prepare external S3 static upload: %w", err)
	} else if ok {
		directS3 = true
		directLoc = loc
		uploadTarget.S3 = s3t
		uploadTarget.ObjectKey = loc.StorageKey
		r.red = r.red.Add(s3t.GetSecretKey())
	} else {
		if r.o.staticTransfer == nil {
			return nil, "", errors.New("static bundle upload transfer is not configured on this panel")
		}
		upOffer, err = r.o.staticTransfer.OfferStaticUpload(ctx, node.ID)
		if err != nil {
			return nil, "", fmt.Errorf("offer static bundle upload: %w", err)
		}
		defer upOffer.Release()
		uploadTarget.TransferId = upOffer.ID
		uploadTarget.Token = upOffer.Token
		r.red = r.red.Add(upOffer.Token)
	}

	reqID := newID("req_")
	logs, unsub := r.o.agents.Subscribe(reqID)
	defer unsub()
	stop := make(chan struct{})
	fwdDone := make(chan struct{})
	go r.forwardBuildLogs(logs, stop, fwdDone)

	bctx, cancel := context.WithTimeout(ctx, r.o.cfg.BuildTimeout)
	defer cancel()
	buildReq := &agentpb.Build{
		OrgId:              r.dep.OrgID,
		ProjectId:          r.svc.ProjectID,
		ServiceId:          r.svc.ID,
		DeploymentId:       r.dep.ID,
		RepoUrl:            repoURL,
		Ref:                ref,
		GitToken:           token,
		GitUser:            gitUser,
		Subdir:             r.svc.Source.Subdir,
		DockerfilePath:     r.svc.Source.DockerfilePath,
		BuildSecrets:       buildSecrets,
		BuildEnv:           buildEnv,
		Redact:             r.red.Values(),
		Preview:            r.env.Kind == core.EnvPreview,
		EnvironmentId:      r.env.ID,
		StaticSite:         true,
		StaticOutputDir:    sc.OutputDir,
		StaticBuildCommand: sc.BuildCommand,
		StaticUpload:       uploadTarget,
	}
	if h, ok := r.o.git.(GitCloneHints); ok {
		buildReq.FetchRef, buildReq.AllowPrivateHost = h.GitCloneHints(ctx, r.svc, r.env)
	}

	res, err := r.o.call(bctx, node.ID, &agentpb.PanelMessage{RequestId: reqID, Cmd: &agentpb.PanelMessage_Build{Build: buildReq}})
	select {
	case <-fwdDone:
	case <-time.After(2 * time.Second):
	}
	close(stop)
	<-fwdDone
	if err != nil {
		if bctx.Err() != nil {
			r.o.stopBuild(node.ID, reqID)
		}
		if bctx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
			return nil, "", fmt.Errorf("the build did not finish within %s", r.o.cfg.BuildTimeout)
		}
		return nil, "", fmt.Errorf("static build failed: %w", err)
	}

	br := res.GetBuild()
	if br.GetStaticBundleSha256() == "" {
		return nil, "", errors.New("builder did not return a static bundle digest; upgrade the node agent")
	}
	if br.GetCommitSha() != "" {
		_ = r.os.SetDeploymentImage(ctx, r.dep.ID, "", br.GetCommitSha(), br.GetCommitMessage())
	}

	cleanupDirectS3 := func() {
		if directS3 && directLoc != nil && directLoc.StorageKey != "" {
			_ = r.o.staticStore.Delete(context.WithoutCancel(ctx), &core.StaticBundle{
				DeploymentID:      r.dep.ID,
				OrgID:             r.dep.OrgID,
				Backend:           directLoc.Backend,
				StorageKey:        directLoc.StorageKey,
				StorageMetaCipher: directLoc.MetaCipher,
				StorageMetaNonce:  directLoc.MetaNonce,
			})
		}
	}

	if r.o.staticQuota != nil {
		if err := r.o.staticQuota.CheckStaticStorage(ctx, r.os, br.GetStaticBundleSize()); err != nil {
			cleanupDirectS3()
			return nil, "", err
		}
	}

	var loc *core.StaticBundleLocation
	if directS3 {
		loc = &core.StaticBundleLocation{
			Backend:    directLoc.Backend,
			StorageKey: directLoc.StorageKey,
			MetaCipher: directLoc.MetaCipher,
			MetaNonce:  directLoc.MetaNonce,
			SizeBytes:  br.GetStaticBundleSize(),
			SHA256:     br.GetStaticBundleSha256(),
		}
	} else {
		tmpPath, _, upSHA, ok := upOffer.Result()
		if !ok || tmpPath == "" {
			return nil, "", errors.New("builder finished without completing static bundle upload")
		}
		if upSHA != "" && !strings.EqualFold(upSHA, br.GetStaticBundleSha256()) {
			return nil, "", errors.New("uploaded static bundle digest does not match build result")
		}
		loc, err = r.o.staticStore.PutFileForService(
			ctx, r.dep.OrgID, r.svc.ProjectID, r.dep.ID, tmpPath, br.GetStaticBundleSha256(), r.svc.Static, r.dep.CreatedBy,
		)
		if err != nil {
			return nil, "", fmt.Errorf("persist static bundle: %w", err)
		}
	}

	bundle := &core.StaticBundle{
		DeploymentID:      r.dep.ID,
		OrgID:             r.dep.OrgID,
		ServiceID:         r.svc.ID,
		EnvironmentID:     r.env.ID,
		SHA256:            loc.SHA256,
		SizeBytes:         loc.SizeBytes,
		FileCount:         int(br.GetStaticFileCount()),
		Backend:           loc.Backend,
		StorageKey:        loc.StorageKey,
		StorageMetaCipher: loc.MetaCipher,
		StorageMetaNonce:  loc.MetaNonce,
		CreatedAt:         r.now(),
	}
	rulesJSON := string(br.GetStaticRulesJson())
	if err := r.recordStaticBuild(ctx, bundle, rulesJSON); err != nil {
		_ = r.o.staticStore.Delete(context.WithoutCancel(ctx), bundle)
		return nil, "", err
	}
	return bundle, rulesJSON, nil
}

// A concurrent upload or build may have used the remaining storage while
// the object was in transit. Serialize the final check with direct uploads.
func (r *run) recordStaticBuild(ctx context.Context, bundle *core.StaticBundle, rulesJSON string) error {
	unlock := quota.Lock(bundle.OrgID)
	defer unlock()
	return r.o.store.Tx(ctx, func(tx store.Store) error {
		os := tx.Org(bundle.OrgID)
		if r.o.staticQuota != nil {
			if err := r.o.staticQuota.CheckStaticStorage(ctx, os, bundle.SizeBytes); err != nil {
				return err
			}
		}
		if err := os.PutStaticBundle(ctx, bundle); err != nil {
			return fmt.Errorf("save static bundle metadata: %w", err)
		}
		if err := os.SetDeploymentStaticBundle(ctx, bundle.DeploymentID, bundle.DeploymentID, bundle.SHA256, bundle.SizeBytes, bundle.FileCount, bundle.Backend, bundle.StorageKey, rulesJSON); err != nil {
			return fmt.Errorf("record deployment static bundle: %w", err)
		}
		return nil
	})
}

func (r *run) stageStaticBundleToAll(ctx context.Context, bundle *core.StaticBundle) error {
	if r.o.staticIngress == nil {
		return errors.New("static ingress lister is not configured on this panel")
	}
	allIngress, err := r.o.staticIngress.IngressNodes(ctx)
	if err != nil {
		return fmt.Errorf("list ingress nodes: %w", err)
	}
	var targets []core.Node
	for _, n := range allIngress {
		if n.Status == core.NodeOnline && r.o.supportsStaticEdge(n.ID) {
			targets = append(targets, n)
		}
	}
	if len(targets) == 0 {
		return errors.New("no online ingress node supports static site serving (Hello.static_edge)")
	}

	s3Target, s3Key, hasDirectS3, _ := r.o.staticStore.DirectFetchTarget(ctx, bundle)
	if hasDirectS3 && s3Target != nil {
		r.red = r.red.Add(s3Target.GetSecretKey())
	}

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []string
	)
	for _, n := range targets {
		wg.Add(1)
		go func(node core.Node) {
			defer wg.Done()
			start := time.Now()
			err := r.o.stageStaticBundleOnNode(ctx, node.ID, bundle, s3Target, s3Key)
			elapsed := time.Since(start).Round(time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", nodeName(node), err))
				return
			}
			msg := fmt.Sprintf("Staged on ingress %s in %s.", node.ID, elapsed)
			r.logf(ctx, "%s %s", r.now().UTC().Format(time.RFC3339), msg)
			r.event(ctx, core.DeployStaging, msg)
		}(n)
	}
	wg.Wait()
	if len(errs) > 0 {
		return fmt.Errorf("stage static bundle failed on ingress node(s): %s", strings.Join(errs, "; "))
	}
	return nil
}

func (o *Orchestrator) stageStaticBundleOnNode(ctx context.Context, nodeID string, bundle *core.StaticBundle, s3Target *agentpb.S3Target, s3Key string) error {
	cmd := &agentpb.StageStaticBundle{
		BundleId:  bundle.DeploymentID,
		Sha256:    bundle.SHA256,
		SizeBytes: bundle.SizeBytes,
	}
	if s3Target != nil && s3Key != "" {
		cmd.S3 = s3Target
		cmd.ObjectKey = s3Key
	}
	if o.staticTransfer != nil {
		offer, err := o.staticTransfer.OfferStaticFetch(ctx, nodeID, func() (io.ReadCloser, error) {
			return o.staticStore.Open(ctx, bundle)
		})
		if err != nil {
			if cmd.S3 == nil {
				return fmt.Errorf("offer static fetch: %w", err)
			}
		} else {
			defer offer.Release()
			cmd.TransferId = offer.ID
			cmd.Token = offer.Token
		}
	}
	sctx, cancel := context.WithTimeout(ctx, o.cfg.PullTimeout)
	defer cancel()
	res, err := o.call(sctx, nodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_StageStaticBundle{StageStaticBundle: cmd},
	})
	if err != nil {
		return err
	}
	sr := res.GetStageStaticBundle()
	if sr != nil && sr.GetSha256() != "" && !strings.EqualFold(sr.GetSha256(), bundle.SHA256) {
		return fmt.Errorf("ingress verified wrong sha256 (%s != %s)", sr.GetSha256(), bundle.SHA256)
	}
	return nil
}

// pruneRetainedStaticBundles keeps the newest RetainCount bundles per (service, env) plus the
// live bundle, deleting older bundles from storage, DB, and online ingress nodes.
func (o *Orchestrator) pruneRetainedStaticBundles(ctx context.Context, os store.OrgStore, serviceID, envID, liveBundleID string) {
	if o.staticStore == nil {
		return
	}
	retain := o.staticStore.RetainCount(ctx, os.OrgID())
	if retain < 1 {
		retain = core.DefaultStaticRetainCount
	}
	bundles, err := os.StaticBundles(ctx, serviceID, envID)
	if err != nil || len(bundles) <= retain {
		return
	}
	var prunedIDs []string
	kept := 0
	for i := range bundles {
		b := &bundles[i]
		if b.DeploymentID == liveBundleID {
			kept++
			continue
		}
		if kept < retain {
			kept++
			continue
		}
		if err := o.staticStore.Delete(ctx, b); err != nil {
			o.log.Warn("prune static bundle from storage", "bundle", b.DeploymentID, "err", err)
			continue
		}
		if err := os.DeleteStaticBundle(ctx, b.DeploymentID); err != nil && !errors.Is(err, core.ErrNotFound) {
			o.log.Warn("delete pruned static bundle row", "bundle", b.DeploymentID, "err", err)
		}
		prunedIDs = append(prunedIDs, b.DeploymentID)
	}
	if len(prunedIDs) > 0 {
		o.pruneStaticBundlesOnIngress(ctx, prunedIDs)
	}
}

// cleanupStaticBundles removes all .site bundles for (service, env) on service delete or preview close.
// Routes are refreshed before pruning ingress caches so nodes drop the static host before files vanish.
// Storage deletion failures are logged/returned as warnings and keep the DB row so quota/reconciliation stays accurate.
func (o *Orchestrator) cleanupStaticBundles(ctx context.Context, os store.OrgStore, serviceID, envID string, rep *core.TeardownReport) {
	bundles, err := os.StaticBundles(ctx, serviceID, envID)
	if err != nil || len(bundles) == 0 {
		return
	}
	// Mark any live static deployment in this (service, env) superseded and push routes first.
	if live, err := os.LiveDeployment(ctx, serviceID, envID); err == nil && live.Status == core.DeployLive {
		_ = os.UpdateDeploymentStatus(ctx, live.ID, core.DeployLive, core.DeploySuperseded, "", o.cfg.Now())
	}
	if o.router != nil {
		if err := o.router.RefreshRoutes(ctx); err != nil {
			o.log.Warn("refresh routes before pruning static bundles", "service", serviceID, "env", envID, "err", err)
		}
	}
	var ids []string
	for i := range bundles {
		b := &bundles[i]
		storageDeleted := true
		if o.staticStore != nil {
			if err := o.staticStore.Delete(ctx, b); err != nil && !errors.Is(err, core.ErrNotFound) {
				storageDeleted = false
				o.log.Warn("teardown static bundle from storage", "bundle", b.DeploymentID, "err", err)
				if rep != nil {
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("static bundle %s could not be removed from storage: %v", b.DeploymentID, err))
				}
			}
		}
		if storageDeleted {
			_ = os.DeleteStaticBundle(ctx, b.DeploymentID)
		}
		ids = append(ids, b.DeploymentID)
	}
	o.pruneStaticBundlesOnIngress(ctx, ids)
}

func (o *Orchestrator) pruneStaticBundlesOnIngress(ctx context.Context, bundleIDs []string) {
	if len(bundleIDs) == 0 || o.staticIngress == nil {
		return
	}
	nodes, err := o.staticIngress.IngressNodes(ctx)
	if err != nil {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, n := range nodes {
		if n.Status != core.NodeOnline || !o.supportsStaticEdge(n.ID) {
			continue
		}
		_, err := o.call(pctx, n.ID, &agentpb.PanelMessage{
			Cmd: &agentpb.PanelMessage_PruneStaticBundles{
				PruneStaticBundles: &agentpb.PruneStaticBundles{RemoveBundleIds: bundleIDs},
			},
		})
		if err != nil {
			o.log.Warn("prune static bundles on ingress node", "node", n.ID, "err", err)
		}
	}
}

// syncStaticBundlesToNode stages all live static site bundles onto a reconnected ingress node
// and prunes any unlisted stale .site files accumulated while the node was offline.
func (o *Orchestrator) syncStaticBundlesToNode(nodeID string) {
	if o.staticStore == nil {
		return
	}
	ctx, cancel := context.WithTimeout(o.runCtx, 5*time.Minute)
	defer cancel()
	live, err := o.store.System().AllLiveStaticDeployments(ctx)
	if err != nil {
		return
	}
	seen := map[string]bool{}
	keepIDs := make([]string, 0, len(live))
	toStage := make([]core.LiveStaticDeployment, 0, len(live))
	for _, sd := range live {
		if sd.BundleID == "" || seen[sd.BundleID] {
			continue
		}
		seen[sd.BundleID] = true
		keepIDs = append(keepIDs, sd.BundleID)
		toStage = append(toStage, sd)
	}
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, sd := range toStage {
		acquired := false
		select {
		case <-ctx.Done():
		case sem <- struct{}{}:
			acquired = true
		}
		if !acquired {
			break
		}
		if ctx.Err() != nil {
			<-sem
			break
		}
		wg.Add(1)
		go func(sd core.LiveStaticDeployment) {
			defer wg.Done()
			defer func() { <-sem }()
			bundle, err := o.store.Org(sd.OrgID).StaticBundle(ctx, sd.BundleID)
			if err != nil {
				return
			}
			s3t, s3k, _, _ := o.staticStore.DirectFetchTarget(ctx, bundle)
			if err := o.stageStaticBundleOnNode(ctx, nodeID, bundle, s3t, s3k); err != nil {
				o.log.Warn("sync static bundle on ingress reconnect", "node", nodeID, "bundle", bundle.DeploymentID, "err", err)
			}
		}(sd)
	}
	wg.Wait()
	pctx, pcancel := context.WithTimeout(ctx, 30*time.Second)
	defer pcancel()
	if _, err := o.call(pctx, nodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_PruneStaticBundles{
			PruneStaticBundles: &agentpb.PruneStaticBundles{
				KeepBundleIds: keepIDs,
				PruneUnlisted: true,
			},
		},
	}); err != nil {
		o.log.Warn("prune unlisted static bundles on ingress reconnect", "node", nodeID, "err", err)
	}
}

func humanBytes(b int64) string {
	switch {
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(b)/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(b)/(1<<10))
	default:
		return fmt.Sprintf("%d B", b)
	}
}
