package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/evumi/berth/cli/catalog"
)

// terminalStatus lists the deployment statuses a wait ends on.
var terminalStatus = map[string]bool{"live": true, "failed": true, "rolled_back": true, "superseded": true, "cancelled": true}

// deployAndWait queues a deployment (deploy, rollback) and, with --wait, writes its build log
// to errOut until it reaches a terminal status, prints the final deployment JSON and exits
// non-zero unless it went live. Ctrl-C stops following, not the deployment.
func deployAndWait(ctx context.Context, s store, panel string, h *http.Client, method, path string, body []byte, org string, out, errOut io.Writer) error {
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	b, err := callRaw(callCtx, s, panel, h, method, path, body)
	cancel()
	if err != nil {
		return err
	}
	var dep struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(b, &dep) != nil || catalog.ValidID(dep.ID) != nil {
		return errors.New("API returned a deployment without an ID")
	}
	fmt.Fprintf(errOut, "Deployment %s queued; following its log (Ctrl-C stops following, not the deployment).\n", dep.ID)
	status, msg, err := followDeployment(ctx, s, panel, h, org, dep.ID, errOut, false)
	if ctx.Err() != nil {
		fmt.Fprintf(errOut, "Stopped following; deployment %s continues. Check it with berth deployment get --deployment %s.\n", dep.ID, dep.ID)
		return nil
	}
	if err != nil {
		return err
	}
	callCtx, cancel = context.WithTimeout(ctx, time.Minute)
	defer cancel()
	final, err := callRaw(callCtx, s, panel, h, "GET", "/orgs/"+org+"/deployments/"+dep.ID, nil)
	if err != nil {
		return err
	}
	if err := printJSON(final, out); err != nil {
		return err
	}
	if status == "live" && isTerminalWriter(errOut) {
		var finalDep struct {
			URL string `json:"url"`
		}
		if json.Unmarshal(final, &finalDep) == nil && finalDep.URL != "" {
			fmt.Fprintf(errOut, "Live → %s\n", clickableURL(finalDep.URL))
		}
	}
	if status != "live" {
		if msg != "" {
			return fmt.Errorf("deployment ended %s: %s", status, sanitize(msg))
		}
		return fmt.Errorf("deployment ended %s", status)
	}
	return nil
}

// followDeployment writes the deployment's build log to w until its status is terminal. A
// dropped stream is reopened; each opening replays the log from its start, so only the part
// not written yet is printed.
func followDeployment(ctx context.Context, s store, panel string, h *http.Client, org, dep string, w io.Writer, showStatus bool) (status, msg string, err error) {
	sh := *h
	sh.Timeout = 0
	printed, failures := 0, 0
	tty := isTerminalWriter(w)
	overallStart := time.Now()
	stageStart := overallStart
	for {
		seen, progressed := 0, false
		res, _, err := send(ctx, s, panel, &sh, "GET", "/orgs/"+org+"/deployments/"+dep+"/stream", nil, -1, "", "text/event-stream")
		if err != nil {
			if ctx.Err() != nil {
				return "", "", ctx.Err()
			}
			if !retryableSend(err) {
				return "", "", err
			}
			if failures++; failures > 5 {
				return "", "", errors.New("lost the deployment stream; check it with berth deployment get")
			}
			if err := sleepCtx(ctx, backoff(failures)); err != nil {
				return "", "", err
			}
			continue
		}
		ended, err := readSSE(res.Body, func(event string, data []byte) (stop bool) {
			progressed = true
			switch event {
			case "status":
				var st struct {
					Status string `json:"status"`
					Error  string `json:"error"`
				}
				if json.Unmarshal(data, &st) == nil {
					now := time.Now()
					if status != st.Status && st.Status != "" {
						if tty {
							if status != "" {
								fmt.Fprintf(w, "  ✓ %s (%s)\n", sanitize(status), formatElapsed(now.Sub(stageStart)))
							}
							if terminalStatus[st.Status] {
								fmt.Fprintf(w, "Deployment %s: %s (%s total)\n", dep, sanitize(st.Status), formatElapsed(now.Sub(overallStart)))
							} else {
								fmt.Fprintf(w, "Deployment %s: %s…\n", dep, sanitize(st.Status))
							}
						} else if showStatus {
							fmt.Fprintf(w, "Deployment %s: %s\n", dep, sanitize(st.Status))
						}
						stageStart = now
					}
					status, msg = st.Status, st.Error
					return terminalStatus[st.Status]
				}
			case "build_log":
				var l struct {
					Chunk string `json:"chunk"`
				}
				if json.Unmarshal(data, &l) != nil {
					return false
				}
				end := seen + len(l.Chunk)
				if end > printed {
					io.WriteString(w, sanitize(l.Chunk[max(printed-seen, 0):]))
					printed = end
				}
				seen = end
			}
			return false
		})
		res.Body.Close()
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		if ended && terminalStatus[status] {
			// A finished deployment's stream carries only its status, also when it finished
			// while the stream was down; print the part of the stored log not shown yet.
			if seen == 0 {
				if err := printStoredLog(ctx, s, panel, h, org, dep, w, printed); err != nil {
					return "", "", err
				}
			}
			return status, msg, nil
		}
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			return "", "", err
		}
		if progressed {
			failures = 0
		}
		if failures++; failures > 5 {
			return "", "", errors.New("lost the deployment stream; check it with berth deployment get")
		}
		if err := sleepCtx(ctx, backoff(failures)); err != nil {
			return "", "", err
		}
	}
}

// readSSE feeds each event to fn until the body ends (ended true) or fn asks to stop.
func readSSE(r io.Reader, fn func(event string, data []byte) (stop bool)) (ended bool, err error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	event, data := "", []byte(nil)
	flush := func() bool {
		if event == "" && data == nil {
			return false
		}
		stop := fn(event, data)
		event, data = "", nil
		return stop
	}
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if flush() {
				return true, nil
			}
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")...)
		}
	}
	if flush() {
		return true, nil
	}
	if err := sc.Err(); err != nil {
		return false, io.ErrUnexpectedEOF
	}
	return true, nil
}

// printStoredLog prints the stored build log from offset on (the stream of a finished
// deployment carries no log).
func printStoredLog(ctx context.Context, s store, panel string, h *http.Client, org, dep string, w io.Writer, offset int) error {
	callCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	res, _, err := send(callCtx, s, panel, h, "GET", "/orgs/"+org+"/deployments/"+dep+"/build-log", nil, -1, "", "text/plain")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return errors.New("could not read the deployment log")
	}
	if offset < len(b) {
		_, err = io.WriteString(w, sanitize(string(b[offset:])))
	}
	return err
}

// retryableSend: a 5xx, a 429 or a transport failure is worth another connection; a refusal
// (4xx) is final. The messages are send's own.
func retryableSend(err error) bool {
	m := err.Error()
	return strings.Contains(m, "check the panel connection") || strings.Contains(m, "HTTP 5") || strings.Contains(m, "HTTP 429")
}

func backoff(n int) time.Duration {
	d := time.Duration(1<<min(n-1, 4)) * time.Second
	return min(d, 15*time.Second)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
