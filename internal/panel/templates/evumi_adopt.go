package templates

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/duckdb"
	"github.com/evumi/berth/internal/panel/store"
)

// Evumi installed by hand as plain image services (not from the template) has no DuckDB
// configuration, so the 0063 backfill, which starts from a template's evumi-v1 service, cannot
// see it. Adoption recognizes such a project from the services and their effective settings and
// writes the DuckDB configuration the running analytics already uses, plus the app's integration
// mark. It changes configuration only: no deployment, no volume, and no variable except
// EVUMI_HANDOFF_BOOTSTRAP=0 when it is unset (what Evumi already does without it). Anything that
// cannot be proven equal to what runs now is a reason, and nothing is written.

// SettingsResolver reads the storage settings a service sees and measures a secret without
// returning it (*secrets.Box).
type SettingsResolver interface {
	ResolveSettings(ctx context.Context, os store.OrgStore, envID, serviceID string) (map[string]string, error)
	SecretAtLeast(ctx context.Context, os store.OrgStore, envID, serviceID, key string, n int) (bool, error)
}

// Adoption states.
const (
	AdoptIdentified = "identified" // configured: the upgrade card takes over
	AdoptPending    = "pending"    // verified: an owner can adopt it
	AdoptBlocked    = "blocked"    // ambiguous or unsafe: see the reasons
)

// Adoption reasons. Key names the setting involved, never its value.
const (
	ReasonNoProduction       = "no_production"            // the project has no production environment
	ReasonAnalyticsMissing   = "analytics_missing"        // no Evumi service runs the analytics entrypoint
	ReasonAnalyticsAmbiguous = "analytics_ambiguous"      // several do
	ReasonAppMissing         = "app_missing"              // no other Evumi service
	ReasonAppAmbiguous       = "app_ambiguous"            // several
	ReasonIntegration        = "integration_conflict"     // another service is already marked
	ReasonAppNotLinked       = "app_not_linked"           // the app's ANALYTICS_URL is not this analytics service
	ReasonNotLive            = "analytics_not_live"       // analytics has no live deployment of its configured image
	ReasonAdoptDeploying     = "analytics_deploying"      // a deployment is in progress
	ReasonLease              = "lease_unmanaged"          // EVUMI_OWNERSHIP=redis outside the upgrade
	ReasonMigrationMode      = "migration_mode"           // EVUMI_MIGRATION_MODE is set
	ReasonHandoffHost        = "handoff_host_set"         // EVUMI_HANDOFF_HOST is set
	ReasonDataDirUnset       = "data_dir_unset"           // ANALYTICS_DATA_DIR unset: data is inside the container
	ReasonDataDirInvalid     = "data_dir_invalid"         // not a clean absolute path
	ReasonDataDirSubdir      = "data_dir_in_subdirectory" // below a volume, not its mount path
	ReasonNotOnVolume        = "data_not_on_volume"       // no volume holds it
	ReasonStorageUnknown     = "storage_unknown"          // DUCKDB_STORAGE is not local or s3
	ReasonS3Incomplete       = "s3_incomplete"            // bucket or endpoint missing
	ReasonS3Prefix           = "s3_prefix_layout"         // prefix does not end in /production
	ReasonS3Insecure         = "s3_insecure"              // DUCKDB_S3_USE_SSL=false
	ReasonS3Credentials      = "s3_credentials_missing"   // credentials not set for analytics
	ReasonS3Settings         = "s3_settings"              // Berth refuses the bucket, endpoint or prefix
	ReasonHandoffRules       = "handoff_requirements"     // evumi-v1 needs a reviewed image and overlap settings
	ReasonHandoffScope       = "handoff_settings_scope"   // handoff settings must be project-wide
	ReasonHandoffSettings    = "handoff_settings_invalid" // compatibility, secret length or bootstrap
	ReasonHandoffImage       = "handoff_image_unreviewed" // the image is no reviewed evumi-v1 release
	ReasonEnvMismatch        = "env_mismatch"             // the configuration would change a setting
)

