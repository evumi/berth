package queues

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/valkey"
	"github.com/evumi/berth/internal/agentpb"
)

type execFunc func(context.Context, ...[][]byte) ([]*agentpb.ValkeyReply, error)

func (f execFunc) Exec(ctx context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) {
	return f(ctx, cmds...)
}

func fsynced(local int64) *agentpb.ValkeyReply {
	return &agentpb.ValkeyReply{IsArray: true, Array: []*agentpb.ValkeyReply{{IsInt: true, Int: local}, {IsInt: true}}}
}

func TestDurableWriteFailuresAreUnknownAndNeverRetried(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply *agentpb.ValkeyReply
		err   error
	}{
		{"timeout count", fsynced(0), nil},
		{"AOF disabled", &agentpb.ValkeyReply{Error: "ERR WAITAOF cannot be used when appendonly is disabled"}, nil},
		{"unsupported", &agentpb.ValkeyReply{Error: "ERR unknown command WAITAOF"}, nil},
		{"AOF error", &agentpb.ValkeyReply{Error: "MISCONF AOF write error: sensitive backend detail"}, nil},
		{"invalid reply", &agentpb.ValkeyReply{Str: []byte("OK")}, nil},
		{"connection lost", nil, io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			ex := execFunc(func(_ context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) {
				calls++
				return []*agentpb.ValkeyReply{{IsInt: true, Int: 1}, tc.reply}, tc.err
			})
			_, err := Ack(context.Background(), ex, Def{Env: "env", Name: "jobs"}, time.Now(), Outcome{}, "msg.1")
			if !errors.Is(err, ErrDurabilityUnknown) || calls != 1 {
				t.Fatalf("error=%v calls=%d", err, calls)
			}
			if strings.Contains(err.Error(), "sensitive") {
				t.Fatal("backend detail escaped")
			}
		})
	}
}

func TestPublishBatchSharesOnePersistenceBarrier(t *testing.T) {
	calls := 0
	ex := execFunc(func(_ context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) {
		calls++
		if len(cmds) != 4 || string(cmds[3][0]) != "WAITAOF" {
			t.Fatalf("commands=%v", cmds)
		}
		out := make([]*agentpb.ValkeyReply, 0, 4)
		for i := range 3 {
			if op := string(cmds[i][0]); op != "EVAL" && op != "EVALSHA" {
				t.Fatalf("expected publish scripts, got %q", op)
			}
			out = append(out, &agentpb.ValkeyReply{IsArray: true, Array: []*agentpb.ValkeyReply{{Str: []byte(fmt.Sprint(i))}, {IsInt: true}}})
		}
		return append(out, fsynced(1)), nil
	})
	out, err := PublishBatch(context.Background(), ex, Def{Env: "e", Name: "q"}, []New{{ID: "a"}, {ID: "b"}, {ID: "c"}}, time.Now(), 10)
	if err != nil || len(out) != 3 || calls != 1 {
		t.Fatalf("out=%v error=%v calls=%d", out, err, calls)
	}
}

func TestWriteAndWAITAOFUseOneRESPConnection(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c := valkey.NewConn(ctx, client)
	defer c.Close()
	got := make(chan error, 1)
	go func() {
		r := bufio.NewReader(server)
		read := func() ([]string, error) {
			var n int
			if _, err := fmt.Fscanf(r, "*%d\r\n", &n); err != nil {
				return nil, err
			}
			out := make([]string, n)
			for i := range n {
				var size int
				if _, err := fmt.Fscanf(r, "$%d\r\n", &size); err != nil {
					return nil, err
				}
				b := make([]byte, size+2)
				if _, err := io.ReadFull(r, b); err != nil {
					return nil, err
				}
				out[i] = string(b[:size])
			}
			return out, nil
		}
		first, err := read()
		if err == nil && first[0] != "EVAL" && first[0] != "EVALSHA" {
			err = fmt.Errorf("first command: %v", first)
		}
		if err == nil {
			var second []string
			second, err = read()
			if err == nil && strings.Join(second, " ") != "WAITAOF 1 0 5000" {
				err = fmt.Errorf("second command: %v", second)
			}
		}
		if err == nil {
			_, err = io.WriteString(server, ":1\r\n*2\r\n:1\r\n:0\r\n")
		}
		got <- err
	}()
	ex := execFunc(func(_ context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) { return c.Pipeline(cmds) })
	n, err := Ack(ctx, ex, Def{Env: "e", Name: "q"}, time.Now(), Outcome{}, "msg.1")
	if err != nil || n != 1 {
		t.Fatalf("ack=%d error=%v", n, err)
	}
	if err := <-got; err != nil {
		t.Fatal(err)
	}
}

