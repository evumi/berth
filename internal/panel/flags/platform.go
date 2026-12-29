// Package flags implements both Berth's platform-level feature flag rollout service (orgs +
// internal platform admins) and project-level feature flag management service (per-environment
// rulesets synced to node agents and Berth Edge).
package flags

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	ff "github.com/evumi/berth/internal/flags"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	MaxOrgPlatformFlags = 100
)

var customPlatformFlagKeyRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

// PlatformCatalogEntry defines a built-in Berth platform feature flag.
// AllowInternal mirrors platform-api's INTERNAL_ACCESS_FLAGS contract: rollout flags may opt
// into internal_access for platform admins, whereas org-bound contractual/isolation flags must
// set AllowInternal=false so they never follow whichever admin is signed in.
type PlatformCatalogEntry struct {
	Key                   string
	Name                  string
	Description           string
	AllowInternal         bool
	DefaultInternalAccess bool
}

// PlatformCatalog lists Berth's built-in platform feature flags.
var PlatformCatalog = []PlatformCatalogEntry{
	{
		Key:                   "experimental-storage-cluster",
		Name:                  "Multi-node VaultS3 Raft cluster",
		Description:           "Experimental multi-node Raft object storage cluster controls.",
		AllowInternal:         true,
		DefaultInternalAccess: false,
	},
	{
		Key:                   "edge-flags-beta",
		Name:                  "Edge streaming & geo flag beta",
		Description:           "Early access to upcoming Berth Edge streaming and geo-aware feature flag capabilities.",
		AllowInternal:         true,
		DefaultInternalAccess: true,
	},
	{
		Key:                   "ai-gateway-preview",
		Name:                  "Project AI Gateway preview",
		Description:           "Early access to managed project-level LLM proxy capabilities.",
		AllowInternal:         true,
		DefaultInternalAccess: false,
	},
	{
		Key:                   "dedicated-build-pool",
		Name:                  "Dedicated build pool entitlement",
		Description:           "Org-only entitlement for isolated build capacity; never inherited by platform admins.",
		AllowInternal:         false,
		DefaultInternalAccess: false,
	},
	{
		Key:                   "zero-retention-logs",
		Name:                  "Zero-retention runtime logs",
		Description:           "Org-only contractual log retention policy; never inherited by platform admins.",
		AllowInternal:         false,
		DefaultInternalAccess: false,
	},
}

func catalogByKey(key string) (PlatformCatalogEntry, bool) {
	for _, c := range PlatformCatalog {
		if c.Key == key {
			return c, true
		}
	}
	return PlatformCatalogEntry{}, false
}

// PlatformFlagView is the full API representation of one platform feature flag.
type PlatformFlagView struct {
	Key             string                     `json:"key"`
	Name            string                     `json:"name"`
	Description     string                     `json:"description"`
	Status          ff.Status                  `json:"status"`
	Percentage      float64                    `json:"percentage"`
	Variants        map[string]int             `json:"variants,omitempty"`
	Payloads        map[string]json.RawMessage `json:"payloads,omitempty"`
	Salt            string                     `json:"salt"`
	AllowInternal   bool                       `json:"allow_internal"`
	InternalAccess  *bool                      `json:"internal_access"`
	InternalVariant string                     `json:"internal_variant,omitempty"`
	HoldoutRequired bool                       `json:"holdout_required"`
	Rules           []ff.Rule                  `json:"rules,omitempty"`
	IsCatalog       bool                       `json:"is_catalog"`
	OrgCount        int                        `json:"org_count"`
	UpdatedAt       time.Time                  `json:"updated_at,omitempty"`
	UpdatedBy       string                     `json:"updated_by,omitempty"`
}

