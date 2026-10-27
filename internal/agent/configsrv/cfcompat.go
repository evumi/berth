package configsrv

import (
	"net/http"

	"github.com/evumi/berth/internal/queues"
	"github.com/evumi/berth/internal/queues/cfcompat"
)

// The Cloudflare Queues REST API on the config listener ($BERTH_CONFIG_URL/client/v4, docs/API.md
// "Cloudflare Queues compatibility"): the same environment identity and Valkey user as
// /v1/queues, so an app inside Berth can keep its Cloudflare client and only change the base
// URL and the token. The config token carries both permissions.

type cfResolver struct{ s *Server }

func (c cfResolver) Resolve(r *http.Request, accountID, queueID string, _ cfcompat.Perm) (*cfcompat.Queue, error) {
	s := c.s
	_, q, f := s.queuesAuth(r, "queues")
	if f != nil {
		return nil, cfFail(f)
	}
	if err := cfcompat.CheckAccount(accountID, q.project); err != nil {
		return nil, err
	}
	d, ok := q.defs[queueID]
	if !ok || !queues.ValidName(queueID) {
		return nil, cfcompat.ErrNoQueue
	}
	name := d.Name
	return &cfcompat.Queue{Def: d.Def, Exec: envExec{s, q}, Key: q.key, PerDay: q.perDay, Node: s.cfg.NodeID, Sent: s.wake,
		AAD: func(id string) queues.AAD { return q.aad(name, id) }}, nil
}

func cfFail(f *authFail) error {
	switch f.code {
	case "unauthorized":
		if f.noToken {
			return &cfcompat.Error{Status: http.StatusUnauthorized, Code: cfcompat.CodeAuth, Message: "Authentication error: a Bearer token from BERTH_CONFIG_TOKEN is required"}
		}
		return &cfcompat.Error{Status: http.StatusForbidden, Code: cfcompat.CodeAuth, Message: "Authentication error: the token is not valid for this environment"}
	case "capability_disabled":
		return cfcompat.ErrDisabled
	case "rate_limited":
		return cfcompat.ErrRateLimited
	}
	return cfcompat.ErrUnavailable
}

func (s *Server) cfHandler() http.Handler {
	return &cfcompat.Handler{Resolver: cfResolver{s}, Now: s.cfg.Now, Log: s.cfg.Log}
}