func TestPartialBatchReportsUncertainOutcome(t *testing.T) {
	ex := execFunc(func(_ context.Context, _ ...[][]byte) ([]*agentpb.ValkeyReply, error) {
		return []*agentpb.ValkeyReply{{IsArray: true}, &agentpb.ValkeyReply{Error: "OOM command not allowed"}, fsynced(1)}, nil
	})
	_, err := PublishBatch(context.Background(), ex, Def{Env: "e", Name: "q"}, []New{{ID: "a"}, {ID: "b"}}, time.Now(), 10)
	if !errors.Is(err, ErrDurabilityUnknown) {
		t.Fatalf("error=%v", err)
	}
}

func TestDurableGenerationScopedWrites(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 27, 1, 0, 0, 0, time.FixedZone("UTC+8", 8*60*60))
	for _, namespace := range []string{Prefix("env_preview"), "e-g:env_preview:abcdefghijklmnopqrst:"} {
		t.Run(namespace, func(t *testing.T) {
			d := Def{Env: "env_preview", Name: "jobs", Namespace: namespace}
			alarm := AlarmDef(d.Env, time.Minute)
			alarm.Namespace = namespace
			for _, operation := range []struct {
				name string
				run  func(Execer) error
			}{
				{"publish", func(ex Execer) error {
					_, _, err := Publish(ctx, ex, d, New{ID: "msg"}, now, 10)
					return err
				}},
				{"batch", func(ex Execer) error {
					_, err := PublishBatch(ctx, ex, d, []New{{ID: "first"}, {ID: "second"}}, now, 10)
					return err
				}},
				{"alarm", func(ex Execer) error {
					_, err := SetAlarm(ctx, ex, alarm, "scheduled", New{ID: "alarm"}, now.Add(time.Hour), now, 10)
					return err
				}},
				{"delete generation", func(ex Execer) error { return DeleteNamespaceData(ctx, ex, namespace) }},
			} {
				t.Run(operation.name, func(t *testing.T) {
					for _, acknowledged := range []int64{0, 1} {
						calls := 0
						ex := execFunc(func(_ context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) {
							calls++
							if len(cmds) < 2 || string(cmds[len(cmds)-1][0]) != "WAITAOF" {
								t.Fatal("write omitted its same-connection persistence barrier")
							}
							var replies []*agentpb.ValkeyReply
							for _, cmd := range cmds[:len(cmds)-1] {
								if string(cmd[2]) == "0" {
									if string(cmd[3]) != namespace+"q:" {
										t.Fatal("cleanup selected a different environment generation")
									}
									replies = append(replies, &agentpb.ValkeyReply{IsInt: true})
									continue
								}
								// A generation's restricted ACL must permit both the message
								// key and quota counter; a legacy day key makes sends fail.
								if string(cmd[2]) != "2" || !strings.HasPrefix(string(cmd[3]), namespace+"q:") || string(cmd[4]) != namespace+"qday:20261026" {
									t.Fatalf("message/quota keys escaped their generation: %q", cmd[2:5])
								}
								replies = append(replies, &agentpb.ValkeyReply{IsArray: true, Array: []*agentpb.ValkeyReply{{Str: []byte("msg")}, {IsInt: true}}})
							}
							return append(replies, fsynced(acknowledged)), nil
						})
						err := operation.run(ex)
						if calls != 1 || acknowledged == 0 && !errors.Is(err, ErrDurabilityUnknown) || acknowledged == 1 && err != nil {
							t.Fatalf("fsynced=%d calls=%d error=%v", acknowledged, calls, err)
						}
					}
				})
			}
		})
	}
}

type replicatedExec struct{ execFunc }

func (replicatedExec) ReplicaAcks() int { return 1 }