// PlatformFlagInput creates or updates a platform feature flag.
type PlatformFlagInput struct {
	Key             string                     `json:"key,omitempty"`
	Name            *string                    `json:"name,omitempty"`
	Description     *string                    `json:"description,omitempty"`
	Status          *ff.Status                 `json:"status,omitempty"`
	Percentage      *float64                   `json:"percentage,omitempty"`
	Variants        map[string]int             `json:"variants,omitempty"`
	HasVariants     bool                       `json:"-"`
	Payloads        map[string]json.RawMessage `json:"payloads,omitempty"`
	HasPayloads     bool                       `json:"-"`
	AllowInternal   *bool                      `json:"allow_internal,omitempty"`
	InternalAccess  *bool                      `json:"internal_access,omitempty"`
	InternalVariant *string                    `json:"internal_variant,omitempty"`
	HoldoutRequired *bool                      `json:"holdout_required,omitempty"`
	Rules           []ff.Rule                  `json:"rules,omitempty"`
	HasRules        bool                       `json:"-"`
	RotateSalt      bool                       `json:"rotate_salt,omitempty"`
}

// OrgFlagAssignment is one explicit flag granted to an org.
type OrgFlagAssignment struct {
	Key     string `json:"key"`
	Variant string `json:"variant,omitempty"`
}

// OrgPlatformFlagsView describes an org's explicit and effective platform feature flags.
type OrgPlatformFlagsView struct {
	OrgID          string               `json:"org_id"`
	OrgSlug        string               `json:"org_slug,omitempty"`
	OrgName        string               `json:"org_name,omitempty"`
	ExplicitFlags  []OrgFlagAssignment  `json:"explicit_flags"`
	FeatureFlags   []string             `json:"feature_flags"`
	EffectiveFlags map[string]ff.Result `json:"effective_flags"`
}

// PlatformService manages Berth's own platform-wide feature flags across organizations.
type PlatformService struct {
	Store store.Store
	Now   func() time.Time

	cacheMu     sync.RWMutex
	cacheGen    uint64 // counts invalidations
	cachedFlags []store.PlatformFeatureFlag
	cachedAt    time.Time
	cachedValid bool
}

// platformFlagsCacheTTL is also how long another panel replica may answer with the old flags:
// invalidation reaches only this process.
const platformFlagsCacheTTL = 5 * time.Second

// invalidatePlatformFlags must run after the change is committed; before that, a concurrent
// reader would cache the old rows again.
func (s *PlatformService) invalidatePlatformFlags() {
	s.cacheMu.Lock()
	s.cacheGen++
	s.cachedValid = false
	s.cachedFlags = nil
	s.cacheMu.Unlock()
}

func (s *PlatformService) platformFlags(ctx context.Context) ([]store.PlatformFeatureFlag, error) {
	now := s.now()
	s.cacheMu.RLock()
	if s.cachedValid && now.Sub(s.cachedAt) < platformFlagsCacheTTL {
		out := s.cachedFlags
		s.cacheMu.RUnlock()
		return out, nil
	}
	gen := s.cacheGen
	s.cacheMu.RUnlock()

	stored, err := s.Store.System().PlatformFeatureFlags(ctx)
	if err != nil {
		return nil, err
	}
	s.cacheMu.Lock()
	if s.cacheGen == gen { // else these rows may predate a change
		s.cachedFlags = stored
		s.cachedAt = now
		s.cachedValid = true
	}
	s.cacheMu.Unlock()
	return stored, nil
}

func (s *PlatformService) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *PlatformService) decodeStored(pf store.PlatformFeatureFlag) (ff.Flag, bool, bool) {
	f := ff.Flag{
		Key:             pf.Key,
		Name:            pf.Name,
		Description:     pf.Description,
		Status:          ff.Status(pf.Status),
		Percentage:      float64(pf.PercentageBps) / 100.0,
		Salt:            pf.Salt,
		InternalVariant: pf.InternalVariant,
		HoldoutRequired: pf.HoldoutRequired,
		UpdatedAt:       pf.UpdatedAt,
		UpdatedBy:       pf.UpdatedBy,
	}
	if f.Status == "" {
		f.Status = ff.StatusRunning
	}
	if pf.VariantsJSON != "" && pf.VariantsJSON != "{}" {
		_ = json.Unmarshal([]byte(pf.VariantsJSON), &f.Variants)
	}
	if pf.PayloadsJSON != "" && pf.PayloadsJSON != "{}" {
		_ = json.Unmarshal([]byte(pf.PayloadsJSON), &f.Payloads)
	}
	if pf.RulesJSON != "" && pf.RulesJSON != "[]" {
		_ = json.Unmarshal([]byte(pf.RulesJSON), &f.Rules)
	}
	return ff.NormalizeFlag(f), pf.AllowInternal, pf.InternalAccess
}

