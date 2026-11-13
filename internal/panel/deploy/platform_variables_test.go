package deploy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/panel/config"
	"github.com/evumi/berth/internal/panel/cron"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/objectstorage"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

type platformVariableSink struct{ received *agentpb.PanelMessage }

func (s *platformVariableSink) Send(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	s.received = cmd
	return &agentpb.CommandResult{Ok: true}, nil
}

func (*platformVariableSink) Subscribe(string) (<-chan *agentpb.LogChunk, func()) {
	return nil, func() {}
}

// Exercise the production wrapper order: enabling project capabilities must not
// make their runtime credentials available to a frontend build.
func TestPlatformVariablesStayOutOfBuilds(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	box, err := secrets.New(bytes.Repeat([]byte{1}, 32), st.System())
	if err != nil {
		t.Fatal(err)
	}
	key, err := box.NewOrgKey("org_runtime")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org_runtime", Slug: "runtime"}, "owner", key); err != nil {
		t.Fatal(err)
	}
	os := st.Org("org_runtime")
	env, err := os.CreateProject(ctx, &core.Project{ID: "prj_runtime", Name: "runtime"})
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ID: "svc_runtime", ProjectID: env.ProjectID, Name: "web"}
	if err := os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	for _, capability := range []string{core.CapabilityKV, core.CapabilityCron, core.CapabilityQueues, core.CapabilityAlarms} {
		if err := os.SetProjectCapability(ctx, env.ProjectID, capability, true, "owner", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.CreateProjectValkey(ctx, &store.ProjectValkey{ProjectID: env.ProjectID, ServiceID: "svc_valkey", MemoryLimitMB: 64}); err != nil {
		t.Fatal(err)
	}
	// Seed an active encrypted storage binding using the persisted v1 format.
	// This exercises runtime injection without provisioning an S3 server.
	storageSecretID := env.ProjectID + "/binding/sbind_runtime"
	storageCredentials, err := json.Marshal(map[string]string{"access_key": "fixture-s3-access", "secret_key": "fixture-s3-secret"})
	if err != nil {
		t.Fatal(err)
	}
	cipher, nonce, err := box.SealOrgSecret(ctx, os.OrgID(), "objectstorage", storageSecretID, storageCredentials)
	if err != nil {
		t.Fatal(err)
	}
	storageDocument, err := json.Marshal(map[string]any{
		"version": 1, "enabled": true, "mode": "managed", "status": "ready",
		"service_id": "svc_storage", "source_environment_id": env.ID, "default_domain": "s3.example.com",
		"buckets": []objectstorage.Bucket{{ID: "bucket_runtime", Name: "runtime-assets", EnvironmentID: env.ID}},
		"bindings": []map[string]any{{
			"id": "sbind_runtime", "service_id": svc.ID, "environment_id": env.ID,
			"bucket": "bucket_runtime", "permission": "write", "status": "active",
			"secret": map[string]any{"id": storageSecretID, "cipher": cipher, "nonce": nonce},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.PutObjectStorage(ctx, &store.ProjectObjectStorage{ProjectID: env.ProjectID, Data: storageDocument}); err != nil {
		t.Fatal(err)
	}
	for _, v := range []*core.Variable{
		{ID: "var_build", Key: "NEXT_PUBLIC_SITE_NAME", BuildTime: true},
		{ID: "var_runtime", Key: "PRIVATE_RUNTIME_SETTING"},
	} {
		v.OrgID, v.ProjectID, v.EnvironmentID = os.OrgID(), env.ProjectID, env.ID
		if err := box.EncryptVariable(ctx, v, []byte("fixture-"+v.Key)); err != nil {
			t.Fatal(err)
		}
		if err := os.SetVariable(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	sink := &platformVariableSink{}
	agents := config.Agents{
		Service: &config.Service{Store: st, Box: box}, PublicURL: "https://panel.example.com",
		Inner: capabilities.Agents{
			Manager: &capabilities.Manager{Store: st, Box: box},
			Inner: cron.AgentsWrapper{
				Manager: &cron.Manager{Store: st, Box: box},
				Inner:   objectstorage.Agents{Manager: &objectstorage.Manager{Store: st, Box: box}, Inner: sink},
			},
		},
	}
	checkBuild := func(t *testing.T) {
		t.Helper()
		vars, redact, err := box.ResolveBuild(ctx, os, env.ID, svc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(vars) != 1 || vars["NEXT_PUBLIC_SITE_NAME"] != "fixture-NEXT_PUBLIC_SITE_NAME" {
			t.Fatal("build resolution included runtime variables or lost explicit build configuration")
		}
		cmd := &agentpb.PanelMessage{RequestId: "build", Cmd: &agentpb.PanelMessage_Build{Build: &agentpb.Build{
			OrgId: os.OrgID(), ProjectId: env.ProjectID, ServiceId: svc.ID, BuildSecrets: vars, Redact: redact,
		}}}
		before := proto.Clone(cmd)
		if _, err := agents.Send(ctx, "node", cmd); err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(before, cmd) || !proto.Equal(before, sink.received) {
			t.Fatal("platform runtime wrappers altered the build request")
		}
	}
	checkBuild(t)
	for _, job := range []bool{false, true} {
		name := "run"
		if job {
			name = "job"
		}
		t.Run(name, func(t *testing.T) {
			run := &agentpb.RunContainer{Labels: map[string]string{
				"berth.org": os.OrgID(), "berth.project": env.ProjectID, "berth.env": env.ID, "berth.service": svc.ID,
			}, Env: map[string]string{"APP_SETTING": "unchanged"}}
			cmd := &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: run}}
			if job {
				cmd.Cmd = &agentpb.PanelMessage_RunJob{RunJob: &agentpb.RunJob{Container: run}}
			}
			before := proto.Clone(cmd)
			if _, err := agents.Send(ctx, "node", cmd); err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(before, cmd) {
				t.Fatal("runtime injection mutated the caller's message")
			}
			got := sink.received.GetRun()
			if job {
				got = sink.received.GetRunJob().GetContainer()
			}
			for _, key := range []string{
				config.EnvURL, config.EnvToken, capabilities.EnvKVURL, capabilities.EnvKVPrefix, store.SecretSigning, store.SecretCron,
				"BERTH_S3_ENDPOINT", "BERTH_S3_REGION", "BERTH_S3_BUCKET", "BERTH_S3_ACCESS_KEY_ID", "BERTH_S3_SECRET_ACCESS_KEY", "BERTH_S3_FORCE_PATH_STYLE",
			} {
				if got.GetEnv()[key] == "" {
					t.Errorf("runtime variable %s was not injected", key)
				}
			}
			if !got.GetConfigGateway() || !got.GetKvGateway() || got.GetEnv()["APP_SETTING"] != "unchanged" {
				t.Fatal("runtime gateways or application settings were lost")
			}
			if got.Env["BERTH_S3_ENDPOINT"] != "https://s3.example.com" || got.Env["BERTH_S3_BUCKET"] != "runtime-assets" ||
				got.Env["BERTH_S3_ACCESS_KEY_ID"] != "fixture-s3-access" || got.Env["BERTH_S3_SECRET_ACCESS_KEY"] != "fixture-s3-secret" {
				t.Fatal("runtime storage binding was not resolved")
			}
			kvURL, err := url.Parse(got.GetEnv()[capabilities.EnvKVURL])
			if err != nil || kvURL.User == nil {
				t.Fatal("runtime KV URL is invalid")
			}
			kvPassword, ok := kvURL.User.Password()
			if !ok || kvPassword == "" {
				t.Fatal("runtime KV credential is missing")
			}
			for _, value := range []string{
				got.Env[config.EnvToken], got.Env[store.SecretSigning], got.Env[store.SecretCron], kvPassword,
				got.Env["BERTH_S3_ACCESS_KEY_ID"], got.Env["BERTH_S3_SECRET_ACCESS_KEY"],
			} {
				if !slices.Contains(got.GetRedact(), value) {
					t.Error("runtime credential was not registered for log redaction")
				}
			}
		})
	}
	// The first runtime start persisted platform credentials. Subsequent builds
	// must still resolve only explicitly configured build variables.
	checkBuild(t)
}

// Connected: every node of this fake is connected (what an Agents without the method meant before).
func (*platformVariableSink) Connected(string) bool { return true }
