//go:build docker

package queues

import (
	"context"
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/valkey"
)

// This rig uses only its newly created container and loopback-published port.
// /data stays attached during SIGKILL/restart; no host directory is mounted.
func durableValkey(t *testing.T, diskLimit bool) (conn, func() conn) {
	t.Helper()
	ctx := context.Background()
	cli, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	const image = "valkey/valkey:9.0.6-alpine"
	if _, err := cli.ImageInspect(ctx, image); err != nil {
		pull, err := cli.ImagePull(ctx, image, client.ImagePullOptions{})
		if err != nil {
			t.Fatalf("pull Valkey: %v", err)
		}
		defer pull.Close()
		if err := pull.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	port, _ := network.PortFrom(6379, network.TCP)
	host := &container.HostConfig{PortBindings: network.PortMap{port: {{HostIP: netip.MustParseAddr("127.0.0.1")}}}}
	if diskLimit {
		host.Tmpfs = map[string]string{"/data": "rw,size=1m"}
	}
	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{Image: image, Labels: map[string]string{"berth.test": "queue-aof"}, ExposedPorts: network.PortSet{port: {}},
			Cmd: []string{"valkey-server", "--appendonly", "yes", "--appendfsync", "everysec", "--save", "", "--maxmemory", "32mb", "--maxmemory-policy", "noeviction"}},
		HostConfig: host,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = cli.ContainerRemove(context.Background(), created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	})
	var c conn
	start := func() {
		t.Helper()
		if _, err := cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
			t.Fatal(err)
		}
		ins, err := cli.ContainerInspect(ctx, created.ID, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		c.addr = "127.0.0.1:" + ins.Container.NetworkSettings.Ports[port][0].HostPort
		for deadline := time.Now().Add(10 * time.Second); ; {
			replies, err := c.Exec(ctx, valkey.Args("PING"))
			if err == nil && string(replies[0].GetStr()) == "PONG" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("Valkey not ready: %v", err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	start()
	restart := func() {
		t.Helper()
		if _, err := cli.ContainerKill(ctx, created.ID, client.ContainerKillOptions{Signal: "SIGKILL"}); err != nil {
			t.Fatal(err)
		}
		wait := cli.ContainerWait(ctx, created.ID, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
		select {
		case <-wait.Result:
		case err := <-wait.Error:
			t.Fatal(err)
		case <-time.After(10 * time.Second):
			t.Fatal("Valkey did not stop")
		}
		start()
	}
	// Docker may assign another published port on restart; resolve before each call.
	return c, func() conn {
		restart()
		return c
	}
}

func TestQueueLocalAOFRestart(t *testing.T) {
	c, restart := durableValkey(t, false)
	ctx := context.Background()
	d := Def{Env: "durable", Name: "jobs"}
	now := time.Now()
	msgs := []New{{ID: "msg_ack", Sealed: []byte("ack")}, {ID: "msg_retry", Sealed: []byte("retry")}, {ID: "msg_ready", Sealed: []byte("ready"), DedupID: "stable-id"}}
	if _, err := PublishBatch(ctx, c, d, msgs, now, 100); err != nil {
		t.Fatal(err)
	}
	claimed, err := Claim(ctx, c, d, now, 2, time.Minute, 0, 0, "node")
	if err != nil || len(claimed) != 2 {
		t.Fatalf("claim=%v error=%v", claimed, err)
	}
	if _, err := Ack(ctx, c, d, now, Outcome{}, claimed[0].Lease()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Fail(ctx, c, d, now, Outcome{}, time.Hour, claimed[1].Lease()); err != nil {
		t.Fatal(err)
	}
	a := AlarmDef(d.Env, time.Minute)
	for _, key := range []string{"pending", "cancelled"} {
		if _, err := SetAlarm(ctx, c, a, key, New{ID: "alarm_" + key, Sealed: []byte(key)}, now.Add(time.Hour), now, 100); err != nil {
			t.Fatal(err)
		}
	}
	if err := CancelAlarm(ctx, c, a, "cancelled"); err != nil {
		t.Fatal(err)
	}
	c = restart()
	if _, err := GetMessage(ctx, c, d, "msg_ack"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("acked message resurrected: %v", err)
	}
	for id, state := range map[string]string{"msg_retry": "delayed", "msg_ready": "ready"} {
		m, err := GetMessage(ctx, c, d, id)
		if err != nil || m.State != state {
			t.Fatalf("%s after restart=%v error=%v", id, m, err)
		}
	}
	if alarm, err := GetAlarm(ctx, c, a, "pending"); err != nil || alarm.ID != "alarm_pending" {
		t.Fatalf("alarm=%v error=%v", alarm, err)
	}
	if _, err := GetAlarm(ctx, c, a, "cancelled"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cancelled alarm resurrected: %v", err)
	}

	// A duplicate send on a fresh connection must advance that connection's log
	// offset while retaining the original dedup expiry and original message id.
	offset := func() int64 {
		r, err := c.Exec(ctx, valkey.Args("INFO", "replication"))
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(r[0].GetStr()), "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "master_repl_offset:"); ok {
				n, _ := strconv.ParseInt(v, 10, 64)
				return n
			}
		}
		t.Fatal("missing replication offset")
		return 0
	}
	ttl, _ := c.Exec(ctx, valkey.Args("PTTL", d.Base()+"dd:stable-id"))
	before := offset()
	id, dup, err := Publish(ctx, c, d, New{ID: "msg_duplicate", Sealed: []byte("new"), DedupID: "stable-id"}, now, 100)
	if err != nil || !dup || id != "msg_ready" || offset() <= before {
		t.Fatalf("duplicate=%s %v error=%v", id, dup, err)
	}
	afterTTL, _ := c.Exec(ctx, valkey.Args("PTTL", d.Base()+"dd:stable-id"))
	if afterTTL[0].GetInt() > ttl[0].GetInt() {
		t.Fatal("dedup expiry extended")
	}
	before = offset()
	empty := Def{Env: d.Env, Name: "empty"}
	if _, err := Claim(ctx, c, empty, now, 10, time.Minute, 0, 0, "node"); err != nil {
		t.Fatal(err)
	}
	if err := Tick(ctx, c, empty, now, "node"); err != nil {
		t.Fatal(err)
	}
	if offset() != before {
		t.Fatal("empty polling wrote to AOF")
	}
	if _, err := c.Exec(ctx, valkey.Args("CONFIG", "SET", "appendonly", "no")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Publish(ctx, c, d, New{ID: "msg_noaof", Sealed: []byte("x")}, now, 100); !errors.Is(err, ErrDurabilityUnknown) {
		t.Fatalf("AOF disabled accepted: %v", err)
	}
}

func TestQueueAOFFullDiskRefusesSuccess(t *testing.T) {
	c, _ := durableValkey(t, true)
	ctx := context.Background()
	d := Def{Env: "full", Name: "jobs"}
	var got error
	for i := 0; i < 32; i++ {
		_, _, got = Publish(ctx, c, d, New{ID: "msg_" + strconv.Itoa(i), Sealed: []byte(strings.Repeat("x", 128<<10))}, time.Now(), 100)
		if got != nil {
			break
		}
	}
	if !errors.Is(got, ErrDurabilityUnknown) {
		t.Fatalf("full AOF disk should fail closed, got %v", got)
	}
	r, err := c.Exec(ctx, valkey.Args("INFO", "persistence"))
	if err != nil {
		t.Fatal(err)
	}
	if err := valkey.CheckPersistence(string(r[0].GetStr())); err == nil {
		t.Fatal("AOF write failure reported healthy")
	}
}
