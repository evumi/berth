package agentsrv

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// An agent that does not know config_files or entrypoint would start the container without
// them, so the send is refused; a capable agent gets both.
func TestServiceConfigSendRefusesIncapableConnection(t *testing.T) {
	for name, run := range map[string]*agentpb.RunContainer{
		"config files": {ConfigFiles: []*agentpb.ContainerFile{{Path: "/etc/app.yml", Content: []byte("secret: x")}}},
		"entrypoint":   {Entrypoint: []string{"/app"}},
		"user":         {User: "1000:1000"},
	} {
		t.Run(name, func(t *testing.T) {
			r, conns, streams := newExecRegistry(t, "n")
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, err := r.Send(ctx, "n", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: run}})
			if err == nil || !strings.Contains(err.Error(), "service config refused") || !strings.Contains(err.Error(), "upgrade") {
				t.Fatalf("incapable connection: %v", err)
			}
			if strings.Contains(err.Error(), "secret") || len(streams["n"].msgs()) != 0 {
				t.Fatal("content leaked or delivered to an incapable connection")
			}

			conns["n"].caps.ServiceConfig = true
			done := make(chan error, 1)
			go func() {
				_, err := r.Send(ctx, "n", &agentpb.PanelMessage{RequestId: "cfg", Cmd: &agentpb.PanelMessage_Run{Run: run}})
				done <- err
			}()
			waitFor(t, "capable send", func() bool { return len(streams["n"].msgs()) == 1 })
			r.mu.Lock()
			ch := r.pending["cfg"]
			r.mu.Unlock()
			ch <- &agentpb.CommandResult{RequestId: "cfg", Ok: true}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A job with a user, entrypoint or files needs Hello.job_service_config, which an agent that
// only runs instances with them does not have.
func TestJobServiceConfigSendRefusesIncapableConnection(t *testing.T) {
	for name, c := range map[string]*agentpb.RunContainer{
		"user":         {User: "1000"},
		"entrypoint":   {Entrypoint: []string{"/app"}},
		"config files": {ConfigFiles: []*agentpb.ContainerFile{{Path: "/etc/app.yml", Content: []byte("x")}}},
	} {
		t.Run(name, func(t *testing.T) {
			r, conns, streams := newExecRegistry(t, "n")
			conns["n"].caps.ServiceConfig = true // instances only
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, err := r.Send(ctx, "n", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RunJob{RunJob: &agentpb.RunJob{RunId: "r1", Container: c}}})
			if err == nil || !strings.Contains(err.Error(), "service config refused") {
				t.Fatalf("incapable connection: %v", err)
			}
			if len(streams["n"].msgs()) != 0 {
				t.Fatal("delivered to an incapable connection")
			}
		})
	}
}