func defaultCatalogFlag(c PlatformCatalogEntry) (ff.Flag, bool, bool) {
	iv := ""
	if c.AllowInternal && c.DefaultInternalAccess {
		iv = "treatment"
	}
	return ff.Flag{
		Key:             c.Key,
		Name:            c.Name,
		Description:     c.Description,
		Status:          ff.StatusRunning,
		Percentage:      0,
		Salt:            "berth_catalog_" + c.Key,
		InternalVariant: iv,
	}, c.AllowInternal, c.DefaultInternalAccess
}

func toView(f ff.Flag, allowInternal, internalAccess, isCatalog bool, orgCount int) PlatformFlagView {
	var ia *bool
	if allowInternal {
		b := internalAccess
		ia = &b
	}
	return PlatformFlagView{
		Key:             f.Key,
		Name:            f.Name,
		Description:     f.Description,
		Status:          f.Status,
		Percentage:      f.Percentage,
		Variants:        f.Variants,
		Payloads:        f.Payloads,
		Salt:            f.Salt,
		AllowInternal:   allowInternal,
		InternalAccess:  ia,
		InternalVariant: f.InternalVariant,
		HoldoutRequired: f.HoldoutRequired,
		Rules:           f.Rules,
		IsCatalog:       isCatalog,
		OrgCount:        orgCount,
		UpdatedAt:       f.UpdatedAt,
		UpdatedBy:       f.UpdatedBy,
	}
}

