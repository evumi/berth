package valkey

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
)

// Labels and settings shared with the panel (internal/panel/capabilities).
const (
	LabelInstance = "berth.instance"
	LabelPlatform = "berth.platform"
	Platform      = "valkey"
	Port          = 6379
	PasswordEnv   = "REDIS_PASSWORD"
	// MaxCommands bounds one ValkeyExec pipeline.
	MaxCommands = 1024
	execTimeout = 30 * time.Second
)

// Inspector is the slice of the Docker client Runner needs.
type Inspector interface {
	ContainerInspect(ctx context.Context, id string, opts client.ContainerInspectOptions) (client.ContainerInspectResult, error)
}

// Runner runs ValkeyExec against containers of the local Docker daemon.
type Runner struct {
	Docker Inspector
}

// Target finds the platform Valkey container's backend binding and admin password. Only a
// running container the agent manages with berth.platform=valkey qualifies, and only a binding
// to a specific host address (loopback or the mesh IP), never an external one.
func Target(c container.InspectResponse) (addr, password string, err error) {
	if c.Config == nil || c.Config.Labels[LabelInstance] == "" || c.Config.Labels[LabelPlatform] != Platform {
		return "", "", errors.New("the container is not a platform-managed Valkey")
	}
	if c.State == nil || !c.State.Running {
		return "", "", errors.New("the Valkey container is not running")
	}
	for _, e := range c.Config.Env {
		if v, ok := strings.CutPrefix(e, PasswordEnv+"="); ok {
			password = v
		}
	}
	if password == "" {
		return "", "", errors.New("the Valkey container has no admin password")
	}
	if c.NetworkSettings != nil {
		port, _ := network.PortFrom(Port, network.TCP)
		for _, b := range c.NetworkSettings.Ports[port] {
			if !b.HostIP.IsValid() || b.HostIP.IsUnspecified() {
				continue
			}
			hp, err := strconv.Atoi(b.HostPort)
			if err != nil || hp <= 0 || hp > 65535 {
				continue
			}
			return netip.AddrPortFrom(b.HostIP, uint16(hp)).String(), password, nil
		}
	}
	return "", "", errors.New("the Valkey container has no backend port binding")
}

// Exec runs the request's commands as one pipeline after AUTH as the default (admin) user.
func (r *Runner) Exec(ctx context.Context, req *agentpb.ValkeyExec) (*agentpb.ValkeyResult, error) {
	if len(req.GetCommands()) == 0 || len(req.GetCommands()) > MaxCommands {
		return nil, fmt.Errorf("valkey: between 1 and %d commands", MaxCommands)
	}
	ctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	ins, err := r.Docker.ContainerInspect(ctx, req.GetContainerId(), client.ContainerInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("valkey container: %w", err)
	}
	addr, pw, err := Target(ins.Container)
	if err != nil {
		return nil, err
	}
	red := redact.New([]string{pw})
	res, err := Run(ctx, addr, "", pw, req.GetCommands())
	if err != nil {
		return nil, errors.New(red.String(err.Error()))
	}
	return res, nil
}

// Run connects to addr, authenticates and runs cmds as one pipeline.
func Run(ctx context.Context, addr, user, password string, cmds []*agentpb.ValkeyCommand) (*agentpb.ValkeyResult, error) {
	return RunCounted(ctx, addr, user, password, cmds, 0)
}

// RunCounted is Run with elementCost bytes charged per reply element (see Conn.ElementCost).
func RunCounted(ctx context.Context, addr, user, password string, cmds []*agentpb.ValkeyCommand, elementCost int) (*agentpb.ValkeyResult, error) {
	c, err := Dial(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("valkey: connect: %w", stripAddr(err))
	}
	defer c.Close()
	c.ElementCost = elementCost
	if err := c.Auth(user, password); err != nil {
		return nil, err
	}
	args := make([][][]byte, len(cmds))
	for i, cmd := range cmds {
		args[i] = cmd.GetArgs()
	}
	replies, err := c.Pipeline(args)
	if err != nil {
		return nil, err
	}
	return &agentpb.ValkeyResult{Replies: replies}, nil
}

// stripAddr keeps the reason of a dial error without the local address it names.
func stripAddr(err error) error {
	var op interface{ Unwrap() error }
	if errors.As(err, &op) {
		if inner := op.Unwrap(); inner != nil {
			return inner
		}
	}
	return err
}
