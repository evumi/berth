package agent

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

// fakeRuntime records calls; RunContainer blocks while gate is non-nil and open.
type fakeRuntime struct {
	runs     atomic.Int32
	runDelay time.Duration
	runErr   error
	logLines []string
	follow   bool // Logs blocks until ctx ends after emitting logLines
	events   chan *agentpb.ContainerEvent
	// pullEvents, when set, make PullImage succeed after reporting them to the progress sink.
	pullEvents []docker.PullEvent
	exited     bool     // ContainerRunning reports the container as exited
	secrets    []string // ContainerSecrets

	mu      sync.Mutex
	stopped []string
}

func (f *fakeRuntime) Capabilities(context.Context) (docker.Capabilities, error) {
	return docker.Capabilities{DockerVersion: "29.0.0-fake", Engine: "docker", EngineVersion: "29.0.0-fake", Runsc: true, NCPU: 4, MemTotalBytes: 8 << 30}, nil
}

func (f *fakeRuntime) ListManaged(context.Context) ([]*agentpb.RunningContainer, error) {
	return []*agentpb.RunningContainer{{InstanceId: "old", ContainerId: "c-old", State: "running", BackendAddr: "127.0.0.1:30000"}}, nil
}

func (f *fakeRuntime) EnsureNetwork(context.Context, *agentpb.EnsureNetwork) error { return nil }

func (f *fakeRuntime) RunContainer(ctx context.Context, req *agentpb.RunContainer) (*agentpb.RunContainerResult, error) {
	f.runs.Add(1)
	if f.runDelay > 0 {
		select {
		case <-time.After(f.runDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.runErr != nil {
		return nil, f.runErr
	}
	return &agentpb.RunContainerResult{ContainerId: "c-" + req.GetInstanceId(), BackendAddr: "127.0.0.1:31000"}, nil
}

func (f *fakeRuntime) StopContainer(_ context.Context, req *agentpb.StopContainer) error {
	f.mu.Lock()
	f.stopped = append(f.stopped, req.GetContainerId())
	f.mu.Unlock()
	return nil
}

func (f *fakeRuntime) RemoveContainer(context.Context, string) error { return nil }

func (f *fakeRuntime) PullImage(ctx context.Context, _ string, _ *agentpb.RegistryAuth) error {
	if f.pullEvents == nil {
		return errors.New("pull denied for user:hunter2pass")
	}
	if fn := docker.PullProgress(ctx); fn != nil {
		for _, ev := range f.pullEvents {
			fn(ev)
		}
	}
	return nil
}

func (f *fakeRuntime) ContainerSecrets(context.Context, string) ([]string, error) {
	return f.secrets, nil
}

func (f *fakeRuntime) ContainerRunning(context.Context, string) (bool, string, error) {
	if f.exited {
		return false, "exited with code 1", nil
	}
	return true, "", nil
}

func (f *fakeRuntime) Logs(ctx context.Context, req *agentpb.StreamLogs, emit func(docker.LogLine)) error {
	for _, l := range f.logLines {
		emit(docker.LogLine{InstanceID: req.GetInstanceId(), At: time.Now(), Data: []byte(l)})
	}
	if f.follow {
		<-ctx.Done()
	}
	return nil
}

func (f *fakeRuntime) Events(ctx context.Context, emit func(*agentpb.ContainerEvent)) error {
	if f.events == nil {
		<-ctx.Done()
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case e := <-f.events:
			emit(e)
		}
	}
}

func (f *fakeRuntime) Stats(context.Context) ([]*agentpb.ContainerStats, error) {
	return []*agentpb.ContainerStats{{InstanceId: "old", CpuMilli: 12, MemoryMb: 34}}, nil
}

type fakeBuilder struct{}

func (fakeBuilder) Build(_ context.Context, req *agentpb.Build, log func([]byte)) (*agentpb.BuildResult, error) {
	log([]byte("cloning with token " + req.GetGitToken()[:5]))
	log([]byte(req.GetGitToken()[5:] + "\nsecret is " + req.GetBuildSecrets()["NPM_TOKEN"] + "\n"))
	log([]byte("done"))
	return &agentpb.BuildResult{Image: req.GetImage(), Builder: "dockerfile"}, nil
}