func TestDurableWritesWaitForAReplica(t *testing.T) {
	for _, tc := range []struct {
		name     string
		replicas int64
		ok       bool
	}{{"replica fsynced", 1, true}, {"no replica in time", 0, false}} {
		t.Run(tc.name, func(t *testing.T) {
			ex := replicatedExec{func(_ context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) {
				w := cmds[len(cmds)-1]
				if string(w[0]) != "WAITAOF" || string(w[1]) != "1" || string(w[2]) != "1" {
					t.Fatalf("barrier %q", w)
				}
				ack := &agentpb.ValkeyReply{IsArray: true, Array: []*agentpb.ValkeyReply{{IsInt: true, Int: 1}, {IsInt: true, Int: tc.replicas}}}
				return []*agentpb.ValkeyReply{{IsInt: true, Int: 1}, ack}, nil
			}}
			_, err := Ack(context.Background(), ex, Def{Env: "env", Name: "jobs"}, time.Now(), Outcome{}, "msg.1")
			if tc.ok != (err == nil) || !tc.ok && !errors.Is(err, ErrDurabilityUnknown) {
				t.Fatalf("error=%v", err)
			}
		})
	}
}

func TestEvalSHANoScriptFallback(t *testing.T) {
	calls := 0
	var seenOps [][]string
	ex := execFunc(func(_ context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) {
		calls++
		ops := make([]string, len(cmds))
		for i, c := range cmds {
			ops[i] = string(c[0])
		}
		seenOps = append(seenOps, ops)
		if calls == 1 {
			return []*agentpb.ValkeyReply{
				{Error: "NOSCRIPT No matching script. Please use EVAL."},
				{Error: "NOSCRIPT No matching script. Please use EVAL."},
				fsynced(1),
			}, nil
		}
		return []*agentpb.ValkeyReply{
			{IsArray: true, Array: []*agentpb.ValkeyReply{{Str: []byte("a")}, {IsInt: true}}},
			{IsArray: true, Array: []*agentpb.ValkeyReply{{Str: []byte("b")}, {IsInt: true}}},
			fsynced(1),
		}, nil
	})
	out, err := PublishBatch(context.Background(), ex, Def{Env: "e", Name: "q"}, []New{{ID: "a"}, {ID: "b"}}, time.Now(), 10)
	if err != nil || len(out) != 2 || calls != 2 {
		t.Fatalf("out=%v err=%v calls=%d", out, err, calls)
	}
	if strings.Join(seenOps[0], ",") != "EVALSHA,EVALSHA,WAITAOF" {
		t.Fatalf("attempt 1 ops = %v", seenOps[0])
	}
	// Fallback upgrades only the first call to EVAL so Valkey caches it for the rest of the batch.
	if strings.Join(seenOps[1], ",") != "EVAL,EVALSHA,WAITAOF" {
		t.Fatalf("attempt 2 ops = %v", seenOps[1])
	}
}

func TestIdleClaimAndTickSkipWAITAOF(t *testing.T) {
	sawWAITAOF := false
	ex := execFunc(func(_ context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) {
		out := make([]*agentpb.ValkeyReply, len(cmds))
		for i, c := range cmds {
			op := string(c[0])
			if op == "WAITAOF" {
				sawWAITAOF = true
			}
			switch op {
			case "XLEN":
				out[i] = &agentpb.ValkeyReply{IsInt: true, Int: 0}
			case "ZRANGEBYSCORE":
				out[i] = &agentpb.ValkeyReply{IsArray: true}
			default:
				t.Fatalf("unexpected command on idle queue: %q", op)
			}
		}
		return out, nil
	})
	d := Def{Env: "e", Name: "idle"}
	cl, err := Claim(context.Background(), ex, d, time.Now(), 10, time.Minute, 0, 0, "n")
	if err != nil || len(cl) != 0 || sawWAITAOF {
		t.Fatalf("idle Claim: cl=%v err=%v sawWAITAOF=%v", cl, err, sawWAITAOF)
	}
	if err := Tick(context.Background(), ex, d, time.Now(), "n"); err != nil || sawWAITAOF {
		t.Fatalf("idle Tick: err=%v sawWAITAOF=%v", err, sawWAITAOF)
	}
}

