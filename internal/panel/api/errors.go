package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/alerts"
	"github.com/evumi/berth/internal/panel/analytics"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/cloudprov"
	"github.com/evumi/berth/internal/panel/cron"
	"github.com/evumi/berth/internal/panel/demo"
	"github.com/evumi/berth/internal/panel/logdrains"
	"github.com/evumi/berth/internal/panel/machines"
	"github.com/evumi/berth/internal/panel/meshadmin"
	"github.com/evumi/berth/internal/panel/nodecleanup"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/objectstorage"
	"github.com/evumi/berth/internal/panel/otel"
	"github.com/evumi/berth/internal/panel/paneldomain"
	"github.com/evumi/berth/internal/panel/placement"
	quotapkg "github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/runtimelogs"
	"github.com/evumi/berth/internal/panel/sandboxes"
	"github.com/evumi/berth/internal/panel/sso"
	"github.com/evumi/berth/internal/panel/staticstore"
	"github.com/evumi/berth/internal/panel/statuspage"
	"github.com/evumi/berth/internal/panel/templates"
	"github.com/evumi/berth/internal/panel/uptime"
	"github.com/evumi/berth/internal/panel/waf"
)

type staticConflict struct {
	LiveID      string    `json:"live_deployment_id"`
	LiveTrigger string    `json:"live_trigger"`
	LiveAt      time.Time `json:"live_at,omitzero"`
}

// Error carries a client-safe validation or state error. Internal errors
// are mapped to generic messages so their details never reach the client.
type Error struct {
	StaticConflict *staticConflict
	Status         int
	Code           string
	Message        string
	Field          string
	// RequiredScope is the OAuth scope a bearer token lacked (403 only).
	RequiredScope string
	// Candidates lists the ambiguous DNS provider ids for codeAmbiguousProvider, so the client
	// can offer them to the caller instead of guessing.
	Candidates []string
	// Conflicts lists why a deployment region change needs a data migration, for
	// codeDataMigrationRequired.
	Conflicts []placement.Conflict
	// BlockProblems is set for codeIPBlockConfirm and codeIPBlockRefused.
	BlockProblems []waf.BlockProblem
	// Reason is why the mesh's manager refused, as a code the page can translate.
	Reason *meshadmin.Reason
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Error codes beyond docs/API.md's list: rate_limited (429), unavailable (503),
// not_implemented (501), too_large (413).
const (
	codeNotFound       = "not_found"
	codeConflict       = "conflict"
	codeInvalid        = "invalid"
	codeForbidden      = "forbidden"
	codeUnauthorized   = "unauthorized"
	codeQuota          = "quota_exceeded"
	codeInternal       = "internal"
	codeRateLimited    = "rate_limited"
	codeUnavailable    = "unavailable"
	codeNotImplemented = "not_implemented"
	codeTooLarge       = "too_large"
	// demo_limit: a sandbox request above demo mode's limits (422), or a sandbox feature demo
	// mode turns off (403).
	codeDemoLimit = "demo_limit"
	// DNS provider / certificate scope errors (docs/DNS-PROVIDERS-AND-DB-TLS.md §5).
	codeNoProviderForZone  = "no_provider_for_zone"
	codeAmbiguousProvider  = "ambiguous_provider"
	codeSharedNameNotOwned = "shared_name_not_owned"
	// Deleting a DNS provider that certificates still renew through (409). provider_in_use is
	// solved by naming a replacement; provider_shared_in_use is not, organizations use it.
	codeProviderInUse       = "provider_in_use"
	codeProviderSharedInUse = "provider_shared_in_use"
	codeCertificatePending  = "certificate_pending"
	codePubliclyTrusted     = "publicly_trusted"
	// reauth_required (403): the session must re-authenticate (password or passkey) before
	// changing account credentials (docs/API.md "Account security").
	codeReauthRequired = "reauth_required"
	// data_migration_required (409): a deployment region change would leave node-local data
	// outside the selected regions (docs/API.md "Deployment regions"); carries conflicts.
	codeDataMigrationRequired = "data_migration_required"
	codeServicePaused         = "service_paused"
	// An IP block that needs a second look (409): confirm with the same request, or not at all.
	codeIPBlockConfirm = "ip_block_confirm"
	codeIPBlockRefused = "ip_block_refused"
	// Sign-in by emailed code (docs/API.md "Sign-in"): email_code_unavailable (409) when mail
	// is not configured, bad_code (401) for a wrong, expired or exhausted code.
	codeEmailCodeUnavailable = "email_code_unavailable"
	codeBadCode              = "bad_code"
)

func invalid(field, msg string) error {
	return &Error{Status: http.StatusUnprocessableEntity, Code: codeInvalid, Message: msg, Field: field}
}

func conflict(msg string) error {
	return &Error{Status: http.StatusConflict, Code: codeConflict, Message: msg}
}

// errServicePaused (409): nothing is deployed, scaled or run for a paused service
// (docs/API.md "Pause and resume").
var errServicePaused = &Error{Status: http.StatusConflict, Code: codeServicePaused, Message: "the service is paused; resume it first"}

func notFound(what string) error {
	return &Error{Status: http.StatusNotFound, Code: codeNotFound, Message: what + " not found"}
}

func forbidden(msg string) error {
	return &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: msg}
}

