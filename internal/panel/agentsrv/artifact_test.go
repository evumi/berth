package agentsrv

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/panel/store"
)

type artifactOrg struct {
	store.OrgStore
	service   core.Service
	protected bool
}

func (o *artifactOrg) OrgID() string { return o.service.OrgID }
func (o *artifactOrg) Service(_ context.Context, id string) (*core.Service, error) {
	if id != o.service.ID {
		return nil, core.ErrNotFound
	}
	return &o.service, nil
}
func (o *artifactOrg) Environment(context.Context, string) (*core.Environment, error) {
	return &core.Environment{ID: "env", ProjectID: "prj", Kind: core.EnvProduction}, nil
}
func (o *artifactOrg) Project(context.Context, string) (*core.Project, error) {
	return &core.Project{ID: "prj", Protection: core.Protection{Production: o.protected}}, nil
}
func (o *artifactOrg) Domains(context.Context, string, string) ([]core.Domain, error) {
	return []core.Domain{{Hostname: "site.test"}}, nil
}
func (o *artifactOrg) LiveDeployment(context.Context, string, string) (*core.Deployment, error) {
	return &core.Deployment{StaticBundleID: "dep"}, nil
}

type testArtifactKV map[string]string

func (k testArtifactKV) KVGet(_ context.Context, o, p, e, region, key string) (*capabilities.KVValue, error) {
	v, ok := k[o+"/"+p+"/"+e+"/"+key]
	if !ok {
		return nil, core.ErrNotFound
	}
	return &capabilities.KVValue{Value: v, Encoding: "utf8"}, nil
}
func (k testArtifactKV) KVPut(_ context.Context, o, p, e, region, key string, v []byte, ttl int) error {
	k[o+"/"+p+"/"+e+"/"+key] = string(v)
	return nil
}
func (k testArtifactKV) KVDelete(_ context.Context, o, p, e, region, key string) error {
	delete(k, o+"/"+p+"/"+e+"/"+key)
	return nil
}

func TestArtifactStateIsolation(t *testing.T) {
	org := &artifactOrg{service: core.Service{ID: "svc1", OrgID: "org", ProjectID: "prj", Kind: core.ServiceStatic, Static: &core.StaticConfig{StateEnabled: true}, Public: true}}
	kv := testArtifactKV{}
	r := &agentpb.ArtifactStateRequest{Host: "site.test", OrgId: "org", ServiceId: "svc1", EnvId: "env", Key: "counts"}
	call := func(method, value string, want int) string {
		t.Helper()
		r.Method, r.Value = method, []byte(value)
		res := serveArtifactState(t.Context(), org, kv, r, time.Now())
		if int(res.Status) != want {
			t.Fatalf("%s %d want %d", method, res.Status, want)
		}
		return string(res.Value)
	}
	call("PUT", "1", 403)
	org.protected = true
	call("PUT", "1", 403)
	r.Member = true
	call("PUT", "1", 204)
	if kv["org/prj/env/artifact:svc1:counts"] != "1" {
		t.Fatal("missing service prefix")
	}
	r.Member = false
	org.service.ID = "svc2"
	r.ServiceId = "svc2"
	call("GET", "", 404)
	org.service.Static.StatePublicWrite = true
	call("PUT", "invalid", 400)
	call("PUT", string(make([]byte, 65537)), 413)
	r.Key = "artifact:svc1:counts"
	call("GET", "", 400)
	r.Key = "counts"
	call("PUT", "2", 204)
	call("DELETE", "", 204)
	org.service.ID = "svc1"
	r.ServiceId = "svc1"
	if call("GET", "", 200) != "1" {
		t.Fatal("cross-service state leak")
	}
	r.Host = "unknown.test"
	call("GET", "", 404)
	r.Host = "site.test"
	org.service.Static.StateEnabled = false
	call("GET", "", 404)
}

func TestArtifactNodePermissionsAndTransfer(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, Config{})
	token, _, _, err := h.srv.CreateJoinToken(ctx, false, "u")
	if err != nil {
		t.Fatal(err)
	}
	node, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	client, closeClient := dialAgentClient(t, h, node)
	defer closeClient()
	if _, err := client.ArtifactState(ctx, &agentpb.ArtifactStateRequest{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("non-ingress state call: %v", err)
	}

	// A workspace payload is accepted only on its own authenticated offer.
	data := []byte("plain report")
	hash := fmt.Sprintf("%x", sha256.Sum256(data))
	for _, workspace := range []bool{false, true} {
		offer, err := h.srv.offerUpload(ctx, node.id, workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer offer.Release()
		stream, err := client.UploadStaticBundle(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := stream.Send(&agentpb.StaticBundleChunk{TransferId: offer.ID, Token: offer.Token, Data: data, Eof: true, Sha256: hash}); err != nil {
			t.Fatal(err)
		}
		_, err = stream.CloseAndRecv()
		name, size, sum, ready := offer.Result()
		if !workspace {
			if err == nil || ready {
				t.Fatal("accepted raw bytes as a validated site")
			}
			continue
		}
		if err != nil || !ready || sum != hash || size != int64(len(data)) {
			t.Fatalf("workspace transfer: ready=%v, size=%d, err=%v", ready, size, err)
		}
		if b, err := os.ReadFile(name); err != nil || string(b) != string(data) {
			t.Fatal("workspace transfer payload changed")
		}
	}
}