// Summary lists all catalog, DB-defined, and org-assigned custom platform feature flags.
func (s *PlatformService) Summary(ctx context.Context) ([]PlatformFlagView, error) {
	stored, err := s.Store.System().PlatformFeatureFlags(ctx)
	if err != nil {
		return nil, err
	}
	counts, err := s.Store.System().CountOrgFeatureFlags(ctx)
	if err != nil {
		return nil, err
	}
	byKey := make(map[string]PlatformFlagView, len(PlatformCatalog)+len(stored)+len(counts))
	for _, c := range PlatformCatalog {
		f, ai, ia := defaultCatalogFlag(c)
		byKey[c.Key] = toView(f, ai, ia, true, counts[c.Key])
	}
	for _, pf := range stored {
		f, ai, ia := s.decodeStored(pf)
		_, isCat := catalogByKey(pf.Key)
		byKey[pf.Key] = toView(f, ai, ia, isCat, counts[pf.Key])
	}
	// Custom slugs assigned directly to orgs without a platform_feature_flags row.
	for k, n := range counts {
		if _, ok := byKey[k]; ok {
			continue
		}
		byKey[k] = PlatformFlagView{
			Key:        k,
			Name:       k,
			Status:     ff.StatusRunning,
			Percentage: 0,
			IsCatalog:  false,
			OrgCount:   n,
		}
	}
	out := make([]PlatformFlagView, 0, len(byKey))
	for _, v := range byKey {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// Get returns a single platform feature flag and its explicit org assignments.
func (s *PlatformService) Get(ctx context.Context, key string) (*PlatformFlagView, []store.OrgFeatureFlagWithOrg, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, nil, &ff.FieldError{Field: "key", Message: "flag key is required"}
	}
	orgs, err := s.Store.System().ListOrgFeatureFlagsByKey(ctx, key, 200, 0)
	if err != nil {
		return nil, nil, err
	}
	counts, err := s.Store.System().CountOrgFeatureFlags(ctx)
	if err != nil {
		return nil, nil, err
	}
	orgCount := counts[key]
	if orgCount < len(orgs) {
		orgCount = len(orgs)
	}
	pf, err := s.Store.System().PlatformFeatureFlag(ctx, key)
	if err == nil {
		f, ai, ia := s.decodeStored(*pf)
		_, isCat := catalogByKey(key)
		v := toView(f, ai, ia, isCat, orgCount)
		return &v, orgs, nil
	}
	if !errors.Is(err, core.ErrNotFound) {
		return nil, nil, err
	}
	if c, ok := catalogByKey(key); ok {
		f, ai, ia := defaultCatalogFlag(c)
		v := toView(f, ai, ia, true, orgCount)
		return &v, orgs, nil
	}
	if orgCount > 0 {
		v := PlatformFlagView{
			Key:        key,
			Name:       key,
			Status:     ff.StatusRunning,
			Percentage: 0,
			OrgCount:   orgCount,
		}
		return &v, orgs, nil
	}
	return nil, nil, core.ErrNotFound
}

// Create defines a new custom platform feature flag.
func (s *PlatformService) Create(ctx context.Context, in PlatformFlagInput, actorID string) (*PlatformFlagView, error) {
	key := strings.TrimSpace(in.Key)
	if key == "" {
		return nil, &ff.FieldError{Field: "key", Message: "key is required"}
	}
	if _, isCat := catalogByKey(key); isCat {
		return nil, fmt.Errorf("platform feature flag %q already exists in catalog: %w", key, core.ErrConflict)
	}
	var out *PlatformFlagView
	err := s.Store.Tx(ctx, func(st store.Store) error {
		sys := st.System()
		if _, err := sys.PlatformFeatureFlag(ctx, key); err == nil {
			return fmt.Errorf("platform feature flag %q already exists: %w", key, core.ErrConflict)
		} else if !errors.Is(err, core.ErrNotFound) {
			return err
		}
		f := ff.Flag{
			Key:        key,
			Name:       key,
			Status:     ff.StatusRunning,
			Percentage: 0,
			Salt:       ff.NewSalt(),
		}
		v, err := s.savePlatformFlagTx(ctx, sys, nil, f, false, false, in, false, actorID)
		if err != nil {
			return err
		}
		out = v
		return nil
	})
	s.invalidatePlatformFlags()
	return out, err
}

// Update modifies an existing catalog or custom platform feature flag.
func (s *PlatformService) Update(ctx context.Context, key string, in PlatformFlagInput, actorID string) (*PlatformFlagView, error) {
	key = strings.TrimSpace(key)
	var out *PlatformFlagView
	err := s.Store.Tx(ctx, func(st store.Store) error {
		sys := st.System()
		var prevFlag *ff.Flag
		var curFlag ff.Flag
		var allowInternal, internalAccess bool
		isCat := false

		pf, err := sys.PlatformFeatureFlag(ctx, key)
		if err == nil {
			curFlag, allowInternal, internalAccess = s.decodeStored(*pf)
			cp := curFlag
			prevFlag = &cp
			_, isCat = catalogByKey(key)
		} else if errors.Is(err, core.ErrNotFound) {
			if c, ok := catalogByKey(key); ok {
				curFlag, allowInternal, internalAccess = defaultCatalogFlag(c)
				isCat = true
			} else {
				// Promote an org-only custom slug if any org carries it; else 404.
				orgs, oerr := sys.ListOrgFeatureFlagsByKey(ctx, key, 1, 0)
				if oerr != nil {
					return oerr
				}
				if len(orgs) == 0 {
					return core.ErrNotFound
				}
				curFlag = ff.Flag{Key: key, Name: key, Status: ff.StatusRunning, Salt: ff.NewSalt()}
			}
		} else {
			return err
		}
		v, err := s.savePlatformFlagTx(ctx, sys, prevFlag, curFlag, allowInternal, internalAccess, in, isCat, actorID)
		if err != nil {
			return err
		}
		out = v
		return nil
	})
	s.invalidatePlatformFlags()
	return out, err
}

func (s *PlatformService) savePlatformFlagTx(ctx context.Context, sys store.SystemStore, prev *ff.Flag, cur ff.Flag, allowInternal, internalAccess bool, in PlatformFlagInput, isCat bool, actorID string) (*PlatformFlagView, error) {
	if in.Name != nil {
		cur.Name = *in.Name
	}
	if in.Description != nil {
		cur.Description = *in.Description
	}
	if in.Status != nil {
		cur.Status = *in.Status
	}
	if in.Percentage != nil {
		cur.Percentage = *in.Percentage
	}
	if in.HasVariants {
		cur.Variants = in.Variants
	}
	if in.HasPayloads {
		cur.Payloads = in.Payloads
	}
	if in.HasRules {
		cur.Rules = in.Rules
	}
	if in.HoldoutRequired != nil {
		cur.HoldoutRequired = *in.HoldoutRequired
	}
	if in.AllowInternal != nil {
		if isCat {
			// Built-in catalog flags fix whether they permit internal_access (e.g. contractual flags never do).
			if c, ok := catalogByKey(cur.Key); ok && *in.AllowInternal != c.AllowInternal {
				return nil, &ff.FieldError{Field: "allow_internal", Message: "allow_internal is fixed for built-in catalog flags"}
			}
		} else {
			allowInternal = *in.AllowInternal
		}
	}
	if in.InternalAccess != nil && !*in.InternalAccess && in.InternalVariant != nil && strings.TrimSpace(*in.InternalVariant) != "" {
		return nil, &ff.FieldError{Field: "internal_variant", Message: "internal_variant cannot be set when internal_access is false"}
	}
	if in.InternalAccess != nil {
		if !allowInternal && *in.InternalAccess {
			return nil, &ff.FieldError{Field: "internal_access", Message: cur.Key + " does not take internal access"}
		}
		internalAccess = *in.InternalAccess
	}
	if in.InternalVariant != nil {
		if !allowInternal && strings.TrimSpace(*in.InternalVariant) != "" {
			return nil, &ff.FieldError{Field: "internal_variant", Message: cur.Key + " does not take internal access"}
		}
		cur.InternalVariant = strings.TrimSpace(*in.InternalVariant)
		if cur.InternalVariant != "" {
			internalAccess = true
		} else if in.InternalAccess == nil {
			internalAccess = false
		}
	}
	if !allowInternal {
		internalAccess = false
		cur.InternalVariant = ""
	} else if !internalAccess {
		cur.InternalVariant = ""
	} else if cur.InternalVariant == "" || (in.InternalVariant == nil && !ff.AllowedVariants(cur)[cur.InternalVariant]) {
		// Automatically keep internal_variant valid when switching between binary and multi-arm.
		cur.InternalVariant = ff.WinnerVariant(cur)
	}
	if in.RotateSalt {
		cur.Salt = ff.NewSalt()
	}
	if cur.Salt == "" {
		cur.Salt = ff.NewSalt()
	}

	cur = ff.NormalizeFlag(cur)
	if err := ff.ValidateFlag(cur); err != nil {
		return nil, err
	}
	if prev != nil {
		if err := ff.ValidateTransition(prev, cur); err != nil {
			return nil, err
		}
	}

	vJSON, err := json.Marshal(cur.Variants)
	if err != nil {
		return nil, err
	}
	if string(vJSON) == "null" {
		vJSON = []byte("{}")
	}
	pJSON, err := json.Marshal(cur.Payloads)
	if err != nil {
		return nil, err
	}
	if string(pJSON) == "null" {
		pJSON = []byte("{}")
	}
	rJSON, err := json.Marshal(cur.Rules)
	if err != nil {
		return nil, err
	}
	if string(rJSON) == "null" {
		rJSON = []byte("[]")
	}
	at := s.now()
	row := &store.PlatformFeatureFlag{
		Key:             cur.Key,
		Name:            cur.Name,
		Description:     cur.Description,
		Status:          string(cur.Status),
		PercentageBps:   int(math.Round(cur.Percentage * 100)),
		VariantsJSON:    string(vJSON),
		PayloadsJSON:    string(pJSON),
		Salt:            cur.Salt,
		AllowInternal:   allowInternal,
		InternalAccess:  internalAccess,
		InternalVariant: cur.InternalVariant,
		HoldoutRequired: cur.HoldoutRequired,
		RulesJSON:       string(rJSON),
		UpdatedAt:       at,
		UpdatedBy:       actorID,
	}
	if err := sys.PutPlatformFeatureFlag(ctx, row); err != nil {
		return nil, err
	}
	// If variants changed, normalize any existing org overrides whose variant is no longer valid
	// so subsequent unrelated org flag edits never fail with 422.
	if in.HasVariants {
		allowed := ff.AllowedVariants(cur)
		winner := ff.WinnerVariant(cur)
		for offset := 0; ; offset += 200 {
			batch, err := sys.ListOrgFeatureFlagsByKey(ctx, cur.Key, 200, offset)
			if err != nil {
				return nil, err
			}
			for _, o := range batch {
				if !allowed[o.Variant] {
					nextVar := winner
					if o.Variant == "control" {
						nextVar = "control"
					}
					if err := sys.SetOrgFeatureFlag(ctx, store.OrgFeatureFlag{
						OrgID:     o.OrgID,
						Key:       cur.Key,
						Variant:   nextVar,
						UpdatedAt: at,
						UpdatedBy: actorID,
					}); err != nil {
						return nil, err
					}
				}
			}
			if len(batch) < 200 {
				break
			}
		}
	}
	counts, err := sys.CountOrgFeatureFlags(ctx)
	if err != nil {
		return nil, err
	}
	cur.UpdatedAt = row.UpdatedAt
	cur.UpdatedBy = actorID
	v := toView(cur, allowInternal, internalAccess, isCat, counts[cur.Key])
	return &v, nil
}

// SetInternalAccess toggles internal_access on a platform flag (mirrors platform-api's
// PUT /admin/features/{feature}/internal-access).
func (s *PlatformService) SetInternalAccess(ctx context.Context, key string, enabled bool, actorID string) (*PlatformFlagView, error) {
	return s.Update(ctx, key, PlatformFlagInput{InternalAccess: &enabled}, actorID)
}

// Delete removes a custom platform feature flag definition and its org assignments atomically.
// Catalog flags and running holdout flags cannot be deleted.
func (s *PlatformService) Delete(ctx context.Context, key string) error {
	key = strings.TrimSpace(key)
	if _, isCat := catalogByKey(key); isCat {
		return &ff.FieldError{Field: "key", Message: "built-in catalog flags cannot be deleted; set status to off instead"}
	}
	err := s.Store.Tx(ctx, func(st store.Store) error {
		sys := st.System()
		pf, err := sys.PlatformFeatureFlag(ctx, key)
		if err != nil {
			return err
		}
		if pf.HoldoutRequired && pf.Status == string(ff.StatusRunning) {
			return &ff.FieldError{Field: "holdout_required", Message: "a running holdout_required flag cannot be deleted"}
		}
		if err := sys.DeletePlatformFeatureFlag(ctx, key); err != nil {
			return err
		}
		return nil
	})
	s.invalidatePlatformFlags()
	return err
}

// ListFlagOrgs returns paginated org assignments for one platform flag.
func (s *PlatformService) ListFlagOrgs(ctx context.Context, key string, limit, offset int) ([]store.OrgFeatureFlagWithOrg, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, &ff.FieldError{Field: "key", Message: "flag key is required"}
	}
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	return s.Store.System().ListOrgFeatureFlagsByKey(ctx, key, limit, offset)
}

