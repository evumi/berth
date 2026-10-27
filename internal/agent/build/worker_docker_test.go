//go:build docker

package build

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// Run this against the isolated Linux Docker test daemon, never production containers.
func TestWorkerBuildAndSQLiteRestart(t *testing.T) {
	e := newEnv(t)
	b := e.builder(Config{Mode: ModeStandard, BuildkitImage: os.Getenv("BERTH_TEST_BUILDKIT_IMAGE")})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	request := workerRequest()
	request.WorkerDependencies = map[string]string{"is-number": "7.0.0"}
	request.OrgId = e.org("worker")
	request.Image = e.image("worker")
	request.WorkerFiles = map[string]string{
		"lib/db.ts":               `import {Database} from 'bun:sqlite'; export const db=new Database(Bun.env.BERTH_SQLITE_PATH); db.exec('PRAGMA journal_mode=WAL; CREATE TABLE IF NOT EXISTS counter(n INTEGER NOT NULL); INSERT INTO counter SELECT 0 WHERE NOT EXISTS(SELECT 1 FROM counter)');`,
		"functions/index.ts":      `import {db} from '@/lib/db'; import isNumber from 'is-number'; export const GET=()=>({...db.query('SELECT n FROM counter').get(),dependency:isNumber(123)}); export const POST=()=>db.query('UPDATE counter SET n=n+1 RETURNING n').get();`,
		"functions/users/[id].ts": `export const GET=ctx=>({id:ctx.params.id});`,
		"functions/users/me.ts":   `export const POST=()=>({static:true});`,
		"__interceptor__.ts":      `export const onStart=runtime=>runtime.state.set('ready',true); export default async(ctx,next)=>{if(!ctx.runtime.state.get('ready'))throw Error('not initialized');const res=await next(ctx);res.headers.set('x-worker','ready');return res};`,
	}
	var logs logBuf
	result, err := b.Build(ctx, request, logs.write)
	if err != nil {
		t.Fatalf("worker build: %v\n%s", err, logs.String())
	}
	if result.Builder != KindWorker || result.CommitSha != request.WorkerRevision || result.WorkerLockfile == "" {
		t.Fatalf("result %+v", result)
	}
	info, err := e.docker.ImageInspect(ctx, result.Image)
	if err != nil {
		t.Fatal(err)
	}
	if info.Config.User != "bun" || info.Config.Labels[LabelImageOrg] != request.OrgId {
		t.Fatalf("image user/ownership: %+v", info.Config)
	}
	volumeName := e.prefix + e.run + "-worker-data"
	if _, err := e.docker.VolumeCreate(ctx, client.VolumeCreateOptions{Name: volumeName, Labels: map[string]string{testLabel: "1"}}); err != nil {
		t.Fatal(err)
	}
	start := func() (string, string) {
		t.Helper()
		port := network.MustParsePort("3000/tcp")
		created, err := e.docker.ContainerCreate(ctx, client.ContainerCreateOptions{Config: &container.Config{Image: result.Image, ExposedPorts: network.PortSet{port: {}}, Labels: map[string]string{testLabel: "1"}}, HostConfig: &container.HostConfig{Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: volumeName, Target: "/data"}}, PortBindings: network.PortMap{port: {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: ""}}}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.docker.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
			t.Fatal(err)
		}
		url := "http://127.0.0.1:" + hostPort(t, e.docker, created.ID, "3000/tcp")
		for deadline := time.Now().Add(15 * time.Second); ; {
			r, err := http.Get(url)
			if err == nil {
				_ = r.Body.Close()
				if r.StatusCode == 200 {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("worker not ready: %s", containerLogs(e.docker, created.ID))
			}
			time.Sleep(50 * time.Millisecond)
		}
		return created.ID, url
	}
	check := func(url, method, path string, status int) map[string]any {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, method, url+path, nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != status {
			body, _ := io.ReadAll(res.Body)
			t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, body)
		}
		var got map[string]any
		if status == 200 {
			if err := json.NewDecoder(res.Body).Decode(&got); err != nil {
				t.Fatal(err)
			}
			if res.Header.Get("X-Worker") != "ready" {
				t.Fatal("interceptor not applied")
			}
		}
		return got
	}
	id, url := start()
	health, err := http.Get(url + "/__berth/health")
	if err != nil {
		t.Fatal(err)
	}
	_ = health.Body.Close()
	if health.StatusCode != 200 {
		t.Fatalf("health %d", health.StatusCode)
	}
	if got := check(url, "GET", "/", 200); got["dependency"] != true {
		t.Fatalf("npm dependency %+v", got)
	}
	if got := check(url, "POST", "/", 200); got["n"] != float64(1) {
		t.Fatalf("counter %+v", got)
	}
	check(url, "GET", "/users/me", 405)
	if got := check(url, "GET", "/users/123", 200); got["id"] != "123" {
		t.Fatalf("params %+v", got)
	}
	check(url, "GET", "/lib/db", 404)
	seconds := 10
	if _, err := e.docker.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &seconds}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.docker.ContainerRemove(ctx, id, client.ContainerRemoveOptions{}); err != nil {
		t.Fatal(err)
	}
	_, url = start()
	if got := check(url, "GET", "/", 200); got["n"] != float64(1) {
		t.Fatalf("SQLite lost on replacement: %+v", got)
	}
	if got := check(url, "POST", "/", 200); got["n"] != float64(2) {
		t.Fatalf("counter after replacement %+v", got)
	}
	// Rebuild the same snapshot with its returned lock. A dependency mismatch must not
	// silently rewrite the saved lock; frozen installation is part of the image contract.
	request.WorkerLockfile = result.WorkerLockfile
	request.Image = e.image("worker-locked")
	locked, err := b.Build(ctx, request, logs.write)
	if err != nil {
		t.Fatalf("locked build: %v\n%s", err, logs.String())
	}
	if strings.TrimSpace(locked.WorkerLockfile) != strings.TrimSpace(result.WorkerLockfile) {
		t.Fatal("lock changed on frozen rebuild")
	}
	t.Log("Worker BuildKit image, non-root runtime, alias, interceptor, native routing, SQLite replacement and frozen lock rebuild passed")
}
