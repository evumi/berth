package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/evumi/berth/cli/catalog"
)

// terminalStatus lists the deployment statuses following ends on.
var terminalStatus = map[string]bool{"live": true, "failed": true, "rolled_back": true, "superseded": true, "cancelled": true}

// deployCommands are the commands berth_deploy runs: a deploy, or a rollback with rollback_of.
// Its annotations must cover both (TestToolHintsCoverReachableCommands).
var deployCommands = []string{"deployment create", "deployment rollback"}

func (s *server) deployTool(ctx context.Context, req *mcp.CallToolRequest, m map[string]any) (*result, error) {
	rollback, err1 := str(m, "rollback_of")
	wait, err2 := boolean(m, "wait", true)
	timeout, err3 := integer(m, "timeout_seconds", int(s.deployDefault.Seconds()))
	lines, err4 := integer(m, "log_lines", 80)
	if err := errors.Join(err1, err2, err3, err4); err != nil {
		return nil, err
	}
	for _, k := range []string{"rollback_of", "wait", "timeout_seconds", "log_lines"} {
		delete(m, k)
	}
	name := "deployment create"
	if rollback != "" {
		name = deployCommands[1]
		if err := only(m, "org"); err != nil {
			return nil, errors.New("with rollback_of, only org is taken")
		}
		m["deployment"] = rollback
	}
	cmd, _ := catalog.Lookup(name)
	if err := s.usable(cmd, toolWrite); err != nil {
		return nil, err
	}
	args, err := s.commandArgs(ctx, cmd, m)
	if err != nil {
		return nil, err
	}
	r, err := cmd.Build(args)
	if err != nil {
		return nil, fmt.Errorf("%s: %v. %s", cmd.Name, err, summary(cmd))
	}
	line := cliLine(cmd, args)
	if wait {
		line += " --wait"
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	res, err := s.opts.Doer.Do(callCtx, r)
	cancel()
	if err != nil {
		return nil, s.apiError(ctx, err)
	}
	var dep map[string]any
	if decode(res.Body, &dep) != nil {
		return nil, errors.New("the panel did not return JSON")
	}
	id, _ := dep["id"].(string)
	if catalog.ValidID(id) != nil {
		return nil, errors.New("the panel returned a deployment without an ID")
	}
	org, _ := args["org"].(string)
	out := &result{Status: res.Status, Command: cmd.Name, CLI: line}
	if !wait {
		out.Data = map[string]any{"deployment": dep}
		out.Hint = "queued; check it with berth_read deployment get"
		return out, nil
	}
	timeout = min(max(timeout, 10), int(s.deployMax.Seconds()))
	followCtx, stop := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer stop()
	f := &follower{s: s, req: req, org: org, id: id}
	status, msg, err := f.run(followCtx)
	data := map[string]any{"log_tail": sanitize(lastLines(f.log.String(), max(lines, 0)))}
	if err != nil && followCtx.Err() != nil {
		// Cancelled or out of time: only the following stops, as with the CLI's Ctrl-C.
		why := fmt.Sprintf("stopped following after %ds", timeout)
		if ctx.Err() != nil {
			why = "stopped following because the call was cancelled"
		}
		out.Note = why + "; deployment " + id + " continues. Check it with berth_read deployment get."
		status = ""
		ctx = context.WithoutCancel(ctx)
	} else if err != nil {
		return nil, s.apiError(ctx, err)
	}
	getCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	get, _ := catalog.Lookup("deployment get")
	greq, _ := get.Build(catalog.Args{"org": org, "deployment": id})
	if res, err := s.opts.Doer.Do(getCtx, greq); err == nil {
		var final any
		if decode(res.Body, &final) == nil {
			data["deployment"] = final
		}
	}
	if data["deployment"] == nil {
		data["deployment"] = dep
	}
	if status != "" {
		data["outcome"] = status
		if msg != "" {
			data["error"] = sanitize(msg)
		}
		out.isError = status != "live"
	}
	out.Data, out.Truncated = truncateJSON(data, s.opts.MaxResultBytes)
	return out, nil
}

// follower reads a deployment's stream until its status is terminal. A dropped stream is
// reopened; each opening replays the log from its start, so only the unseen part is kept.
type follower struct {
	s       *server
	req     *mcp.CallToolRequest
	org, id string
	log     strings.Builder
	printed int
	notes   int
	lastLog time.Time
}

func (f *follower) run(ctx context.Context) (status, msg string, err error) {
	watch, _ := catalog.Lookup("deployment watch")
	wreq, err := watch.Build(catalog.Args{"org": f.org, "deployment": f.id})
	if err != nil {
		return "", "", err
	}
	failures := 0
	for {
		seen, progressed, done := 0, false, false
		r, err := f.s.opts.Doer.Stream(ctx, wreq)
		if err != nil {
			if ctx.Err() != nil {
				return "", "", ctx.Err()
			}
			if !retryable(err) {
				return "", "", err
			}
			if failures++; failures > 5 {
				return "", "", errors.New("lost the deployment stream; check it with berth_read deployment get")
			}
			if err := sleepCtx(ctx, backoff(failures)); err != nil {
				return "", "", err
			}
			continue
		}
		for !done {
			event, data, err := r.Next()
			if err != nil {
				break
			}
			progressed = true
			switch event {
			case "status":
				var st struct {
					Status string `json:"status"`
					Error  string `json:"error"`
				}
				if json.Unmarshal(data, &st) == nil && st.Status != "" {
					status, msg = st.Status, st.Error
					f.progress(ctx, "status: "+st.Status)
					done = terminalStatus[st.Status]
				}
			case "build_log":
				var l struct {
					Chunk string `json:"chunk"`
				}
				if json.Unmarshal(data, &l) != nil {
					continue
				}
				end := seen + len(l.Chunk)
				if end > f.printed {
					f.write(l.Chunk[max(f.printed-seen, 0):])
					f.printed = end
					if time.Since(f.lastLog) > 5*time.Second {
						f.lastLog = time.Now()
						f.progress(ctx, strings.TrimSpace(lastLines(f.log.String(), 1)))
					}
				}
				seen = end
			}
		}
		r.Close()
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		if done {
			// A finished deployment's stream carries only its status, also when it finished
			// while the stream was down; read the part of the stored log not seen yet.
			if seen == 0 {
				f.storedLog(ctx)
			}
			return status, msg, nil
		}
		if progressed {
			failures = 0
		}
		if failures++; failures > 5 {
			return "", "", errors.New("lost the deployment stream; check it with berth_read deployment get")
		}
		if err := sleepCtx(ctx, backoff(failures)); err != nil {
			return "", "", err
		}
	}
}

// write keeps at most the last 256 KiB of the log; only its tail is returned.
func (f *follower) write(chunk string) {
	f.log.WriteString(chunk)
	if f.log.Len() > 512<<10 {
		keep := f.log.String()[f.log.Len()-256<<10:]
		f.log.Reset()
		f.log.WriteString(keep)
	}
}

func (f *follower) storedLog(ctx context.Context) {
	c, _ := catalog.Lookup("deployment log")
	r, err := c.Build(catalog.Args{"org": f.org, "deployment": f.id})
	if err != nil {
		return
	}
	res, err := f.s.opts.Doer.Do(ctx, r)
	if err == nil && f.printed < len(res.Body) {
		f.write(string(res.Body[f.printed:]))
	}
}

// progress sends an MCP progress notification when the client asked for them.
func (f *follower) progress(ctx context.Context, msg string) {
	if f.req == nil || f.req.Session == nil || f.req.Params == nil {
		return
	}
	token := f.req.Params.GetProgressToken()
	if token == nil {
		return
	}
	f.notes++
	_ = f.req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: token, Progress: float64(f.notes), Message: sanitize(cutString(msg, 200))})
}