// Changes adoption makes to deployment behavior (it never touches data).
const (
	ChangeMarkApp     = "mark_app"          // app gets Integration=evumi
	ChangeDuckDB      = "configure_duckdb"  // analytics gets its DuckDB configuration
	ChangeRecreate    = "strategy_recreate" // single writer: stop the old copy first
	ChangeOneReplica  = "one_replica"
	ChangeNoOverlap   = "volume_overlap_off"
	ChangeStatefulSet = "stateful"
	ChangePinImage    = "pin_image"         // the release tag becomes the digest it was pushed as
	ChangeReadyHealth = "health_ready"      // health check on /_evumi/ready, as evumi-v1 needs
	ChangeStopGrace   = "stop_grace_60"     // 60 s for the owner to hand over before it is killed
	ChangeBootstrap   = "handoff_bootstrap" // EVUMI_HANDOFF_BOOTSTRAP=0, what Evumi does when unset
)

type AdoptionReason struct {
	Code      string `json:"code"`
	ServiceID string `json:"service_id,omitempty"`
	Key       string `json:"key,omitempty"`
}

// EvumiAdoption is the adoption state of one project. It never holds variable values.
type EvumiAdoption struct {
	State       string           `json:"state"`
	Reasons     []AdoptionReason `json:"reasons"`
	AppID       string           `json:"app_service_id,omitempty"`
	AnalyticsID string           `json:"analytics_service_id,omitempty"`
	// Protocol is the writer protocol the running analytics uses: single, evumi-v1 or lease.
	Protocol  string   `json:"protocol,omitempty"`
	Storage   string   `json:"storage,omitempty"`
	MountPath string   `json:"mount_path,omitempty"`
	Volume    string   `json:"volume,omitempty"`
	Changes   []string `json:"changes"`

	// The services as adoption writes them; nil when unchanged.
	App       *core.Service `json:"-"`
	Analytics *core.Service `json:"-"`
	// Project variables adoption adds (non-secret, equal to Evumi's behavior when unset).
	Variables     map[string]string `json:"-"`
	ProjectID     string            `json:"-"`
	EnvironmentID string            `json:"-"` // production
}

// EvumiImage reports whether image is from Evumi's repository (tags and digests included).
func EvumiImage(image string) bool {
	const repo = "ghcr.io/evumi/evumi"
	return image == repo || strings.HasPrefix(image, repo+":") || strings.HasPrefix(image, repo+"@")
}

func (a *EvumiAdoption) block(code, serviceID, key string) {
	a.Reasons = append(a.Reasons, AdoptionReason{Code: code, ServiceID: serviceID, Key: key})
}