// GetOrgFlags returns explicit and effective platform feature flags for orgID.
func (s *PlatformService) GetOrgFlags(ctx context.Context, orgID string, isInternal bool) (*OrgPlatformFlagsView, error) {
	explicit, err := s.Store.System().OrgFeatureFlagsByOrg(ctx, orgID)
	if err != nil {
		return nil, err
	}
	eff, enabled, err := s.Effective(ctx, orgID, isInternal)
	if err != nil {
		return nil, err
	}
	out := &OrgPlatformFlagsView{
		OrgID:          orgID,
		ExplicitFlags:  make([]OrgFlagAssignment, 0, len(explicit)),
		FeatureFlags:   enabled,
		EffectiveFlags: eff,
	}
	for _, f := range explicit {
		out.ExplicitFlags = append(out.ExplicitFlags, OrgFlagAssignment{Key: f.Key, Variant: f.Variant})
	}
	if org, err := s.Store.Org(orgID).Get(ctx); err == nil {
		out.OrgSlug = org.Slug
		out.OrgName = org.Name
	}
	return out, nil
}

// ReplaceOrgFlags updates an org's explicit platform feature flags (deduped, capped at 100,
// accepting both managed/defined flags and arbitrary custom backend slugs).
func (s *PlatformService) ReplaceOrgFlags(ctx context.Context, orgID string, assignments []OrgFlagAssignment, actorID string) (*OrgPlatformFlagsView, error) {
	if len(assignments) > MaxOrgPlatformFlags {
		return nil, &ff.FieldError{Field: "flags", Message: fmt.Sprintf("at most %d flags are allowed per org", MaxOrgPlatformFlags)}
	}
	err := s.Store.Tx(ctx, func(st store.Store) error {
		sys := st.System()
		storedAll, err := sys.PlatformFeatureFlags(ctx)
		if err != nil {
			return err
		}
		existingOrg, err := sys.OrgFeatureFlagsByOrg(ctx, orgID)
		if err != nil {
			return err
		}
		prevByKey := make(map[string]string, len(existingOrg))
		for _, ef := range existingOrg {
			prevByKey[ef.Key] = ef.Variant
		}

		defined := map[string]ff.Flag{}
		for _, c := range PlatformCatalog {
			f, _, _ := defaultCatalogFlag(c)
			defined[c.Key] = f
		}
		for _, pf := range storedAll {
			f, _, _ := s.decodeStored(pf)
			defined[pf.Key] = f
		}

		at := s.now()
		seen := map[string]bool{}
		nextByKey := map[string]string{}
		rows := make([]store.OrgFeatureFlag, 0, len(assignments))
		for _, a := range assignments {
			k := strings.TrimSpace(a.Key)
			if k == "" || seen[k] {
				continue
			}
			if !customPlatformFlagKeyRE.MatchString(k) || ff.ReservedFlagKey(k) {
				return &ff.FieldError{Field: "flags", Message: fmt.Sprintf("invalid flag key %q", k)}
			}
			v := strings.TrimSpace(a.Variant)
			if v == "" {
				v = "treatment"
			}
			if def, ok := defined[k]; ok {
				if !ff.AllowedVariants(def)[v] {
					return &ff.FieldError{Field: "flags", Message: fmt.Sprintf("invalid variant %q for flag %q", v, k)}
				}
			} else if len(v) > 50 {
				return &ff.FieldError{Field: "flags", Message: fmt.Sprintf("variant %q too long", v)}
			}
			seen[k] = true
			nextByKey[k] = v
			rows = append(rows, store.OrgFeatureFlag{
				OrgID:     orgID,
				Key:       k,
				Variant:   v,
				UpdatedAt: at,
				UpdatedBy: actorID,
			})
		}

		// Holdout guardrail: running holdout_required platform flags forbid mutating org overrides.
		for k, def := range defined {
			if def.HoldoutRequired && def.Status == ff.StatusRunning {
				prevV, hadPrev := prevByKey[k]
				nextV, hasNext := nextByKey[k]
				if hadPrev != hasNext || prevV != nextV {
					return &ff.FieldError{Field: "flags", Message: fmt.Sprintf("cannot modify org assignment for running holdout_required flag %q", k)}
				}
			}
		}

		return sys.ReplaceOrgFeatureFlags(ctx, orgID, rows)
	})
	if err != nil {
		return nil, err
	}
	return s.GetOrgFlags(ctx, orgID, false)
}

