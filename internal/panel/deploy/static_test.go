package deploy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

type fakeStaticStore struct {
	mu          sync.Mutex
	retain      int
	files       map[string][]byte // storageKey -> bytes
	deletedKeys []string
}

func newFakeStaticStore(retain int) *fakeStaticStore {
	return &fakeStaticStore{retain: retain, files: map[string][]byte{}}
}

func (f *fakeStaticStore) PutFileForService(_ context.Context, orgID, _, bundleID, localPath, _ string, _ *core.StaticConfig, _ string) (*core.StaticBundleLocation, error) {
	b, err := os.ReadFile(localPath)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	key := orgID + "/" + bundleID + ".site"
	f.mu.Lock()
	f.files[key] = b
	f.mu.Unlock()
	return &core.StaticBundleLocation{
		Backend:    core.StaticStorageLocal,
		StorageKey: key,
		SizeBytes:  int64(len(b)),
		SHA256:     hex.EncodeToString(sum[:]),
	}, nil
}

func (f *fakeStaticStore) Open(_ context.Context, bundle *core.StaticBundle) (io.ReadCloser, error) {
	f.mu.Lock()
	b, ok := f.files[bundle.StorageKey]
	f.mu.Unlock()
	if !ok {
		return nil, core.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (f *fakeStaticStore) Delete(_ context.Context, bundle *core.StaticBundle) error {
	f.mu.Lock()
	delete(f.files, bundle.StorageKey)
	f.deletedKeys = append(f.deletedKeys, bundle.StorageKey)
	f.mu.Unlock()
	return nil
}

func (f *fakeStaticStore) DirectUploadTargetForService(context.Context, string, string, *core.StaticConfig) (*agentpb.S3Target, *core.StaticBundleLocation, bool, error) {
	return nil, nil, false, nil
}

func (f *fakeStaticStore) DirectFetchTarget(context.Context, *core.StaticBundle) (*agentpb.S3Target, string, bool, error) {
	return nil, "", false, nil
}

func (f *fakeStaticStore) RetainCount(context.Context, string) int { return f.retain }

type fakeStaticTransfer struct {
	mu      sync.Mutex
	uploads map[string]string // transferID -> tmpFile
}

func newFakeStaticTransfer() *fakeStaticTransfer {
	return &fakeStaticTransfer{uploads: map[string]string{}}
}

func (f *fakeStaticTransfer) OfferStaticUpload(_ context.Context, _ string) (*StaticUploadOffer, error) {
	id := newID("stu_")
	p := filepath.Join(os.TempDir(), id+".site")
	f.mu.Lock()
	f.uploads[id] = p
	f.mu.Unlock()
	return &StaticUploadOffer{
		ID:    id,
		Token: "tok_" + id,
		Result: func() (string, int64, string, bool) {
			b, err := os.ReadFile(p)
			if err != nil {
				return "", 0, "", false
			}
			sum := sha256.Sum256(b)
			return p, int64(len(b)), hex.EncodeToString(sum[:]), true
		},
		Release: func() { _ = os.Remove(p) },
	}, nil
}

func (f *fakeStaticTransfer) OfferStaticFetch(_ context.Context, _ string, open func() (io.ReadCloser, error)) (*StaticFetchOffer, error) {
	rc, err := open()
	if err == nil {
		_ = rc.Close()
	}
	return &StaticFetchOffer{ID: newID("stf_"), Token: "tok_f", Release: func() {}}, err
}

type fakeStaticIngress struct {
	nodes []core.Node
}

func (f *fakeStaticIngress) IngressNodes(context.Context) ([]core.Node, error) {
	return f.nodes, nil
}

type fakeStaticPlacer struct {
	node core.Node
}

func (f *fakeStaticPlacer) BuildNode(context.Context, scheduler.BuildOpts) (core.Node, error) {
	return f.node, nil
}
func (f *fakeStaticPlacer) Place(context.Context, int, int, []string) ([]core.Node, error) {
	return []core.Node{f.node}, nil
}
func (f *fakeStaticPlacer) PreviewBuildIsolation(string) bool { return true }

type fakeStaticRouter struct {
	mu        sync.Mutex
	refreshes int
}

func (f *fakeStaticRouter) RefreshRoutes(context.Context) error {
	f.mu.Lock()
	f.refreshes++
	f.mu.Unlock()
	return nil
}
func (f *fakeStaticRouter) RefreshNode(context.Context, string) error { return nil }
func (f *fakeStaticRouter) Converge(context.Context) error            { return nil }

type fakeStaticAgents struct {
	mu        sync.Mutex
	transfer  *fakeStaticTransfer
	staged    map[string][]string // nodeID -> bundleIDs
	pruned    map[string][]string // nodeID -> bundleIDs
	onPrune   func(*agentpb.PruneStaticBundles)
	lastBuild *agentpb.Build
	builds    int
	runs      int
}

func (f *fakeStaticAgents) Send(_ context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch c := cmd.GetCmd().(type) {
	case *agentpb.PanelMessage_Build:
		f.builds++
		f.lastBuild = c.Build
		payload := []byte("fake-site-bundle-content-" + c.Build.GetDeploymentId())
		sum := sha256.Sum256(payload)
		sumHex := hex.EncodeToString(sum[:])
		if up := c.Build.GetStaticUpload(); up != nil && up.GetTransferId() != "" {
			f.transfer.mu.Lock()
			p := f.transfer.uploads[up.GetTransferId()]
			f.transfer.mu.Unlock()
			_ = os.WriteFile(p, payload, 0o600)
		}
		return &agentpb.CommandResult{
			Ok: true,
			Result: &agentpb.CommandResult_Build{Build: &agentpb.BuildResult{
				CommitSha:          "abc1234",
				CommitMessage:      "static commit",
				Builder:            "static",
				StaticBundleSha256: sumHex,
				StaticBundleSize:   int64(len(payload)),
				StaticFileCount:    3,
				StaticRulesJson:    []byte(`{"redirects":[]}`),
			}},
		}, nil
	case *agentpb.PanelMessage_StageStaticBundle:
		f.staged[nodeID] = append(f.staged[nodeID], c.StageStaticBundle.GetBundleId())
		return &agentpb.CommandResult{
			Ok: true,
			Result: &agentpb.CommandResult_StageStaticBundle{
				StageStaticBundle: &agentpb.StageStaticBundleResult{
					BundleId:  c.StageStaticBundle.GetBundleId(),
					Sha256:    c.StageStaticBundle.GetSha256(),
					SizeBytes: c.StageStaticBundle.GetSizeBytes(),
				},
			},
		}, nil
	case *agentpb.PanelMessage_PruneStaticBundles:
		f.pruned[nodeID] = append(f.pruned[nodeID], c.PruneStaticBundles.GetRemoveBundleIds()...)
		if f.onPrune != nil {
			f.onPrune(c.PruneStaticBundles)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PruneStaticBundles{PruneStaticBundles: &agentpb.PruneStaticBundlesResult{Removed: int32(len(c.PruneStaticBundles.GetRemoveBundleIds()))}}}, nil
	case *agentpb.PanelMessage_Run:
		f.runs++
		return &agentpb.CommandResult{Ok: true}, nil
	default:
		return &agentpb.CommandResult{Ok: true}, nil
	}
}

func (f *fakeStaticAgents) Subscribe(string) (<-chan *agentpb.LogChunk, func()) {
	ch := make(chan *agentpb.LogChunk)
	close(ch)
	return ch, func() {}
}
func (f *fakeStaticAgents) Connected(string) bool           { return true }
func (f *fakeStaticAgents) SupportsStaticEdge(string) bool  { return true }
func (f *fakeStaticAgents) SupportsStaticBuild(string) bool { return true }

type fakeStaticSecrets struct{}

func (fakeStaticSecrets) Resolve(context.Context, store.OrgStore, string, string) (map[string]string, []string, error) {
	return nil, nil, nil
}
func (fakeStaticSecrets) ResolveBuild(context.Context, store.OrgStore, string, string) (map[string]string, []string, error) {
	return nil, nil, nil
}
func (fakeStaticSecrets) SealCertKey(string, []byte) ([]byte, []byte, error) { return nil, nil, nil }
func (fakeStaticSecrets) OpenCertKey(string, []byte, []byte) ([]byte, error) { return nil, nil }

func TestStaticSiteDeployRollbackRetentionAndTeardown(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org_1", Slug: "acme", Name: "Acme"}, "usr_1", nil); err != nil {
		t.Fatal(err)
	}
	os1 := st.Org("org_1")
	prod, err := os1.CreateProject(ctx, &core.Project{ID: "prj_1", Name: "Docs", Slug: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{
		ID: "svc_static", ProjectID: "prj_1", Name: "site", Slug: "site",
		Kind: core.ServiceKindStatic, Public: true,
		Source: core.Source{Type: core.SourceGit, RepoURL: "https://example.com/repo.git", Branch: "main"},
		Static: core.DefaultStaticConfig(),
	}
	if err := os1.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}

	ing1 := core.Node{ID: "node_ing1", Name: "ing1", Ingress: true, Status: core.NodeOnline}
	ing2 := core.Node{ID: "node_ing2", Name: "ing2", Ingress: true, Status: core.NodeOnline}
	bnode := core.Node{ID: "node_bld", Name: "bld", Worker: true, Status: core.NodeOnline}
	_ = st.System().UpsertNode(ctx, &ing1)
	_ = st.System().UpsertNode(ctx, &ing2)
	_ = st.System().UpsertNode(ctx, &bnode)

	sStore := newFakeStaticStore(2) // retain 2 bundles per (service, env)
	sTransfer := newFakeStaticTransfer()
	agents := &fakeStaticAgents{
		transfer: sTransfer,
		staged:   map[string][]string{},
		pruned:   map[string][]string{},
	}
	router := &fakeStaticRouter{}
	orch, err := New(Config{LogSweep: -1, CleanupRetry: -1, DBCertRetry: -1, RuntimeHealthInterval: -1, MigrationSweep: -1, ForwarderInterval: -1, ReadRouteInterval: -1}, Deps{
		Store:          st,
		Agents:         agents,
		Placer:         &fakeStaticPlacer{node: bnode},
		Router:         router,
		Secrets:        fakeStaticSecrets{},
		StaticStore:    sStore,
		StaticTransfer: sTransfer,
		StaticIngress:  &fakeStaticIngress{nodes: []core.Node{ing1, ing2}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Deploy v1, v2, v3 (retain=2 -> v1 should be pruned automatically!).
	for _, depID := range []string{"dep_v1", "dep_v2", "dep_v3"} {
		dep := &core.Deployment{
			ID: depID, OrgID: "org_1", ServiceID: svc.ID, EnvironmentID: prod.ID,
			Trigger: "manual", Status: core.DeployQueued, CreatedBy: "usr_1", CreatedAt: time.Now(),
		}
		if err := os1.CreateDeployment(ctx, dep); err != nil {
			t.Fatal(err)
		}
		orch.process(ctx, dep)
		got, err := os1.Deployment(ctx, depID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != core.DeployLive {
			t.Fatalf("%s status = %s (err=%q), want live", depID, got.Status, got.Error)
		}
	}

	// Verify ZERO containers were ever started and BOTH ingress nodes staged every bundle!
	if agents.runs != 0 {
		t.Fatalf("expected 0 container runs for static sites, got %d", agents.runs)
	}
	if len(agents.staged["node_ing1"]) != 3 || len(agents.staged["node_ing2"]) != 3 {
		t.Fatalf("expected staging on both ingress nodes: %+v", agents.staged)
	}
	// Verify v1 was pruned (retain=2 kept v2 and v3).
	if len(agents.pruned["node_ing1"]) != 1 || agents.pruned["node_ing1"][0] != "dep_v1" {
		t.Fatalf("expected dep_v1 pruned on ingress, got %+v", agents.pruned)
	}

	// 2. Instant rollback to v2: zero build, reuses v2 bundle!
	buildsBefore := agents.builds
	rb := &core.Deployment{
		ID: "dep_rb", OrgID: "org_1", ServiceID: svc.ID, EnvironmentID: prod.ID,
		Trigger: "rollback", RollbackOf: "dep_v2", Status: core.DeployQueued, CreatedBy: "usr_1", CreatedAt: time.Now(),
	}
	if err := os1.CreateDeployment(ctx, rb); err != nil {
		t.Fatal(err)
	}
	orch.process(ctx, rb)
	gotRB, err := os1.Deployment(ctx, "dep_rb")
	if err != nil {
		t.Fatal(err)
	}
	if gotRB.Status != core.DeployLive || gotRB.StaticBundleID != "dep_v2" {
		t.Fatalf("rollback failed: status=%s bundleID=%s err=%q", gotRB.Status, gotRB.StaticBundleID, gotRB.Error)
	}
	for _, id := range []string{"dep_v2", "dep_rb"} {
		log, err := os1.BuildLog(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, section := range []string{"==> Staging", "==> Switching", "==> Live"} {
			if !bytes.Contains(log, []byte(section)) {
				t.Fatalf("%s missing %s in %s", id, section, log)
			}
		}
		if bytes.Contains(log, []byte("==> Build")) != (id != "dep_rb") {
			t.Fatalf("wrong build step in %s: %s", id, log)
		}
	}
	if agents.builds != buildsBefore {
		t.Fatalf("rollback should not run a build (builds %d -> %d)", buildsBefore, agents.builds)
	}

	// Verify AllLiveStaticDeployments points to dep_rb reusing dep_v2 bundle.
	liveStatics, err := st.System().AllLiveStaticDeployments(ctx)
	if err != nil || len(liveStatics) != 1 || liveStatics[0].BundleID != "dep_v2" {
		t.Fatalf("AllLiveStaticDeployments = %+v err=%v", liveStatics, err)
	}

	// 3. Deleting service cleans up remaining static bundles from storage + ingress!
	if _, err := orch.DeleteService(ctx, "org_1", svc.ID); err != nil {
		t.Fatalf("DeleteService: %v", err)
	}
	if remaining, _ := os1.StaticBundles(ctx, svc.ID, prod.ID); len(remaining) != 0 {
		t.Fatalf("expected 0 remaining static bundles after service delete, got %d", len(remaining))
	}
}

type fakeNoWorkerPlacer struct {
	buildNode core.Node
}

func (p *fakeNoWorkerPlacer) BuildNode(_ context.Context, opts scheduler.BuildOpts) (core.Node, error) {
	if opts.NeedWorker {
		return core.Node{}, scheduler.ErrNoNode
	}
	return p.buildNode, nil
}
func (p *fakeNoWorkerPlacer) Place(context.Context, int, int, []string) ([]core.Node, error) {
	return nil, scheduler.ErrNoNode
}

func TestStaticSiteDeploysOnIngressOnlyClusterAndSyncPrunesUnlisted(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	_ = st.System().CreateOrg(ctx, &core.Org{ID: "org_1", Slug: "acme", Name: "Acme"}, "usr_1", nil)
	os1 := st.Org("org_1")
	prod, err := os1.CreateProject(ctx, &core.Project{ID: "prj_1", Name: "Docs", Slug: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{
		ID: "svc_static", ProjectID: "prj_1", Name: "site", Slug: "site",
		Kind: core.ServiceKindStatic, Public: true,
		Static: core.DefaultStaticConfig(),
	}
	if err := os1.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}

	// Ingress-only node: Worker == false!
	ing := core.Node{ID: "node_ing_only", Name: "ing", Ingress: true, Worker: false, Status: core.NodeOnline}
	_ = st.System().UpsertNode(ctx, &ing)

	sStore := newFakeStaticStore(5)
	sStore.files["org_1/dep_up1.site"] = []byte("fake-bundle")
	sTransfer := newFakeStaticTransfer()

	var pruneUnlistedSeen bool
	var keepSeen []string
	agents := &fakeStaticAgents{
		transfer: sTransfer,
		staged:   map[string][]string{},
		pruned:   map[string][]string{},
	}
	router := &fakeStaticRouter{}
	orch, err := New(Config{LogSweep: -1, CleanupRetry: -1, DBCertRetry: -1, RuntimeHealthInterval: -1, MigrationSweep: -1, ForwarderInterval: -1, ReadRouteInterval: -1}, Deps{
		Store:          st,
		Agents:         agents,
		Placer:         &fakeNoWorkerPlacer{buildNode: ing},
		Router:         router,
		Secrets:        fakeStaticSecrets{},
		StaticStore:    sStore,
		StaticTransfer: sTransfer,
		StaticIngress:  &fakeStaticIngress{nodes: []core.Node{ing}},
	})
	if err != nil {
		t.Fatal(err)
	}

	dep := &core.Deployment{
		ID: "dep_up1", OrgID: "org_1", ServiceID: svc.ID, EnvironmentID: prod.ID,
		Trigger: "upload", Status: core.DeployQueued, CreatedBy: "usr_1", CreatedAt: time.Now(),
		StaticBundleID: "dep_up1", StaticBundleSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		StaticBundleSize: 11, StaticFileCount: 1, StaticStorageBackend: core.StaticStorageLocal, StaticStorageKey: "org_1/dep_up1.site",
	}
	if err := os1.CreateDeployment(ctx, dep); err != nil {
		t.Fatal(err)
	}
	if err := os1.PutStaticBundle(ctx, &core.StaticBundle{
		DeploymentID: "dep_up1", OrgID: "org_1", ServiceID: svc.ID, EnvironmentID: prod.ID,
		SHA256: dep.StaticBundleSHA256, SizeBytes: 11, FileCount: 1, Backend: core.StaticStorageLocal, StorageKey: "org_1/dep_up1.site",
	}); err != nil {
		t.Fatal(err)
	}

	// P1-8: canRunStaticWithoutWorker must allow ingress-only static deployments!
	if !orch.canRunStaticWithoutWorker(ctx, dep) {
		t.Fatal("expected static site deployment to run on ingress-only cluster without workers")
	}

	// Verify syncStaticBundlesToNode also calls PruneStaticBundles(PruneUnlisted: true) on reconnect.
	orch.process(ctx, dep)
	log, err := os1.BuildLog(ctx, dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"==> Staging", "Staged on ingress node_ing_only", "==> Switching", "==> Live"} {
		if !bytes.Contains(log, []byte(line)) {
			t.Fatalf("missing %s in %s", line, log)
		}
	}
	if bytes.Contains(log, []byte("==> Build")) {
		t.Fatalf("unexpected build: %s", log)
	}
	orch.runCtx = ctx
	agents.onPrune = func(p *agentpb.PruneStaticBundles) {
		if p.GetPruneUnlisted() {
			pruneUnlistedSeen = true
			keepSeen = append([]string(nil), p.GetKeepBundleIds()...)
		}
	}
	orch.syncStaticBundlesToNode(ing.ID)
	if !pruneUnlistedSeen || len(keepSeen) != 1 || keepSeen[0] != "dep_up1" {
		t.Fatalf("expected PruneUnlisted=true with keep=[dep_up1] on sync, got seen=%v keep=%v", pruneUnlistedSeen, keepSeen)
	}
	if err := os1.PutAnalyticsBinding(ctx, &core.AnalyticsBinding{ID: "anb_expiry", ServiceID: svc.ID, EnvironmentID: prod.ID, CollectionMode: core.AnalyticsCollectionHost, CollectionState: "active"}); err != nil {
		t.Fatal(err)
	}
	due := time.Now().Add(-time.Minute)
	svc.Static.ExpiresAt = &due
	if err := os1.UpdateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	before := router.refreshes
	orch.sweepStaticExpiry(ctx)
	orch.sweepStaticExpiry(ctx)
	if _, err := os1.AnalyticsBinding(ctx, svc.ID, prod.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expired binding not removed: %v", err)
	}
	if err := os1.PutAnalyticsBinding(ctx, &core.AnalyticsBinding{ID: "anb_late", ServiceID: svc.ID, EnvironmentID: prod.ID}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("late callback reattached expired binding: %v", err)
	}
	paused, err := os1.Service(ctx, svc.ID)
	if err != nil || !paused.Paused || router.refreshes <= before {
		t.Fatalf("expiry did not withdraw site: %+v %v", paused, err)
	}
	audit, err := os1.AuditLog(ctx, 50, store.AuditCursor{})
	if err != nil {
		t.Fatal(err)
	}
	expiries := 0
	for _, entry := range audit {
		if entry.Action == "service.static_expired" {
			expiries++
		}
	}
	if expiries != 1 {
		t.Fatalf("expected exactly one expiry audit entry: %+v", audit)
	}
	if _, _, err := orch.ResumeService(ctx, svc.OrgID, svc.ID, "usr_1"); err == nil {
		t.Fatal("resumed expired site")
	}
	paused.Static.ExpiresAt = nil
	if err := os1.UpdateService(ctx, paused); err != nil {
		t.Fatal(err)
	}
	_, resumed, err := orch.ResumeService(ctx, "org_1", svc.ID, "usr_1")
	if err != nil || len(resumed) != 1 || resumed[0].RollbackOf != dep.ID {
		t.Fatalf("resume: %+v %v", resumed, err)
	}

}

func TestStaticBuildRequestLeavesUnsetOutputDirEmpty(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org_1", Slug: "acme", Name: "Acme"}, "usr_1", nil); err != nil {
		t.Fatal(err)
	}
	os1 := st.Org("org_1")
	prod, err := os1.CreateProject(ctx, &core.Project{ID: "prj_1", Name: "Docs", Slug: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	ing := core.Node{ID: "node_ing1", Name: "ing1", Ingress: true, Worker: true, Status: core.NodeOnline}
	_ = st.System().UpsertNode(ctx, &ing)

	sStore := newFakeStaticStore(5)
	sTransfer := newFakeStaticTransfer()
	agents := &fakeStaticAgents{
		transfer: sTransfer,
		staged:   map[string][]string{},
		pruned:   map[string][]string{},
	}
	orch, err := New(Config{LogSweep: -1, CleanupRetry: -1, DBCertRetry: -1, RuntimeHealthInterval: -1, MigrationSweep: -1, ForwarderInterval: -1, ReadRouteInterval: -1}, Deps{
		Store:          st,
		Agents:         agents,
		Placer:         &fakeStaticPlacer{node: ing},
		Router:         &fakeStaticRouter{},
		Secrets:        fakeStaticSecrets{},
		StaticStore:    sStore,
		StaticTransfer: sTransfer,
		StaticIngress:  &fakeStaticIngress{nodes: []core.Node{ing}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default static service (unset OutputDir): build request must leave StaticOutputDir empty
	//    so repository berth.json static.output_dir is not overridden.
	svcUnset := &core.Service{
		ID: "svc_unset", ProjectID: "prj_1", Name: "unset-out", Slug: "unset-out",
		Kind: core.ServiceKindStatic, Public: true,
		Source: core.Source{Type: core.SourceGit, RepoURL: "https://example.com/repo.git", Branch: "main"},
		Static: core.DefaultStaticConfig(),
	}
	if err := os1.CreateService(ctx, svcUnset); err != nil {
		t.Fatal(err)
	}
	dep1 := &core.Deployment{
		ID: "dep_unset", OrgID: "org_1", ServiceID: svcUnset.ID, EnvironmentID: prod.ID,
		Trigger: "manual", Status: core.DeployQueued, CreatedBy: "usr_1", CreatedAt: time.Now(),
	}
	if err := os1.CreateDeployment(ctx, dep1); err != nil {
		t.Fatal(err)
	}
	orch.process(ctx, dep1)
	if agents.lastBuild == nil {
		t.Fatal("expected build request")
	}
	if agents.lastBuild.GetStaticOutputDir() != "" {
		t.Fatalf("StaticOutputDir = %q, want empty when service output_dir is unset", agents.lastBuild.GetStaticOutputDir())
	}
	var sentCfg core.StaticConfig
	if err := json.Unmarshal(agents.lastBuild.GetStaticUpload().GetStaticConfigJson(), &sentCfg); err != nil {
		t.Fatal(err)
	}
	if sentCfg.OutputDir != "" {
		t.Fatalf("StaticConfigJson.output_dir = %q, want empty when unset", sentCfg.OutputDir)
	}

	// 2. Explicit service OutputDir ("public") is propagated to the builder.
	explicitCfg := core.DefaultStaticConfig()
	explicitCfg.OutputDir = "public"
	svcExplicit := &core.Service{
		ID: "svc_explicit", ProjectID: "prj_1", Name: "explicit-out", Slug: "explicit-out",
		Kind: core.ServiceKindStatic, Public: true,
		Source: core.Source{Type: core.SourceGit, RepoURL: "https://example.com/repo.git", Branch: "main"},
		Static: explicitCfg,
	}
	if err := os1.CreateService(ctx, svcExplicit); err != nil {
		t.Fatal(err)
	}
	dep2 := &core.Deployment{
		ID: "dep_explicit", OrgID: "org_1", ServiceID: svcExplicit.ID, EnvironmentID: prod.ID,
		Trigger: "manual", Status: core.DeployQueued, CreatedBy: "usr_1", CreatedAt: time.Now(),
	}
	if err := os1.CreateDeployment(ctx, dep2); err != nil {
		t.Fatal(err)
	}
	orch.process(ctx, dep2)
	if agents.lastBuild.GetStaticOutputDir() != "public" {
		t.Fatalf("StaticOutputDir = %q, want public", agents.lastBuild.GetStaticOutputDir())
	}
}

func TestStaticBuildCommitHonorsConcurrentStorageQuota(t *testing.T) {
	ctx := t.Context()
	db := memstore.New()
	if err := db.System().CreateOrg(ctx, &core.Org{ID: "org_1", MaxStaticMB: 1}, "usr_1", nil); err != nil {
		t.Fatal(err)
	}
	os := db.Org("org_1")
	prod, err := os.CreateProject(ctx, &core.Project{ID: "prj_1"})
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ID: "svc_site", ProjectID: "prj_1", Kind: core.ServiceKindStatic}
	if err := os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	checker := quota.Checker{}
	r := &run{o: &Orchestrator{store: db, staticQuota: checker}}
	const size = 700 << 10
	results := make(chan error, 2)
	start := make(chan struct{})
	for _, id := range []string{"dep_1", "dep_2"} {
		if err := os.CreateDeployment(ctx, &core.Deployment{ID: id, ServiceID: svc.ID, EnvironmentID: prod.ID, Status: core.DeployBuilding}); err != nil {
			t.Fatal(err)
		}
		if err := checker.CheckStaticStorage(ctx, os, size); err != nil {
			t.Fatal(err)
		}
		go func() {
			<-start
			results <- r.recordStaticBuild(ctx, &core.StaticBundle{DeploymentID: id, OrgID: "org_1", ServiceID: svc.ID, EnvironmentID: prod.ID, SizeBytes: size, Backend: core.StaticStorageLocal}, "")
		}()
	}
	close(start)
	a, b := <-results, <-results
	if a == nil {
		a, b = b, a
	}
	if !errors.Is(a, core.ErrQuotaExceeded) || b != nil {
		t.Fatalf("commit results: %v, %v", a, b)
	}
	if used, err := os.OrgStaticBytes(ctx); err != nil || used != size {
		t.Fatalf("storage=%d: %v", used, err)
	}
}
