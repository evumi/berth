package agentsrv

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/panel/store"
)

type ArtifactKV interface {
	KVGet(context.Context, string, string, string, string, string) (*capabilities.KVValue, error)
	KVPut(context.Context, string, string, string, string, string, []byte, int) error
	KVDelete(context.Context, string, string, string, string, string) error
}

func (s *Server) SetArtifactKV(kv ArtifactKV) {
	s.staticMu.Lock()
	defer s.staticMu.Unlock()
	s.artifactKV = kv
}

func (s *Server) ArtifactState(ctx context.Context, req *agentpb.ArtifactStateRequest) (*agentpb.ArtifactStateResponse, error) {
	n, _, err := s.authNode(ctx)
	if err != nil {
		return nil, err
	}
	if !n.Ingress {
		return nil, status.Error(codes.PermissionDenied, "artifact state requires an ingress node")
	}
	s.staticMu.Lock()
	kv := s.artifactKV
	s.staticMu.Unlock()
	if kv == nil {
		return nil, status.Error(codes.Unavailable, "artifact state unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return serveArtifactState(ctx, s.st.Org(req.OrgId), kv, req, s.now()), nil
}

// Gate credentials are verified at the authenticated ingress. Recheck the
// current binding and write policy here, even when a node's routing is stale.
func serveArtifactState(ctx context.Context, org store.OrgStore, kv ArtifactKV, r *agentpb.ArtifactStateRequest, now time.Time) *agentpb.ArtifactStateResponse {
	reply := func(code int) *agentpb.ArtifactStateResponse {
		return &agentpb.ArtifactStateResponse{Status: int32(code)}
	}
	if !core.ValidArtifactStateKey(r.Key) {
		return reply(400)
	}
	if len(r.Value) > 64<<10 {
		return reply(413)
	}
	if r.Method != "GET" && r.Method != "PUT" && r.Method != "DELETE" {
		return reply(405)
	}
	if r.Method == "PUT" && (!utf8.Valid(r.Value) || !json.Valid(r.Value)) {
		return reply(400)
	}
	svc, err := org.Service(ctx, r.ServiceId)
	if err != nil || svc.Kind != core.ServiceKindStatic || svc.Static == nil || !svc.Static.StateEnabled || !svc.Public || svc.Deleting || svc.Paused || svc.StaticExpired(now) {
		return reply(404)
	}
	env, err := org.Environment(ctx, r.EnvId)
	if err != nil || env.ProjectID != svc.ProjectID || env.Status.RemovesData() {
		return reply(404)
	}
	domains, err := org.Domains(ctx, svc.ID, env.ID)
	if err != nil {
		return reply(503)
	}
	bound := false
	for _, d := range domains {
		if strings.EqualFold(d.Hostname, r.Host) {
			bound = true
			break
		}
	}
	if !bound {
		return reply(404)
	}
	if live, err := org.LiveDeployment(ctx, svc.ID, env.ID); err != nil || live == nil || live.StaticBundleID == "" {
		return reply(404)
	}
	if r.Method != "GET" && !svc.Static.StatePublicWrite {
		project, err := org.Project(ctx, svc.ProjectID)
		if err != nil || !project.Protected(env.Kind) || !r.Member {
			return reply(403)
		}
	}
	key := "artifact:" + svc.ID + ":" + r.Key
	switch r.Method {
	case "GET":
		var v *capabilities.KVValue
		v, err = kv.KVGet(ctx, org.OrgID(), svc.ProjectID, env.ID, "", key)
		if err == nil {
			if v == nil || v.Encoding != "utf8" || len(v.Value) > 64<<10 || !json.Valid([]byte(v.Value)) {
				return reply(422)
			}
			return &agentpb.ArtifactStateResponse{Status: http.StatusOK, Value: []byte(v.Value)}
		}
	case "PUT":
		err = kv.KVPut(ctx, org.OrgID(), svc.ProjectID, env.ID, "", key, r.Value, 0)
	case "DELETE":
		err = kv.KVDelete(ctx, org.OrgID(), svc.ProjectID, env.ID, "", key)
	}
	if err == nil {
		return reply(204)
	}
	if e, ok := errors.AsType[*capabilities.Error](err); ok && e.Status >= 400 && e.Status < 500 {
		return reply(e.Status)
	}
	if errors.Is(err, core.ErrNotFound) {
		return reply(404)
	}
	return reply(503)
}
