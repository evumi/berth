package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/meshadmin"
)

// Mesh is the manager of the mesh's Headscale (*meshadmin.Manager, docs/API.md "Mesh"). Every
// route is for platform admins only; the manager audits the writes in the platform org.
type Mesh interface {
	Status(ctx context.Context) (*meshadmin.Status, error)
	Check(ctx context.Context) (*meshadmin.Status, error)
	Adopt(ctx context.Context, actor string) (*meshadmin.Status, error)
	Release(ctx context.Context, actor string) (*meshadmin.Status, error)
	Upgrade(ctx context.Context, actor string) (*meshadmin.Status, error)
	Rollback(ctx context.Context, actor string) (*meshadmin.Status, error)
	Restart(ctx context.Context, actor string) (*meshadmin.Status, error)
	SetCertificate(ctx context.Context, mode, actor string) (*meshadmin.Status, error)
	RotateKey(ctx context.Context, actor string) (*meshadmin.Status, error)
	Setup(ctx context.Context, domain, actor string) (*meshadmin.Status, error)
	CancelSetup(ctx context.Context, actor string) (*meshadmin.Status, error)
}

func meshError(err error) error {
	if me, ok := errors.AsType[*meshadmin.Error](err); ok {
		out := &Error{Status: http.StatusConflict, Code: codeConflict, Message: me.Reason.Message, Reason: &me.Reason}
		if errors.Is(me.Kind, core.ErrInvalid) {
			out.Status, out.Code, out.Field = http.StatusUnprocessableEntity, codeInvalid, me.Field
		}
		return out
	}
	return err
}

// meshCall answers with the status after one call; 202 while an operation runs.
func (s *server) meshCall(f func(ctx context.Context, m Mesh, actor string) (*meshadmin.Status, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.d.Mesh == nil {
			s.writeError(w, r, unavailable("the mesh"))
			return
		}
		st, err := f(r.Context(), s.d.Mesh, s.user(r).ID)
		if err != nil {
			s.writeError(w, r, meshError(err))
			return
		}
		code := http.StatusOK
		if r.Method != http.MethodGet && st.Operation != nil && st.Operation.State == meshadmin.OpRunning {
			code = http.StatusAccepted
		}
		writeJSON(w, code, st)
	}
}

func (s *server) putMeshCertificate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode string `json:"mode"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.meshCall(func(ctx context.Context, m Mesh, actor string) (*meshadmin.Status, error) {
		return m.SetCertificate(ctx, req.Mode, actor)
	})(w, r)
}

func (s *server) postMeshSetup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Domain string `json:"domain"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.meshCall(func(ctx context.Context, m Mesh, actor string) (*meshadmin.Status, error) {
		return m.Setup(ctx, req.Domain, actor)
	})(w, r)
}