func quota(msg string) error {
	return &Error{Status: http.StatusTooManyRequests, Code: codeQuota, Message: msg}
}

func unavailable(what string) error {
	return &Error{Status: http.StatusServiceUnavailable, Code: codeUnavailable, Message: what + " is not available"}
}

var errNotImplemented = &Error{Status: http.StatusNotImplemented, Code: codeNotImplemented, Message: "not implemented yet"}

// mapError turns any error into the wire error. It is the only place statuses are chosen.
func mapError(err error) *Error {
	if e, ok := errors.AsType[*Error](err); ok {
		return e
	}
	var mbe *http.MaxBytesError
	var ce *capabilities.Error
	var cre *cron.Error
	var ose *objectstorage.Error
	var pin *paneldomain.InputError
	var pst *paneldomain.ErrState
	var nci *nodecleanup.InputError
	var oie *oauth.InputError
	var npz certs.ErrNoProviderForZone
	var amb certs.ErrAmbiguousProvider
	var sno certs.ErrSharedNameNotOwned
	var piu certs.ErrProviderInUse
	var ee *analytics.EnrollError
	var aie *alerts.InputError
	var uie *uptime.InputError
	var spie *statuspage.InputError
	var ssoIn *sso.ErrInvalid
	var lde *logdrains.InputError
	var otele *otel.InputError
	var rle *runtimelogs.InputError
	var ssie *staticstore.InputError
	var mig *placement.MigrationError
	var rge *core.RegionError
	var sbxIn *sandboxes.InputError
	var sbxSt *sandboxes.StateError
	var sbxUnavail *sandboxes.UnavailableError
	var qe *quotapkg.Error
	var de *demo.InputError
	switch {
	case errors.As(err, &de):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeInvalid, Message: de.Message, Field: de.Field}
	case errors.Is(err, demo.ErrDisabled):
		return &Error{Status: http.StatusConflict, Code: codeConflict, Message: "demo mode is disabled"}
	case errors.Is(err, demo.ErrNotSetup):
		return &Error{Status: http.StatusConflict, Code: codeConflict, Message: "complete panel setup before initializing demo mode"}
	case errors.As(err, &sbxIn):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeInvalid, Message: sbxIn.Message, Field: sbxIn.Field}
	case errors.As(err, &sbxSt):
		return &Error{Status: http.StatusConflict, Code: codeConflict, Message: sbxSt.Message}
	case errors.As(err, &sbxUnavail):
		msg := sbxUnavail.Message
		if msg == "" {
			msg = "sandboxes are not available"
		}
		return &Error{Status: http.StatusServiceUnavailable, Code: codeUnavailable, Message: msg}
	case errors.As(err, &qe):
		return &Error{Status: http.StatusTooManyRequests, Code: codeQuota, Message: qe.Msg}
	case errors.As(err, &ssie):
		code := codeInvalid
		if ssie.Code != "" {
			code = ssie.Code
		}
		return &Error{Status: http.StatusUnprocessableEntity, Code: code, Message: ssie.Msg, Field: ssie.Field}
	case errors.As(err, &mig):
		return &Error{Status: http.StatusConflict, Code: codeDataMigrationRequired, Message: mig.Error(), Field: "deployment_regions", Conflicts: mig.Conflicts}
	case errors.As(err, &rge):
		field := "deployment_regions"
		if rge.Index >= 0 {
			field = fmt.Sprintf("deployment_regions[%d]", rge.Index)
		}
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeInvalid, Message: rge.Msg, Field: field}
	case errors.As(err, &aie):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeInvalid, Message: aie.Message, Field: aie.Field}
	case errors.As(err, &uie):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeInvalid, Message: uie.Message, Field: uie.Field}
	case errors.As(err, &spie):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeInvalid, Message: spie.Message, Field: spie.Field}
	case errors.Is(err, alerts.ErrBuiltin):
		return &Error{Status: http.StatusConflict, Code: codeConflict, Message: "default rules cannot be deleted; disable them instead"}
	case errors.As(err, &lde):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeInvalid, Message: lde.Message, Field: lde.Field}
	case errors.As(err, &otele):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeInvalid, Message: otele.Message, Field: otele.Field}
	case errors.As(err, &rle):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeInvalid, Message: rle.Message, Field: rle.Field}
	case errors.Is(err, routing.ErrPanelLoopback):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeInvalid, Message: routing.ErrPanelLoopback.Error()}
	case errors.As(err, &amb):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeAmbiguousProvider, Message: amb.Error(), Candidates: amb.Candidates}
	case errors.As(err, &npz):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeNoProviderForZone, Message: npz.Error()}
	case errors.As(err, &sno):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeSharedNameNotOwned, Message: sno.Error()}
	case errors.As(err, &piu):
		code := codeProviderInUse
		if piu.Shared {
			code = codeProviderSharedInUse
		}
		return &Error{Status: http.StatusConflict, Code: code, Message: piu.Error()}
	case errors.As(err, &oie):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeInvalid, Message: oie.Message, Field: oie.Field}
	case errors.As(err, &nci):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeInvalid, Message: nci.Message, Field: nci.Field}
	case errors.Is(err, nodecleanup.ErrNotOrphan):
		return &Error{Status: http.StatusConflict, Code: codeConflict, Message: "the volume is no longer an orphan on this node"}
	case errors.Is(err, nodecleanup.ErrVolumeFailed):
		return &Error{Status: http.StatusBadGateway, Code: codeUnavailable, Message: "the node could not delete the volume; check the agent logs"}
	case errors.Is(err, nodecleanup.ErrUnavailable):
		return &Error{Status: http.StatusServiceUnavailable, Code: codeUnavailable, Message: "node cleanup is unavailable"}
	case errors.As(err, &ose):
		return &Error{Status: ose.Status, Code: ose.Code, Message: ose.Message, Field: ose.Field}
	case errors.As(err, &ce):
		return &Error{Status: ce.Status, Code: ce.Code, Message: ce.Message, Field: ce.Field}
	case errors.As(err, &cre):
		return &Error{Status: cre.Status, Code: cre.Code, Message: cre.Message, Field: cre.Field}
	case errors.As(err, &pin):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeInvalid, Message: pin.Message, Field: pin.Field}
	case errors.As(err, &pst):
		return &Error{Status: http.StatusConflict, Code: codeConflict, Message: pst.Message}
	case errors.Is(err, templates.ErrUnavailable):
		return &Error{Status: http.StatusServiceUnavailable, Code: codeUnavailable, Message: "the template needs a capability this panel does not provide"}
	case errors.Is(err, auth.ErrHashCanceled):
		return &Error{Status: http.StatusServiceUnavailable, Code: codeUnavailable, Message: "authentication did not complete before the request ended; try again"}
	case errors.Is(err, auth.ErrReauthRequired):
		return &Error{Status: http.StatusForbidden, Code: codeReauthRequired, Message: "confirm it's you: enter your password or use a passkey"}
	case errors.As(err, &ssoIn):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeInvalid, Message: ssoIn.Message, Field: ssoIn.Field}
	case errors.Is(err, sso.ErrNotConfigured):
		return &Error{Status: http.StatusNotFound, Code: codeNotFound, Message: "this sign-in provider is not configured"}
	case errors.Is(err, auth.ErrTwoCredentials):
		return &Error{Status: http.StatusBadRequest, Code: codeInvalid, Message: auth.ErrTwoCredentials.Error()}
	case errors.Is(err, auth.ErrCSRF):
		return &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: "missing or invalid CSRF token"}
	case errors.As(err, &mbe):
		return &Error{Status: http.StatusRequestEntityTooLarge, Code: codeTooLarge, Message: "request body too large"}
	case errors.Is(err, machines.ErrKillSwitchActive):
		return &Error{Status: http.StatusConflict, Code: codeConflict, Message: "cloud provisioning is currently paused by the kill switch"}
	case errors.Is(err, machines.ErrPoolAtCapacity):
		return &Error{Status: http.StatusConflict, Code: codeQuota, Message: "machine pool reached its max_instances limit"}
	case errors.Is(err, machines.ErrProviderAtCapacity):
		return &Error{Status: http.StatusConflict, Code: codeQuota, Message: "cloud provider reached its instance or hourly creation limit"}
	case errors.Is(err, machines.ErrNoEligiblePool):
		return &Error{Status: http.StatusConflict, Code: codeConflict, Message: "no enabled machine pool with available capacity matched"}
	case errors.Is(err, cloudprov.ErrInvalidCredentials):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeInvalid, Message: "cloud provider credentials are invalid or lack required permissions", Field: "credentials"}
	case errors.Is(err, cloudprov.ErrQuotaExceeded):
		return &Error{Status: http.StatusTooManyRequests, Code: codeQuota, Message: "cloud provider API rate or quota limit exceeded"}
	case errors.Is(err, core.ErrNotFound):
		return &Error{Status: http.StatusNotFound, Code: codeNotFound, Message: "not found"}
	case errors.Is(err, core.ErrServicePaused): // before ErrConflict, which it wraps
		return errServicePaused
	case errors.Is(err, core.ErrConflict):
		return &Error{Status: http.StatusConflict, Code: codeConflict, Message: "conflicts with an existing object or the current state"}
	case errors.Is(err, core.ErrInvalid):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeInvalid, Message: "invalid request"}
	case errors.Is(err, core.ErrForbidden):
		return &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: "not allowed"}
	case errors.Is(err, core.ErrUnauthorized):
		return &Error{Status: http.StatusUnauthorized, Code: codeUnauthorized, Message: "login required"}
	case errors.Is(err, core.ErrQuotaExceeded):
		return &Error{Status: http.StatusTooManyRequests, Code: codeQuota, Message: "quota exceeded"}
	case errors.Is(err, analytics.ErrNotBound):
		return &Error{Status: http.StatusConflict, Code: codeAnalyticsNotBound, Message: "the service is not connected to an analytics site"}
	case errors.Is(err, analytics.ErrReauthRequired):
		return &Error{Status: http.StatusConflict, Code: codeAnalyticsReauth, Message: "the analytics connection must be authorized again"}
	case errors.Is(err, analytics.ErrAlreadyCollecting):
		return &Error{Status: http.StatusConflict, Code: codeAnalyticsAlready, Message: "the website already sends analytics; no collection is needed"}
	case errors.Is(err, analytics.ErrScopeRequired):
		return &Error{Status: http.StatusConflict, Code: codeAnalyticsScope, Message: "the analytics connection must be authorized for site management", RequiredScope: "sites:write"}
	case errors.Is(err, analytics.ErrSiteConflict):
		return &Error{Status: http.StatusConflict, Code: codeAnalyticsSiteConflict, Message: "the analytics provider already has a conflicting site for this domain"}
	case errors.Is(err, analytics.ErrSiteDomain):
		return &Error{Status: http.StatusConflict, Code: codeAnalyticsSiteDomain, Message: "the site does not match the service's domain"}
	case errors.Is(err, analytics.ErrProviderConflict):
		return &Error{Status: http.StatusConflict, Code: codeAnalyticsProviderConflict, Message: "this Evumi instance is already connected from another address"}
	case errors.Is(err, analytics.ErrUnsupportedVersion):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeAnalyticsUnsupported, Message: "this Evumi version is not supported"}
	case errors.Is(err, analytics.ErrProviderUnavailable):
		return &Error{Status: http.StatusServiceUnavailable, Code: codeAnalyticsUnavailable, Message: "Evumi is unavailable; try again later"}
	case errors.Is(err, analytics.ErrRateLimited):
		return &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many analytics requests; wait before retrying"}
	case errors.As(err, &ee):
		return &Error{Status: ee.Status, Code: ee.Code, Message: ee.Message}
	}
	return &Error{Status: http.StatusInternalServerError, Code: codeInternal, Message: "internal error"}
}

