package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// runWith runs the CLI against a seeded test panel with the given stdin.
func runWith(t *testing.T, h http.HandlerFunc, in string, args ...string) (string, string, error) {
	t.Helper()
	for _, k := range []string{"BERTH_ORG", "BERTH_PROJECT", "BERTH_SERVICE", "BERTH_ENV"} {
		t.Setenv(k, "")
	}
	server := testPanel(t, h)
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	old := stdin
	stdin = strings.NewReader(in)
	t.Cleanup(func() { stdin = old })
	var out, errOut bytes.Buffer
	err := Run(context.Background(), append(args, "--panel", server.URL, "--config-dir", s.dir), &out, &errOut, "test")
	return out.String(), errOut.String(), err
}

func sseEvents(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for i := 0; i+1 < len(events); i += 2 {
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", events[i], events[i+1])
	}
}

func TestDeployWait(t *testing.T) {
	for _, final := range []string{"live", "failed"} {
		t.Run(final, func(t *testing.T) {
			out, errOut, err := runWith(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "POST /api/v1/orgs/org_a/services/svc_a/deployments":
					io.WriteString(w, `{"id":"dep_1","status":"queued"}`)
				case "GET /api/v1/orgs/org_a/deployments/dep_1/stream":
					sseEvents(w, "status", `{"status":"building"}`, "build_log", `{"chunk":"step 1\n"}`, "build_log", `{"chunk":"step 2\n"}`,
						"status", `{"status":"`+final+`","error":"exit 1"}`)
				case "GET /api/v1/orgs/org_a/deployments/dep_1":
					io.WriteString(w, `{"id":"dep_1","status":"`+final+`"}`)
				default:
					http.NotFound(w, r)
				}
			}, "", "deploy", "--org", "org_a", "--service", "svc_a", "--env", "env_a", "--wait")
			if !strings.Contains(errOut, "step 1\nstep 2\n") || !strings.Contains(out, `"status": "`+final+`"`) {
				t.Errorf("out %q err %q", out, errOut)
			}
			if (final == "live") != (err == nil) {
				t.Errorf("err %v", err)
			}
			if final == "failed" && !strings.Contains(err.Error(), "exit 1") {
				t.Errorf("err %v", err)
			}
		})
	}
}

func TestRollbackWaitAndStoredLog(t *testing.T) {
	// A finished deployment's stream carries only its status; the stored log is printed.
	out, errOut, err := runWith(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/orgs/org_a/deployments/dep_0/rollback":
			io.WriteString(w, `{"id":"dep_1"}`)
		case "GET /api/v1/orgs/org_a/deployments/dep_1/stream":
			sseEvents(w, "status", `{"status":"live"}`)
		case "GET /api/v1/orgs/org_a/deployments/dep_1/build-log":
			io.WriteString(w, "stored \x1b]0;x\x07log\n")
		case "GET /api/v1/orgs/org_a/deployments/dep_1":
			io.WriteString(w, `{"id":"dep_1","status":"live"}`)
		default:
			http.NotFound(w, r)
		}
	}, "", "deployment", "rollback", "--org", "org_a", "--deployment", "dep_0", "--wait")
	if err != nil || !strings.Contains(errOut, "stored ?]0;x?log\n") || !strings.Contains(out, `"status": "live"`) {
		t.Errorf("%v out %q err %q", err, out, errOut)
	}
}

func TestDeployWaitReconnects(t *testing.T) {
	opened := 0
	out, errOut, err := runWith(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/orgs/org_a/services/svc_a/deployments":
			io.WriteString(w, `{"id":"dep_1"}`)
		case "GET /api/v1/orgs/org_a/deployments/dep_1/stream":
			opened++
			if opened == 1 {
				// The first connection breaks mid-stream: a log chunk and then a cut.
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Content-Length", "200")
				fmt.Fprint(w, "event: build_log\ndata: {\"chunk\":\"step 1\\n\"}\n\n")
				return
			}
			// The replay repeats the log from the start; only the rest is printed.
			sseEvents(w, "build_log", `{"chunk":"step 1\nstep 2\n"}`, "status", `{"status":"live"}`)
		case "GET /api/v1/orgs/org_a/deployments/dep_1":
			io.WriteString(w, `{"id":"dep_1","status":"live"}`)
		default:
			http.NotFound(w, r)
		}
	}, "", "deploy", "--org", "org_a", "--service", "svc_a", "--env", "env_a", "--wait")
	if err != nil || opened != 2 || !strings.Contains(errOut, "step 1\nstep 2\n") || strings.Count(errOut, "step 1") != 1 || !strings.Contains(out, `"live"`) {
		t.Errorf("%v opened=%d out %q err %q", err, opened, out, errOut)
	}
}

func TestDeployWaitCtrlC(t *testing.T) {
	for _, k := range []string{"BERTH_ORG", "BERTH_PROJECT", "BERTH_SERVICE", "BERTH_ENV"} {
		t.Setenv(k, "")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/orgs/org_a/services/svc_a/deployments":
			io.WriteString(w, `{"id":"dep_1"}`)
		default:
			sseEvents(w, "build_log", `{"chunk":"step 1\n"}`)
			w.(http.Flusher).Flush()
			cancel() // the user presses Ctrl-C
			<-r.Context().Done()
		}
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	var errOut bytes.Buffer
	err := Run(ctx, []string{"deploy", "--org", "org_a", "--service", "svc_a", "--env", "env_a", "--wait", "--panel", server.URL, "--config-dir", s.dir}, io.Discard, &errOut, "test")
	if err != nil || !strings.Contains(errOut.String(), "Stopped following; deployment dep_1 continues") {
		t.Errorf("%v %q", err, errOut.String())
	}
}

// Without --wait a deployment command prints the queued deployment and returns at once.
func TestDeployWithoutWaitIsOneRequest(t *testing.T) {
	calls := 0
	out, _, err := runWith(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		io.WriteString(w, `{"id":"dep_1","status":"queued"}`)
	}, "", "deploy", "--org", "org_a", "--service", "svc_a", "--env", "env_a")
	if err != nil || calls != 1 || !strings.Contains(out, `"queued"`) {
		t.Errorf("%v calls=%d out %q", err, calls, out)
	}
}