func TestTickAndClaimTrimExpiredDLQ(t *testing.T) {
	// tick() must trim expired DLQ entries itself (not only dead()), so scriptTick and
	// scriptClaim clean up expired DLQ entries even when no new message dies.
	_, tickBody, ok := strings.Cut(luaLib, "local function tick(")
	if !ok {
		t.Fatal("luaLib missing tick function")
	}
	if !strings.Contains(tickBody, `redis.call("ZREMRANGEBYSCORE", b .. "dlq", "-inf", now - ret)`) {
		t.Fatalf("tick() does not trim expired DLQ entries:\n%s", tickBody)
	}
	for name, src := range map[string]string{"scriptTick": scriptTick, "scriptClaim": scriptClaim} {
		if !strings.Contains(src, `redis.call("ZREMRANGEBYSCORE", b .. "dlq", "-inf", now - ret)`) {
			t.Fatalf("%s missing DLQ trim", name)
		}
	}

	// Verify Tick() and Claim() both probe b+"dlq" in their fast check and run their Lua
	// script when an expired DLQ entry exists even if ready/delayed/inflight are empty.
	d := Def{Env: "e", Name: "q", Retention: time.Hour}
	now := time.UnixMilli(1761470000000)
	wantCutoff := ms(now.Add(-d.retention()))

	for _, mode := range []string{"tick", "claim"} {
		t.Run(mode, func(t *testing.T) {
			sawDLQCheck := false
			sawScript := false
			ex := execFunc(func(_ context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) {
				out := make([]*agentpb.ValkeyReply, len(cmds))
				for i, c := range cmds {
					switch string(c[0]) {
					case "XLEN":
						out[i] = &agentpb.ValkeyReply{IsInt: true, Int: 0}
					case "ZRANGEBYSCORE":
						if string(c[1]) == d.Base()+"dlq" {
							sawDLQCheck = true
							if string(c[3]) != wantCutoff {
								t.Fatalf("dlq cutoff = %s, want %s", string(c[3]), wantCutoff)
							}
							out[i] = &agentpb.ValkeyReply{IsArray: true, Array: []*agentpb.ValkeyReply{{Str: []byte("msg_old")}}}
						} else {
							out[i] = &agentpb.ValkeyReply{IsArray: true}
						}
					case "EVALSHA", "EVAL":
						sawScript = true
						if mode == "tick" {
							out[i] = &agentpb.ValkeyReply{IsInt: true, Int: 1}
						} else {
							out[i] = &agentpb.ValkeyReply{IsArray: true}
						}
					case "WAITAOF":
						t.Fatalf("mode %s unexpectedly sent WAITAOF", mode)
					default:
						t.Fatalf("unexpected command %q", string(c[0]))
					}
				}
				return out, nil
			})
			if mode == "tick" {
				if err := Tick(context.Background(), ex, d, now, "n"); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := Claim(context.Background(), ex, d, now, 10, time.Minute, 0, 0, "n"); err != nil {
					t.Fatal(err)
				}
			}
			if !sawDLQCheck || !sawScript {
				t.Fatalf("mode %s: sawDLQCheck=%v sawScript=%v, want both true", mode, sawDLQCheck, sawScript)
			}
		})
	}
}