type errorBody struct {
	*staticConflict
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Field   string `json:"field,omitempty"`
		// RequiredScope tells the CLI which scope to ask for when it signs in again.
		RequiredScope string `json:"required_scope,omitempty"`
		// Candidates is set for codeAmbiguousProvider only.
		Candidates []string `json:"candidates,omitempty"`
		// Conflicts is set for codeDataMigrationRequired only.
		Conflicts []placement.Conflict `json:"conflicts,omitempty"`
		// Problems is set for codeIPBlockConfirm and codeIPBlockRefused only.
		Problems []waf.BlockProblem `json:"problems,omitempty"`
		// Reason is set by the mesh routes only.
		Reason *meshadmin.Reason `json:"reason,omitempty"`
	} `json:"error"`
}

// safeLogPath returns the chi route pattern (never raw path secrets like deploy hook tokens),
// falling back to a redacted URL path if the route has not been matched yet.
func safeLogPath(r *http.Request) string {
	if r == nil {
		return ""
	}
	if rctx := chi.RouteContext(r.Context()); rctx != nil {
		if pat := rctx.RoutePattern(); pat != "" {
			return pat
		}
	}
	p := r.URL.Path
	if strings.HasPrefix(p, apiPrefix+"/deploy-hooks/") {
		return apiPrefix + "/deploy-hooks/***"
	}
	return p
}

