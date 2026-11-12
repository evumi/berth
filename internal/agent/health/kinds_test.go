package health

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc"
	grpchealth "google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/evumi/berth/internal/agentpb"
)

// grpcServer serves grpc.health.v1 on a loopback port: "" SERVING, "pkg.Down" NOT_SERVING.
func grpcServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer()
	h := grpchealth.NewServer()
	h.SetServingStatus("pkg.Up", healthpb.HealthCheckResponse_SERVING)
	h.SetServingStatus("pkg.Down", healthpb.HealthCheckResponse_NOT_SERVING)
	healthpb.RegisterHealthServer(s, h)
	go s.Serve(ln)
	t.Cleanup(s.Stop)
	return ln.Addr().String()
}

// healthState is a running container with a Docker health status and secret env values.
type healthState struct {
	*fakeState
	status, output string
	reads          atomic.Int32
}

func (f *healthState) ContainerHealth(context.Context, string) (string, string, error) {
	f.reads.Add(1)
	return f.status, f.output, nil
}

func (f *healthState) ContainerSecrets(context.Context, string) ([]string, error) {
	return []string{"hunter2-secret"}, nil
}

func TestProbeSelection(t *testing.T) {
	grpcAddr := grpcServer(t)
	tests := []struct {
		name    string
		state   ContainerState
		req     *agentpb.CheckHealth
		healthy bool
		detail  string // substring of the detail
	}{
		{"grpc whole server", nil, &agentpb.CheckHealth{BackendAddr: grpcAddr, Probe: ProbeGRPC}, true, "healthy"},
		{"grpc named service", nil, &agentpb.CheckHealth{BackendAddr: grpcAddr, Probe: ProbeGRPC, GrpcService: "pkg.Up"}, true, "healthy"},
		{"grpc not serving", nil, &agentpb.CheckHealth{BackendAddr: grpcAddr, Probe: ProbeGRPC, GrpcService: "pkg.Down"}, false, "NOT_SERVING"},
		{"grpc unknown service", nil, &agentpb.CheckHealth{BackendAddr: grpcAddr, Probe: ProbeGRPC, GrpcService: "pkg.Missing"}, false, "NotFound"},
		{"grpc needs an address", nil, &agentpb.CheckHealth{Probe: ProbeGRPC}, false, "invalid backend address"},
		{"container healthy", &healthState{fakeState: running(), status: "healthy"}, &agentpb.CheckHealth{ContainerId: "c1", Probe: ProbeContainer}, true, "healthy"},
		{"container unhealthy is redacted", &healthState{fakeState: running(), status: "unhealthy", output: "queue auth failed: hunter2-secret"}, &agentpb.CheckHealth{ContainerId: "c1", Probe: ProbeContainer}, false, "unhealthy: queue auth failed: ***"},
		{"container still starting", &healthState{fakeState: running(), status: "starting"}, &agentpb.CheckHealth{ContainerId: "c1", Probe: ProbeContainer}, false, "has not passed yet"},
		// Created before the service got a health command: running is healthy at runtime, but a
		// deploy waiting for its own check needs one.
		{"container without a check at runtime", &healthState{fakeState: running()}, &agentpb.CheckHealth{ContainerId: "c1", Probe: ProbeContainer}, true, "healthy"},
		{"container without a check in a deploy", &healthState{fakeState: running()}, &agentpb.CheckHealth{ContainerId: "c1", Probe: ProbeContainer, ContainerHealthRequired: true}, false, "no health check"},
		{"container without a check that exited", &healthState{fakeState: &fakeState{}}, &agentpb.CheckHealth{ContainerId: "c1", Probe: ProbeContainer}, false, "not running"},
		{"container probe needs a container", &healthState{fakeState: running(), status: "healthy"}, &agentpb.CheckHealth{Probe: ProbeContainer}, false, "without a container"},
		{"container probe on an agent without health status", running(), &agentpb.CheckHealth{ContainerId: "c1", Probe: ProbeContainer}, false, "not available"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := &Checker{State: tc.state, Unit: 10 * time.Millisecond}
			tc.req.IntervalSeconds, tc.req.TimeoutSeconds, tc.req.HealthyThreshold, tc.req.StartTimeoutSeconds = 1, 50, 1, 30
			res := c.Check(context.Background(), tc.req)
			if res.GetHealthy() != tc.healthy || !strings.Contains(res.GetDetail(), tc.detail) {
				t.Fatalf("healthy=%v detail=%q, want healthy=%v containing %q", res.GetHealthy(), res.GetDetail(), tc.healthy, tc.detail)
			}
			if strings.Contains(res.GetDetail(), "hunter2-secret") {
				t.Fatal("secret in detail")
			}
		})
	}
}

// An older panel never sends probe "grpc" to a grpc service; a TCP connect still passes.
func TestGRPCServerPassesTCP(t *testing.T) {
	addr := grpcServer(t)
	c := &Checker{Unit: 10 * time.Millisecond}
	if res := c.Check(context.Background(), &agentpb.CheckHealth{BackendAddr: addr, HealthyThreshold: 1, StartTimeoutSeconds: 30}); !res.GetHealthy() {
		t.Fatalf("tcp %+v", res)
	}
}

// The output is redacted whole and only then shortened: a secret across the cut never leaks a
// prefix, and the cut never splits a rune.
func TestContainerDetailRedactedBeforeClip(t *testing.T) {
	for _, at := range []int{maxDetail - 40, maxDetail - 30, maxDetail - 20, maxDetail - 10} {
		out := strings.Repeat("é", at/2) + "hunter2-secret" + strings.Repeat("x", 400)
		st := &healthState{fakeState: running(), status: "unhealthy", output: out}
		res := (&Checker{State: st, Unit: 10 * time.Millisecond}).Check(context.Background(),
			&agentpb.CheckHealth{ContainerId: "c1", Probe: ProbeContainer, HealthyThreshold: 1, StartTimeoutSeconds: 5, IntervalSeconds: 1})
		d := res.GetDetail()
		if strings.Contains(d, "hunter") || len(d) > maxDetail+len("…") || !utf8.ValidString(d) {
			t.Fatalf("secret at %d: detail %q", at, d)
		}
	}
}