func TestActiveClaimAndTickNeverWaitAOF(t *testing.T) {
	d := Def{Env: "e", Name: "active"}
	now := time.UnixMilli(1761470000000)
	t.Run("claim", func(t *testing.T) {
		sawScript := false
		ex := execFunc(func(_ context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) {
			out := make([]*agentpb.ValkeyReply, len(cmds))
			for i, c := range cmds {
				switch string(c[0]) {
				case "WAITAOF":
					t.Fatal("Claim must not invoke WAITAOF")
				case "XLEN":
					out[i] = &agentpb.ValkeyReply{IsInt: true, Int: 1}
				case "ZRANGEBYSCORE":
					out[i] = &agentpb.ValkeyReply{IsArray: true}
				case "EVALSHA", "EVAL":
					sawScript = true
					out[i] = &agentpb.ValkeyReply{IsArray: true, Array: []*agentpb.ValkeyReply{{
						IsArray: true,
						Array: []*agentpb.ValkeyReply{
							{Str: []byte("msg_1")},
							{Str: []byte("sealed")},
							{Str: []byte("")},
							{IsInt: true, Int: 1},
							{Str: []byte("1761470000000")},
							{Str: []byte("0")},
						},
					}}}
				default:
					t.Fatalf("unexpected command %q", string(c[0]))
				}
			}
			return out, nil
		})
		cl, err := Claim(context.Background(), ex, d, now, 10, time.Minute, 0, 0, "n")
		if err != nil || len(cl) != 1 || cl[0].ID != "msg_1" || !sawScript {
			t.Fatalf("claim=%+v err=%v sawScript=%v", cl, err, sawScript)
		}
	})
	t.Run("tick", func(t *testing.T) {
		sawScript := false
		ex := execFunc(func(_ context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) {
			out := make([]*agentpb.ValkeyReply, len(cmds))
			for i, c := range cmds {
				switch string(c[0]) {
				case "WAITAOF":
					t.Fatal("Tick must not invoke WAITAOF")
				case "ZRANGEBYSCORE":
					out[i] = &agentpb.ValkeyReply{IsArray: true, Array: []*agentpb.ValkeyReply{{Str: []byte("msg_due")}}}
				case "EVALSHA", "EVAL":
					sawScript = true
					out[i] = &agentpb.ValkeyReply{IsInt: true, Int: 1}
				default:
					t.Fatalf("unexpected command %q", string(c[0]))
				}
			}
			return out, nil
		})
		if err := Tick(context.Background(), ex, d, now, "n"); err != nil || !sawScript {
			t.Fatalf("tick err=%v sawScript=%v", err, sawScript)
		}
	})
	t.Run("replicated_claim_and_tick_preserve_waitaof", func(t *testing.T) {
		for _, mode := range []string{"claim", "tick"} {
			for _, replicaCount := range []int64{1, 0} {
				sawWaitAOF := false
				ex := replicatedExec{func(_ context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) {
					out := make([]*agentpb.ValkeyReply, len(cmds))
					for i, c := range cmds {
						switch string(c[0]) {
						case "XLEN":
							out[i] = &agentpb.ValkeyReply{IsInt: true, Int: 1}
						case "ZRANGEBYSCORE":
							out[i] = &agentpb.ValkeyReply{IsArray: true, Array: []*agentpb.ValkeyReply{{Str: []byte("msg_due")}}}
						case "EVALSHA", "EVAL":
							if mode == "tick" {
								out[i] = &agentpb.ValkeyReply{IsInt: true, Int: 1}
							} else {
								out[i] = &agentpb.ValkeyReply{IsArray: true}
							}
						case "WAITAOF":
							sawWaitAOF = true
							if string(c[1]) != "1" || string(c[2]) != "1" {
								t.Fatalf("mode %s WAITAOF args = %q", mode, c)
							}
							out[i] = &agentpb.ValkeyReply{IsArray: true, Array: []*agentpb.ValkeyReply{{IsInt: true, Int: 1}, {IsInt: true, Int: replicaCount}}}
						default:
							t.Fatalf("unexpected command %q", string(c[0]))
						}
					}
					return out, nil
				}}
				var err error
				if mode == "tick" {
					err = Tick(context.Background(), ex, d, now, "n")
				} else {
					_, err = Claim(context.Background(), ex, d, now, 10, time.Minute, 0, 0, "n")
				}
				if !sawWaitAOF {
					t.Fatalf("replicated %s omitted WAITAOF", mode)
				}
				if replicaCount == 1 && err != nil {
					t.Fatalf("replicated %s failed with acked replica: %v", mode, err)
				}
				if replicaCount == 0 && !errors.Is(err, ErrDurabilityUnknown) {
					t.Fatalf("replicated %s without replica ack err=%v, want ErrDurabilityUnknown", mode, err)
				}
			}
		}
	})
}

func TestPublishEmitsWakeEvent(t *testing.T) {
	if !strings.Contains(scriptPublish, `redis.call("PUBLISH", b .. "wake", "1")`) {
		t.Fatal("scriptPublish missing PUBLISH wake event")
	}
	if !strings.Contains(luaLib, `redis.call("PUBLISH", b .. "wake", "1")`) {
		t.Fatal("luaLib ready() missing PUBLISH wake event")
	}
	d := Def{Env: "env1", Name: "jobs"}
	if got := d.WakeChannel(); got != "e:env1:q:jobs:wake" {
		t.Fatalf("WakeChannel() = %q", got)
	}
}