func (s *server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	e := mapError(err)
	if e.Code == "durability_unknown" {
		// The write may already have happened. Clients such as Stainless otherwise
		// retry 503 responses automatically and can duplicate the caller's effect.
		w.Header().Set("x-should-retry", "false")
	}
	if e.Status >= 500 && e.Status != http.StatusNotImplemented && e.Status != http.StatusServiceUnavailable {
		// Store and dependency errors never carry variable values (see secrets), so they are
		// safe to log; they are still not sent to the client.
		s.log.ErrorContext(r.Context(), "request failed", "method", r.Method, "path", safeLogPath(r), "err", err)
	} else if errors.Is(err, analytics.ErrProviderUnavailable) {
		s.log.WarnContext(r.Context(), "analytics provider unavailable", "method", r.Method, "path", safeLogPath(r), "err", err)
	}
	if e.Status == http.StatusForbidden {
		// A 403 is a refusal the user sees as "no permission"; record which one (no bodies, no
		// secrets) so an unexpected one can be traced.
		uid := ""
		if u := auth.UserFrom(r.Context()); u != nil {
			uid = u.ID
		}
		s.log.WarnContext(r.Context(), "request forbidden", "method", r.Method, "path", safeLogPath(r), "user", uid, "reason", e.Message)
	}
	if e.Status == http.StatusUnauthorized && r.Header.Get("Authorization") != "" {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
	}
	var b errorBody
	b.staticConflict = e.StaticConflict
	b.Error.Code, b.Error.Message, b.Error.Field, b.Error.RequiredScope = e.Code, e.Message, e.Field, e.RequiredScope
	b.Error.Candidates = e.Candidates
	b.Error.Conflicts = e.Conflicts
	b.Error.Problems = e.BlockProblems
	b.Error.Reason = e.Reason
	writeJSON(w, e.Status, b)
}
