package health

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

// Probes for the non-HTTP service kinds (core.ServiceKind), selected by CheckHealth.probe.
const (
	// ProbeGRPC asks grpc.health.v1 over h2c (CheckHealth.grpc_service names the service).
	ProbeGRPC = "grpc"
	// ProbeContainer reads the container's Docker health status: a background service's
	// RunContainer.healthcheck_command, which Docker runs in the container.
	ProbeContainer = "container"
)

// ContainerHealth is implemented by a ContainerState that reads Docker's health status of a
// managed container: "starting", "healthy", "unhealthy", or "" without a health check Berth
// set, and the output of the latest check.
type ContainerHealth interface {
	ContainerHealth(ctx context.Context, containerID string) (status, output string, err error)
}

// probeGRPC passes when the server reports SERVING for service ("" = the server as a whole).
func probeGRPC(ctx context.Context, addr string, timeout time.Duration, service string) error {
	// passthrough: addr is an ip:port, never resolved; WithNoProxy: probes never go through
	// HTTPS_PROXY, like the HTTP probe.
	conn, err := grpc.NewClient("passthrough:///"+addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithNoProxy())
	if err != nil {
		return fmt.Errorf("grpc health: %w", err)
	}
	defer conn.Close()
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := healthpb.NewHealthClient(conn).Check(cctx, &healthpb.HealthCheckRequest{Service: service})
	if err != nil {
		if s, ok := status.FromError(err); ok {
			// The status message can carry dial details with addresses; the code is the reason.
			return fmt.Errorf("grpc health: %s", s.Code())
		}
		return errors.New("grpc health: check failed")
	}
	if st := resp.GetStatus(); st != healthpb.HealthCheckResponse_SERVING {
		return fmt.Errorf("grpc health: %s", st)
	}
	return nil
}

// probeContainer passes once Docker reports the container healthy. Docker runs the check on its
// own interval, so this only reads the latest result. A container without a Berth health check
// (created before the service got one) is healthy while it runs, unless required.
func (c *Checker) probeContainer(ctx context.Context, containerID string, required bool) error {
	ch, ok := c.State.(ContainerHealth)
	if !ok || containerID == "" {
		return errors.New("container health: not available on this agent")
	}
	st, out, err := ch.ContainerHealth(ctx, containerID)
	if err != nil {
		return fmt.Errorf("container health: %w", err)
	}
	switch st {
	case "healthy":
		return nil
	case "":
		if !required {
			return nil // Check already saw it running
		}
		return errors.New("container health: the container has no health check")
	case "starting":
		return errors.New("container health: the health command has not passed yet")
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return fmt.Errorf("container health: %s", st)
	}
	// Whole: Check redacts the container's secret values and only then shortens the detail, so a
	// secret is never cut in half before it could be matched.
	return fmt.Errorf("container health: %s: %s", st, out)
}
