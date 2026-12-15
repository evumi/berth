package queues

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

func BenchmarkQueuesSealOpen(b *testing.B) {
	key, err := NewKey()
	if err != nil {
		b.Fatal(err)
	}
	aad := AAD{
		Org:     "org_01JXYZ00000000000000000001",
		Project: "prj_01JXYZ00000000000000000001",
		Env:     "env_01JXYZ00000000000000000001",
		Queue:   "jobs",
		ID:      "msg_abcdefghijklmnopqrstuvwxyz",
	}
	payload := Payload{
		Body:        []byte(`{"event":"order.created","order_id":"ord_987654321","items":[{"sku":"widget-1","qty":3}],"ts":1765764097}`),
		ContentType: ContentJSON,
	}

	b.SetBytes(int64(len(payload.Body)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		sealed, err := Seal(key, aad, payload)
		if err != nil {
			b.Fatal(err)
		}
		opened, err := Open(key, aad, sealed)
		if err != nil {
			b.Fatal(err)
		}
		if len(opened.Body) != len(payload.Body) {
			b.Fatalf("body length mismatch")
		}
	}
}

func BenchmarkQueuesPublishBatchArgs(b *testing.B) {
	def := Def{Env: "env_01JXYZ00000000000000000001", Name: "jobs"}
	now := time.Unix(1765764097, 0).UTC()
	msgs := make([]New, MaxBatch)
	for i := range msgs {
		msgs[i] = New{
			ID:     fmt.Sprintf("msg_aaaaaaaaaaaaaaaaaaaa%06d", i),
			Sealed: []byte("0123456789abcdef0123456789abcdef0123456789abcdef"),
			Size:   48,
		}
	}

	loaded := map[string]bool{}
	var wireBytes int64
	ex := execFunc(func(_ context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) {
		out := make([]*agentpb.ValkeyReply, len(cmds))
		for i, cmd := range cmds {
			for _, arg := range cmd {
				wireBytes += int64(len(arg))
			}
			op := string(cmd[0])
			switch op {
			case "WAITAOF":
				out[i] = &agentpb.ValkeyReply{
					IsArray: true,
					Array:   []*agentpb.ValkeyReply{{IsInt: true, Int: 1}, {IsInt: true, Int: 0}},
				}
			case "EVAL":
				sum := sha1.Sum(cmd[1])
				loaded[hex.EncodeToString(sum[:])] = true
				out[i] = &agentpb.ValkeyReply{
					IsArray: true,
					Array:   []*agentpb.ValkeyReply{{Str: cmd[5]}, {IsInt: true, Int: 0}},
				}
			case "EVALSHA":
				sha := string(cmd[1])
				if !loaded[sha] {
					out[i] = &agentpb.ValkeyReply{Error: "NOSCRIPT No matching script. Please use EVAL."}
				} else {
					out[i] = &agentpb.ValkeyReply{
						IsArray: true,
						Array:   []*agentpb.ValkeyReply{{Str: cmd[5]}, {IsInt: true, Int: 0}},
					}
				}
			case "SCRIPT":
				if len(cmd) >= 3 && string(cmd[1]) == "LOAD" {
					sum := sha1.Sum(cmd[2])
					sha := hex.EncodeToString(sum[:])
					loaded[sha] = true
					out[i] = &agentpb.ValkeyReply{Str: []byte(sha)}
				} else {
					out[i] = &agentpb.ValkeyReply{Str: []byte("OK")}
				}
			default:
				out[i] = &agentpb.ValkeyReply{Str: []byte("OK")}
			}
		}
		return out, nil
	})

	// Warm one call so EVALSHA script loading happens once before timed iterations.
	if _, err := PublishBatch(context.Background(), ex, def, msgs[:1], now, DefaultMessagesPerDay); err != nil {
		b.Fatal(err)
	}
	wireBytes = 0

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := PublishBatch(context.Background(), ex, def, msgs, now, DefaultMessagesPerDay); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(wireBytes)/float64(b.N), "wire-B/op")
}