// DetectEvumi reads the adoption state of projectID. core.ErrNotFound means it runs no Evumi.
func DetectEvumi(ctx context.Context, os store.OrgStore, projectID string, rs SettingsResolver) (*EvumiAdoption, error) {
	svcs, err := os.Services(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var analytics, apps, marked []*core.Service
	for i := range svcs {
		s := &svcs[i]
		if s.Deleting {
			continue
		}
		if s.Integration == "evumi" {
			marked = append(marked, s)
		}
		evumi := s.Source.Type == core.SourceImage && EvumiImage(s.Source.Image)
		switch {
		case s.DuckDB != nil && strings.HasPrefix(s.DuckDB.Handoff, "evumi"),
			evumi && slices.Equal(s.Command, duckdb.AnalyticsCommand):
			analytics = append(analytics, s)
		case evumi || s.Integration == "evumi":
			apps = append(apps, s)
		}
	}
	if len(analytics) == 0 && len(apps) == 0 {
		return nil, fmt.Errorf("evumi installation: %w", core.ErrNotFound)
	}
	a := &EvumiAdoption{Reasons: []AdoptionReason{}, Changes: []string{}, ProjectID: projectID}
	envs, err := os.Environments(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var env *core.Environment
	for i := range envs {
		if envs[i].Kind == core.EnvProduction {
			env = &envs[i]
			a.EnvironmentID = env.ID
		}
	}
	switch {
	case env == nil:
		a.block(ReasonNoProduction, "", "")
	case len(analytics) == 0:
		a.block(ReasonAnalyticsMissing, "", "")
	case len(analytics) > 1:
		for _, s := range analytics {
			a.block(ReasonAnalyticsAmbiguous, s.ID, "")
		}
	}
	switch {
	case len(apps) == 0:
		a.block(ReasonAppMissing, "", "")
	case len(apps) > 1:
		for _, s := range apps {
			a.block(ReasonAppAmbiguous, s.ID, "")
		}
	}
	if len(marked) > 1 || (len(marked) == 1 && len(apps) == 1 && marked[0].ID != apps[0].ID) {
		for _, s := range marked {
			a.block(ReasonIntegration, s.ID, "")
		}
	}
	if len(a.Reasons) > 0 {
		a.State = AdoptBlocked
		return a, nil
	}
	an, app := analytics[0], apps[0]
	a.AnalyticsID, a.AppID = an.ID, app.ID
	if an.DuckDB != nil {
		a.Protocol, a.Storage, a.MountPath = protocolName(an.DuckDB.Handoff), an.DuckDB.Storage, an.DuckDB.MountPath
		a.Volume = volumeAt(an, an.DuckDB.MountPath)
	}
	if an.DuckDB != nil && app.Integration == "evumi" {
		a.State = AdoptIdentified
		return a, nil
	}

	if app.Integration != "evumi" {
		vars, err := rs.ResolveSettings(ctx, os, env.ID, app.ID)
		if err != nil {
			return nil, err
		}
		if !linked(vars["ANALYTICS_URL"], an, env) {
			a.block(ReasonAppNotLinked, app.ID, "ANALYTICS_URL")
		}
		next := *app
		next.Integration = "evumi"
		a.App = &next
		a.Changes = append(a.Changes, ChangeMarkApp)
	}
	if an.DuckDB == nil {
		if err := adoptAnalytics(ctx, os, rs, env, an, app, a); err != nil {
			return nil, err
		}
	}
	a.State = AdoptPending
	if len(a.Reasons) > 0 {
		a.State, a.App, a.Analytics, a.Variables = AdoptBlocked, nil, nil, nil
	}
	return a, nil
}

func protocolName(handoff string) string {
	if handoff == "" {
		return "single"
	}
	if handoff == duckdb.LeaseHandoff {
		return "lease"
	}
	return handoff
}

func volumeAt(s *core.Service, mount string) string {
	for _, v := range s.Volumes {
		if v.MountPath == mount {
			return v.Name
		}
	}
	return ""
}

// linked reports whether the app's ANALYTICS_URL names an.
func linked(raw string, an *core.Service, env *core.Environment) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == an.Slug || slices.Contains(an.ServiceHostnames(*env), host)
}

// adoptAnalytics derives the DuckDB configuration the running analytics uses and checks that
// Berth's variables for it equal the current ones.
func adoptAnalytics(ctx context.Context, os store.OrgStore, rs SettingsResolver, env *core.Environment, an, app *core.Service, a *EvumiAdoption) error {
	state, err := deployState(ctx, os, an, env.ID)
	if err != nil {
		return err
	}
	switch state {
	case deployRunning:
		a.block(ReasonAdoptDeploying, an.ID, "")
	case deployFailed:
		a.block(ReasonNotLive, an.ID, "")
	}
	vars, err := rs.ResolveSettings(ctx, os, env.ID, an.ID)
	if err != nil {
		return err
	}
	if vars["EVUMI_OWNERSHIP"] != "" {
		a.block(ReasonLease, an.ID, "EVUMI_OWNERSHIP")
	}
	if vars["EVUMI_MIGRATION_MODE"] != "" {
		a.block(ReasonMigrationMode, an.ID, "EVUMI_MIGRATION_MODE")
	}
	if vars["EVUMI_HANDOFF_HOST"] != "" {
		a.block(ReasonHandoffHost, an.ID, "EVUMI_HANDOFF_HOST")
	}
	d := &core.DuckDB{}
	dir := vars[duckdb.AnalyticsDataDirKey]
	switch {
	case dir == "":
		a.block(ReasonDataDirUnset, an.ID, duckdb.AnalyticsDataDirKey)
	case !strings.HasPrefix(dir, "/") || path.Clean(dir) == "/" || path.Clean(dir) != strings.TrimSuffix(dir, "/"):
		a.block(ReasonDataDirInvalid, an.ID, duckdb.AnalyticsDataDirKey)
	default:
		d.MountPath = path.Clean(dir)
		if a.Volume = volumeAt(an, d.MountPath); a.Volume == "" {
			// A volume mounted at a subdirectory would hide the files below it.
			code := ReasonNotOnVolume
			for _, v := range an.Volumes {
				if strings.HasPrefix(d.MountPath, strings.TrimSuffix(v.MountPath, "/")+"/") {
					code = ReasonDataDirSubdir
				}
			}
			a.block(code, an.ID, duckdb.AnalyticsDataDirKey)
		}
	}
	a.MountPath = d.MountPath
	// What Evumi uses when a setting is unset (packages/analytics/src/storage.ts).
	cur := map[string]string{
		duckdb.AnalyticsDataDirKey: dir,
		duckdb.StorageKey:          orDefault(vars[duckdb.StorageKey], "local"),
	}
	scoped, err := os.Variables(ctx, env.ID)
	if err != nil {
		return err
	}
	set := func(key string) bool {
		return slices.ContainsFunc(scoped, func(v core.Variable) bool { return v.Key == key && (v.ServiceID == "" || v.ServiceID == an.ID) })
	}
	switch vars[duckdb.StorageKey] {
	case "", "local":
		d.Storage = core.DuckDBStorageLocal
	case "s3":
		d.Storage = core.DuckDBStorageR2
		bucket, endpoint := vars[duckdb.BucketKey], vars[duckdb.EndpointKey]
		prefix := orDefault(vars[duckdb.PrefixKey], "evumi")
		if bucket == "" || endpoint == "" {
			a.block(ReasonS3Incomplete, an.ID, duckdb.BucketKey)
		}
		base, ok := strings.CutSuffix(prefix, "/production")
		if !ok || base == "" {
			// Berth writes below <prefix>/production; any other layout opens an empty database.
			a.block(ReasonS3Prefix, an.ID, duckdb.PrefixKey)
		}
		if vars[duckdb.UseSSLKey] == "false" {
			a.block(ReasonS3Insecure, an.ID, duckdb.UseSSLKey)
		}
		if !set(duckdb.AccessKeyIDKey) || !set(duckdb.SecretAccessKeyKey) {
			a.block(ReasonS3Credentials, an.ID, duckdb.AccessKeyIDKey)
		}
		d.R2 = &core.DuckDBR2{Bucket: bucket, Endpoint: endpoint, Region: orDefault(vars[duckdb.RegionKey], "auto"), Prefix: base}
		cur[duckdb.BucketKey], cur[duckdb.EndpointKey], cur[duckdb.PrefixKey] = bucket, endpoint, prefix
		cur[duckdb.RegionKey], cur[duckdb.UseSSLKey] = vars[duckdb.RegionKey], vars[duckdb.UseSSLKey]
	default:
		a.block(ReasonStorageUnknown, an.ID, duckdb.StorageKey)
	}
	var bootstrap bool
	if vars["EVUMI_HANDOFF"] == "1" {
		d.Handoff = "evumi-v1"
		var err error
		if bootstrap, err = handoffSettings(ctx, os, rs, env, scoped, vars, an, app, a); err != nil {
			return err
		}
	}
	a.Protocol, a.Storage = protocolName(d.Handoff), d.Storage
	if len(a.Reasons) > 0 {
		return nil
	}

	next := *an
	next.Volumes = slices.Clone(an.Volumes)
	next.DuckDB = d
	if d.Handoff == "" && next.VolumeOverlap {
		next.VolumeOverlap = false
		a.Changes = append(a.Changes, ChangeNoOverlap)
	}
	var handoffChanges []string
	if d.Handoff == "evumi-v1" {
		// The deployment settings evumi-v1 needs; none of them moves data.
		if pinned, ok := duckdb.ReleaseDigests[next.Source.Image]; ok && slices.Contains(duckdb.HandoffImages, pinned) {
			next.Source.Image = pinned
			handoffChanges = append(handoffChanges, ChangePinImage)
		}
		if !slices.Contains(duckdb.HandoffImages, next.Source.Image) {
			a.block(ReasonHandoffImage, an.ID, "image")
			return nil
		}
		if next.Health.Path != "/_evumi/ready" {
			next.Health.Path = "/_evumi/ready"
			handoffChanges = append(handoffChanges, ChangeReadyHealth)
		}
		if next.StopGrace < 60 {
			next.StopGrace = 60
			handoffChanges = append(handoffChanges, ChangeStopGrace)
		}
		if bootstrap {
			handoffChanges = append(handoffChanges, ChangeBootstrap)
		}
	}
	if err := duckdb.Normalize(&next); err != nil {
		var ie *duckdb.InvalidError
		if !errors.As(err, &ie) {
			return err
		}
		code := ReasonHandoffRules
		if strings.HasPrefix(ie.Field, "duckdb.r2") {
			code = ReasonS3Settings
		}
		a.block(code, an.ID, ie.Field)
		return nil
	}
	if len(next.Volumes) != len(an.Volumes) {
		a.block(ReasonNotOnVolume, an.ID, duckdb.AnalyticsDataDirKey) // never adds a volume
		return nil
	}
	// The variables the next deployment gets must be the ones it runs with now. Credentials are
	// only checked for presence above; Env needs them non-empty.
	probe := map[string]string{duckdb.AccessKeyIDKey: "set", duckdb.SecretAccessKeyKey: "set"}
	out, _, err := duckdb.Env(next.DuckDB, env, probe)
	if err != nil {
		return err
	}
	delete(out, duckdb.DataDirKey) // Evumi does not read it
	if v, ok := vars[duckdb.DataDirKey]; ok {
		cur[duckdb.DataDirKey] = v
		out[duckdb.DataDirKey] = next.DuckDB.MountPath
	}
	for k := range out {
		if _, ok := cur[k]; !ok {
			cur[k] = "" // a setting Berth would add must already be there
		}
	}
	for _, k := range duckdb.EnvMismatch(out, cur) {
		a.block(ReasonEnvMismatch, an.ID, k)
	}
	if len(a.Reasons) > 0 {
		return nil
	}
	if next.Strategy != an.Strategy && next.Strategy == core.StrategyRecreate {
		a.Changes = append(a.Changes, ChangeRecreate)
	}
	if next.Replicas != an.Replicas {
		a.Changes = append(a.Changes, ChangeOneReplica)
	}
	if next.Stateful != an.Stateful && next.Stateful {
		a.Changes = append(a.Changes, ChangeStatefulSet)
	}
	a.Changes = append(a.Changes, handoffChanges...)
	a.Changes = append(a.Changes, ChangeDuckDB)
	a.Analytics = &next
	if bootstrap {
		a.Variables = map[string]string{"EVUMI_HANDOFF_BOOTSTRAP": "0"}
	}
	return nil
}

// handoffSettings checks the evumi-v1 settings the next deployment needs (deploy/run.go and
// duckdb.ValidateHandoff): project-wide, not overridden by analytics, valid, and seen equally
// by the app, which calls analytics with INTERNAL_API_SECRET. It reports whether
// EVUMI_HANDOFF_BOOTSTRAP is unset everywhere analytics looks, so adoption adds "0".
func handoffSettings(ctx context.Context, os store.OrgStore, rs SettingsResolver, env *core.Environment, scoped []core.Variable, vars map[string]string, an, app *core.Service, a *EvumiAdoption) (bootstrap bool, err error) {
	has := func(key, serviceID string) bool {
		return slices.ContainsFunc(scoped, func(v core.Variable) bool { return v.Key == key && v.ServiceID == serviceID })
	}
	const compat, secret, boot = "EVUMI_HANDOFF_COMPATIBILITY", "INTERNAL_API_SECRET", "EVUMI_HANDOFF_BOOTSTRAP"
	bootstrap = !has(boot, "") && !has(boot, an.ID)
	for _, key := range []string{"EVUMI_HANDOFF", compat, boot, secret} {
		if key == boot && bootstrap {
			continue
		}
		if !has(key, "") || has(key, an.ID) {
			a.block(ReasonHandoffScope, an.ID, key)
		}
	}
	for _, key := range []string{compat, secret} {
		if has(key, app.ID) {
			a.block(ReasonHandoffScope, app.ID, key)
		}
	}
	// Each value against the shared contract, the others held valid, so the reason names it.
	valid := map[string]string{"EVUMI_HANDOFF": "1", compat: "evumi", secret: strings.Repeat("x", 32), boot: "0"}
	for key, value := range map[string]string{compat: vars[compat], boot: orDefault(vars[boot], "0")} {
		probe := maps.Clone(valid)
		probe[key] = value
		if duckdb.ValidateHandoffSettings(probe) != nil {
			a.block(ReasonHandoffSettings, an.ID, key)
		}
	}
	ok, err := rs.SecretAtLeast(ctx, os, env.ID, an.ID, secret, 32)
	if err != nil {
		return false, err
	}
	if !ok {
		a.block(ReasonHandoffSettings, an.ID, secret)
	}
	return bootstrap, nil
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}