// Effective evaluates all platform feature flags for (orgID, isInternal).
// It returns both the full result map and the sorted slice of enabled flag keys.
func (s *PlatformService) Effective(ctx context.Context, orgID string, isInternal bool) (map[string]ff.Result, []string, error) {
	return s.EffectiveWithAttrs(ctx, orgID, isInternal, nil)
}

// EffectiveWithAttrs evaluates all platform feature flags for (orgID, isInternal, attrs).
func (s *PlatformService) EffectiveWithAttrs(ctx context.Context, orgID string, isInternal bool, attrs map[string]string) (map[string]ff.Result, []string, error) {
	stored, err := s.platformFlags(ctx)
	if err != nil {
		return nil, nil, err
	}
	orgFlags, err := s.Store.Org(orgID).OrgFeatureFlags(ctx)
	if err != nil {
		return nil, nil, err
	}
	explicit := make(map[string]string, len(orgFlags))
	for _, f := range orgFlags {
		explicit[f.Key] = f.Variant
	}

	type entry struct {
		flag          ff.Flag
		allowInternal bool
		internalOn    bool
	}
	all := make(map[string]entry, len(PlatformCatalog)+len(stored))
	for _, c := range PlatformCatalog {
		f, ai, ia := defaultCatalogFlag(c)
		all[c.Key] = entry{flag: f, allowInternal: ai, internalOn: ia}
	}
	for _, pf := range stored {
		f, ai, ia := s.decodeStored(pf)
		all[pf.Key] = entry{flag: f, allowInternal: ai, internalOn: ia}
	}

	evalAttrs := make(map[string]string, len(attrs)+2)
	for k, v := range attrs {
		evalAttrs[k] = v
	}
	evalAttrs["org_id"] = orgID
	if evalAttrs["org_slug"] == "" {
		if org, err := s.Store.Org(orgID).Get(ctx); err == nil {
			evalAttrs["org_slug"] = org.Slug
		}
	}

	results := make(map[string]ff.Result, len(all)+len(explicit))
	var enabled []string

	for key, e := range all {
		f := e.flag
		if ov, ok := explicit[key]; ok {
			f.Overrides = map[string]string{orgID: ov}
		}
		if !e.allowInternal || !e.internalOn {
			f.InternalVariant = ""
		}
		res := ff.Evaluate(f, ff.EvalContext{
			Subject:    orgID,
			Internal:   isInternal && e.allowInternal && e.internalOn,
			Attributes: evalAttrs,
		})
		results[key] = res
		if res.Enabled {
			enabled = append(enabled, key)
		}
	}
	// Custom org-assigned slugs not registered in platform_feature_flags or catalog.
	for key, variant := range explicit {
		if _, ok := all[key]; ok {
			continue
		}
		if variant == "" {
			variant = "treatment"
		}
		en := variant != "control"
		val := json.RawMessage("true")
		if !en {
			val = json.RawMessage("false")
		} else if variant != "treatment" {
			val, _ = json.Marshal(variant)
		}
		results[key] = ff.Result{
			Key:     key,
			Enabled: en,
			Variant: variant,
			Value:   val,
			Reason:  ff.ReasonOverride,
		}
		if en {
			enabled = append(enabled, key)
		}
	}
	slices.Sort(enabled)
	return results, enabled, nil
}

