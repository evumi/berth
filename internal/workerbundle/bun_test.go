package workerbundle

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}
func (b *lockedBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

// This runs only the trusted test fixture, never a tenant's source, on the test host.
func TestWorkerBunRuntime(t *testing.T) {
	if os.Getenv("BERTH_TEST_BUN") == "" {
		t.Skip("set BERTH_TEST_BUN=1 to exercise the installed Bun runtime")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Fatal(err)
	}
	s := validSource()
	s.Files = map[string]string{
		"lib/value.ts":            `export const value = 'alias-works';`,
		"functions/index.ts":      `import { value } from '@/lib/value'; export const GET = (ctx) => ({value,started:ctx.runtime.state.get('ready'),state:ctx.state.get('marked')});`,
		"functions/users/[id].ts": `export const GET = (ctx) => ({id:ctx.params.id,query:ctx.query.get('q')});`,
		"functions/users/me.ts":   `export const POST = () => ({created:true});`,
		"functions/direct.ts":     `import { GET } from '@/functions/index'; export const GET = (ctx) => GET(ctx);`,
		"events.ts":               `export const scheduled=async(controller)=>{await Bun.write(Bun.env.EVENT_FILE,controller.name)};`,
		"__interceptor__.ts":      `export const onStart = async (runtime) => {runtime.state.set('ready',true)}; export const onStop=async () => {await Bun.write(Bun.env.STOP_FILE,'stopped')}; export default async(ctx,next)=>{ctx.state.set('marked',true);const res=await next(ctx);res.headers.set('x-interceptor','yes');return res};`,
	}
	// A direct import can alias an exported method without registering a second route stack.
	s.Files["functions/direct.ts"] = `import { GET as invoke } from '@/functions/index'; export const GET = (ctx) => invoke(ctx);`
	dir, err := Write(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	install := exec.CommandContext(ctx, bun, "install", "--ignore-scripts")
	install.Dir = dir
	if out, err := install.CombinedOutput(); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	stopFile := filepath.Join(t.TempDir(), "stopped")
	eventFile := filepath.Join(t.TempDir(), "event")
	cmd := exec.CommandContext(ctx, bun, "run", "--no-install", ".berth/runner.ts")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), fmt.Sprintf("PORT=%d", port), "STOP_FILE="+stopFile, "EVENT_FILE="+eventFile, "BERTH_SIGNING_SECRET=fixture-signing-secret")
	var output lockedBuffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := &http.Client{Timeout: time.Second}
	for deadline := time.Now().Add(8 * time.Second); ; {
		res, err := client.Get(base + "/")
		if err == nil {
			_ = res.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("runtime did not start: %s", output.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, path := range []string{"/", "/direct"} {
		res, err := client.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		err = json.NewDecoder(res.Body).Decode(&got)
		_ = res.Body.Close()
		if err != nil || got["value"] != "alias-works" || got["started"] != true || got["state"] != true || res.Header.Get("X-Interceptor") != "yes" {
			t.Fatalf("%s: %+v %v", path, got, err)
		}
	}
	res, err := client.Get(base + "/users/me")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 405 || !strings.Contains(res.Header.Get("Allow"), "POST") {
		t.Fatalf("static route leaked to dynamic: %d", res.StatusCode)
	}
	if res.Header.Get("X-Interceptor") != "yes" {
		t.Fatal("405 skipped interceptor")
	}
	res, err = client.Get(base + "/missing")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 404 || res.Header.Get("X-Interceptor") != "yes" {
		t.Fatal("404 skipped interceptor")
	}
	for _, valid := range []bool{false, true} {
		body := `{"name":"signed-cron","scheduledTime":1,"cron":"* * * * *"}`
		req, _ := http.NewRequest("POST", base+EventPath, strings.NewReader(body))
		req.Header.Set("Berth-Source", "cron")
		if valid {
			stamp := fmt.Sprint(time.Now().Unix())
			mac := hmac.New(sha256.New, []byte("fixture-signing-secret"))
			_, _ = mac.Write([]byte(stamp + "." + body))
			req.Header.Set("Berth-Signature", "t="+stamp+",v1="+hex.EncodeToString(mac.Sum(nil)))
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		want := 401
		if valid {
			want = 204
		}
		if res.StatusCode != want || res.Header.Get("X-Interceptor") != "" {
			t.Fatalf("signed event valid=%v: status=%d", valid, res.StatusCode)
		}
	}
	if body, err := os.ReadFile(eventFile); err != nil || string(body) != "signed-cron" {
		t.Fatalf("event handler: %q %v", body, err)
	}
	res, err = client.Get(base + "/users/42?q=yes")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	err = json.NewDecoder(res.Body).Decode(&got)
	_ = res.Body.Close()
	if err != nil || got["id"] != "42" || got["query"] != "yes" {
		t.Fatalf("params %+v %v", got, err)
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown: %v\n%s", err, output.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown timed out")
	}
	if b, err := os.ReadFile(stopFile); err != nil || string(b) != "stopped" {
		t.Fatalf("onStop: %q %v", b, err)
	}
	lock, err := os.ReadFile(filepath.Join(dir, "bun.lock"))
	if err != nil {
		t.Fatal(err)
	}
	s.Lockfile = string(lock)
	locked, err := Write(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	install = exec.CommandContext(ctx, bun, "install", "--ignore-scripts", "--frozen-lockfile")
	install.Dir = locked
	if out, err := install.CombinedOutput(); err != nil {
		t.Fatalf("frozen rebuild: %v\n%s", err, out)
	}
	s.Files["__interceptor__.ts"] = `export const onStart=()=>{throw Error('startup failure fixture')}`
	failed, err := Write(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	install = exec.CommandContext(ctx, bun, "install", "--ignore-scripts", "--frozen-lockfile")
	install.Dir = failed
	if out, err := install.CombinedOutput(); err != nil {
		t.Fatalf("failed fixture install: %v\n%s", err, out)
	}
	startup := exec.CommandContext(ctx, bun, "run", "--no-install", ".berth/runner.ts")
	startup.Dir = failed
	if out, err := startup.CombinedOutput(); err == nil || strings.Contains(string(out), "Berth Worker listening") {
		t.Fatalf("startup failure served traffic: %v\n%s", err, out)
	}
}