// retryable: a 5xx, a 429 or a transport failure is worth another connection; a refusal is final.
func retryable(err error) bool {
	if ae, ok := errors.AsType[*APIError](err); ok {
		return ae.Status >= 500 || ae.Status == 429
	}
	return true
}

func backoff(n int) time.Duration {
	return min(time.Duration(1<<min(n-1, 4))*time.Second, 15*time.Second)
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

const (
	logsDefault = 200
	logsMax     = 2000
	logsWait    = 30 * time.Second
)

// logsTool reads recent log lines and returns once the panel ends the tail, enough lines
// arrived or 30 seconds passed; it never follows.
func (s *server) logsTool(ctx context.Context, _ *mcp.CallToolRequest, m map[string]any) (*result, error) {
	tail, err := integer(m, "tail", logsDefault)
	if err != nil {
		return nil, err
	}
	tail = min(max(tail, 1), logsMax)
	delete(m, "tail")
	if _, ok := m["deployment"]; ok {
		if err := only(m, "org", "deployment"); err != nil {
			return nil, errors.New("with deployment, only org is taken")
		}
		cmd, _ := catalog.Lookup("deployment log")
		if err := s.usable(cmd, toolRead); err != nil {
			return nil, err
		}
		args, err := s.commandArgs(ctx, cmd, m)
		if err != nil {
			return nil, err
		}
		r, err := cmd.Build(args)
		if err != nil {
			return nil, fmt.Errorf("%s: %v. %s", cmd.Name, err, summary(cmd))
		}
		out, err := s.send(ctx, &cmd, r, cliLine(cmd, args), s.opts.MaxResultBytes)
		if err != nil {
			return nil, err
		}
		if !out.Truncated {
			out.text = lastLines(out.text, tail)
		}
		return out, nil
	}
	if _, ok := m["follow"]; ok {
		return nil, errors.New("berth_logs never follows; call it again with since for newer lines")
	}
	cmd, _ := catalog.Lookup("logs")
	if err := s.usable(cmd, toolLogs); err != nil {
		return nil, err
	}
	m["tail"] = strconv.Itoa(tail)
	args, err := s.commandArgs(ctx, cmd, m)
	if err != nil {
		return nil, err
	}
	r, err := cmd.Build(args)
	if err != nil {
		return nil, fmt.Errorf("%s: %v. %s", cmd.Name, err, summary(cmd))
	}
	ctx, cancel := context.WithTimeout(ctx, logsWait)
	defer cancel()
	stream, err := s.opts.Doer.Stream(ctx, r)
	if err != nil {
		return nil, s.apiError(ctx, err)
	}
	defer stream.Close()
	var b strings.Builder
	n, complete := 0, false
	for n < tail {
		event, data, err := stream.Next()
		if errors.Is(err, io.EOF) {
			complete = true
			break
		}
		if err != nil {
			break
		}
		if line, ok := logLine(event, data); ok {
			b.WriteString(line)
			n++
		}
	}
	out := &result{Status: 200, Command: cmd.Name, CLI: cliLine(cmd, args) + " --plain"}
	out.text, out.Truncated = tailText(b.String(), s.opts.MaxResultBytes)
	if out.text == "" {
		out.text = "(no log lines)"
	}
	if !complete && n < tail {
		out.Note = "the panel sent no more lines within 30 seconds"
	}
	return out, nil
}

// logLine renders a log event as "<time> <instance><mark> <line>" (mark ! for stderr).
func logLine(event string, data []byte) (string, bool) {
	var v struct {
		InstanceID string    `json:"instance_id"`
		At         time.Time `json:"at"`
		Stderr     bool      `json:"stderr"`
		Line       *string   `json:"line"`
		Message    string    `json:"message"`
	}
	if json.Unmarshal(data, &v) != nil {
		return "", false
	}
	if v.Line == nil {
		if event == "error" && v.Message != "" {
			return "--- " + sanitize(v.Message) + "\n", true
		}
		return "", false
	}
	mark := " "
	if v.Stderr {
		mark = "!"
	}
	inst := v.InstanceID
	if len(inst) > 12 {
		inst = inst[:12]
	}
	return fmt.Sprintf("%s %s%s %s\n", v.At.Format(time.RFC3339), inst, mark, sanitize(strings.TrimRight(*v.Line, "\n"))), true
}