// IsEnabled reports whether platform flag key is enabled for (orgID, isInternal).
func (s *PlatformService) IsEnabled(ctx context.Context, orgID string, isInternal bool, key string) (bool, error) {
	res, _, err := s.Effective(ctx, orgID, isInternal)
	if err != nil {
		return false, err
	}
	return res[key].Enabled, nil
}

// Evaluate simulates a single platform flag for (orgID, isInternal, attrs).
func (s *PlatformService) Evaluate(ctx context.Context, key, orgID string, isInternal bool, attrs map[string]string) (*ff.Result, error) {
	key = strings.TrimSpace(key)
	orgID = strings.TrimSpace(orgID)
	if key == "" {
		return nil, &ff.FieldError{Field: "key", Message: "flag key is required"}
	}
	if orgID == "" {
		return nil, &ff.FieldError{Field: "org_id", Message: "org_id is required"}
	}
	if _, err := s.Store.Org(orgID).Get(ctx); err != nil {
		return nil, err
	}
	res, _, err := s.EffectiveWithAttrs(ctx, orgID, isInternal, attrs)
	if err != nil {
		return nil, err
	}
	if r, ok := res[key]; ok {
		return &r, nil
	}
	return &ff.Result{
		Key:     key,
		Enabled: false,
		Variant: "control",
		Value:   json.RawMessage("false"),
		Reason:  ff.ReasonNotFound,
	}, nil
}
