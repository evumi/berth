package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	quotapkg "github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/store"
)

func (s *server) quotaChecker() quotapkg.Checker {
	c := quotapkg.Checker{Defaults: s.d.DefaultQuotas}
	if s.d.Capacity != nil {
		c.Capacity = s.d.Capacity.Defaults
		if f, ok := s.d.Capacity.(interface {
			MemoryFree(context.Context) (int, bool)
		}); ok {
			c.Free = f.MemoryFree
		}
	}
	return c
}

// warningHeader carries quota advisories (a JSON array of the server's English sentences) on
// a request that succeeded anyway, e.g. a service created over an inherited memory budget.
const warningHeader = "Berth-Warnings"

// quotaWarnings lets quota checks in mutating requests attach advisories to the response.
func quotaWarnings(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		ctx, warnings := quotapkg.WithWarnings(r.Context())
		next.ServeHTTP(&warningWriter{ResponseWriter: w, warnings: warnings}, r.WithContext(ctx))
	})
}

type warningWriter struct {
	http.ResponseWriter
	warnings *quotapkg.Warnings
	wrote    bool
}

func (w *warningWriter) WriteHeader(status int) {
	if !w.wrote {
		w.wrote = true
		if list := w.warnings.List(); len(list) > 0 && status < 400 {
			if b, err := json.Marshal(list); err == nil {
				w.Header().Set(warningHeader, string(b))
			}
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *warningWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *warningWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// lockQuota serializes an org's quota check with the insert it guards (service create,
// database create, compose/template import), so concurrent creates cannot all pass a check
// against the same count. Call the result once the rows are committed.
func lockQuota(orgID string) func() { return quotapkg.Lock(orgID) }

// quotaError turns a quota violation into the API error with its explanation.
func quotaError(err error) error {
	if qe, ok := errors.AsType[*quotapkg.Error](err); ok {
		return quota(qe.Msg)
	}
	return err
}

// quotaOrg returns the unwrapped org store (without selected_projects filtering, while still
// hiding platform services) so org-wide quotas always account for the entire organization.
func (s *server) quotaOrg(os store.OrgStore) store.OrgStore {
	return userOrg{s.d.Store.Org(os.OrgID())}
}

// checkDeployQuota runs before a deployment is queued (create, rollback, redeploys).
func (s *server) checkDeployQuota(ctx context.Context, os store.OrgStore, serviceID string) error {
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return err
	}
	return quotaError(s.quotaChecker().CheckDeployment(ctx, s.quotaOrg(os), svc))
}
