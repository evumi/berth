package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Deployments.

func deployFlags(fs *flag.FlagSet, o *opts) {
	withService(fs, o)
	fs.StringVar(&o.env, "env", "", "Environment ID")
	fs.StringVar(&o.ref, "ref", "", "Commit SHA (7 to 40 lowercase hex characters)")
	fs.StringVar(&o.mode, "mode", "rebuild", "Deployment mode (rebuild or redeploy)")
	fs.BoolVar(&o.wait, "wait", false, "Stream the deployment log to stderr and wait for the outcome")
}

func runDeploy(ctx context.Context, c *client, o *opts) error {
	if err := ids("org", o.org, "service", o.service, "env", o.env); err != nil {
		return err
	}
	if o.mode != "rebuild" && o.mode != "redeploy" {
		return errors.New("--mode must be rebuild or redeploy")
	}
	if o.mode == "redeploy" && o.ref != "" {
		return errors.New("--ref cannot be used with --mode redeploy")
	}
	if o.ref != "" && !commitSHA.MatchString(o.ref) {
		return errors.New("--ref must be a commit SHA (7 to 40 lowercase hex characters)")
	}
	body, _ := json.Marshal(map[string]string{"environment_id": o.env, "mode": o.mode, "ref": o.ref})
	return c.startDeployment(ctx, o, "/orgs/"+o.org+"/services/"+o.service+"/deployments", body)
}

func rollbackFlags(fs *flag.FlagSet, o *opts) {
	withDeployment(fs, o)
	fs.BoolVar(&o.wait, "wait", false, "Stream the deployment log to stderr and wait for the outcome")
}

func runRollback(ctx context.Context, c *client, o *opts) error {
	if err := ids("org", o.org, "deployment", o.deployment); err != nil {
		return err
	}
	return c.startDeployment(ctx, o, "/orgs/"+o.org+"/deployments/"+o.deployment+"/rollback", nil)
}

// startDeployment queues a deployment and, with --wait, follows it to its outcome.
func (c *client) startDeployment(ctx context.Context, o *opts, path string, body []byte) error {
	if !o.wait {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		return c.print(ctx, "POST", path, nil, body)
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	b, err := c.call(callCtx, "POST", path, nil, body)
	cancel()
	if err != nil {
		return err
	}
	var dep struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(b, &dep) != nil || validID(dep.ID) != nil {
		return errors.New("API returned a deployment without an ID")
	}
	fmt.Fprintf(c.err, "Deployment %s queued; following its log (Ctrl-C stops following, not the deployment).\n", dep.ID)
	status, msg, err := c.followDeployment(ctx, o.org, dep.ID, c.err)
	if c.stoppedFollowing(ctx, err, dep.ID) {
		return nil
	}
	if err != nil {
		return err
	}
	callCtx, cancel = context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := c.print(callCtx, "GET", "/orgs/"+o.org+"/deployments/"+dep.ID, nil, nil); err != nil {
		return err
	}
	if status != "live" {
		if msg != "" {
			return fmt.Errorf("deployment ended %s: %s", status, cleanText(msg))
		}
		return fmt.Errorf("deployment ended %s", status)
	}
	return nil
}

var terminalStatus = map[string]bool{"live": true, "failed": true, "rolled_back": true, "superseded": true, "cancelled": true}

// followDeployment writes the deployment log to w until the deployment reaches a terminal
// status. A dropped stream is reopened; each opening replays the log from its start, so only
// the part not printed yet is written.
func (c *client) followDeployment(ctx context.Context, org, dep string, w io.Writer) (status, msg string, err error) {
	printed := 0
	failures := 0
	for {
		seen := 0
		progressed := false
		res, err := c.do(ctx, c.sh, "GET", "/orgs/"+org+"/deployments/"+dep+"/stream", nil, nil, "text/event-stream")
		if err != nil {
			if !retryable(err) {
				return "", "", err
			}
			if failures++; failures > 5 {
				return "", "", errors.New("lost the deployment stream; check it with berth deployments get")
			}
			if err := sleep(ctx, backoff(failures)); err != nil {
				return "", "", err
			}
			continue
		}
		err = readSSE(res.Body, func(ev sseEvent) error {
			progressed = true
			switch ev.name {
			case "status":
				var s struct {
					Status string `json:"status"`
					Error  string `json:"error"`
				}
				if json.Unmarshal(ev.data, &s) == nil {
					status, msg = s.Status, s.Error
					if terminalStatus[s.Status] {
						return errStop
					}
				}
			case "build_log":
				var l struct {
					Chunk string `json:"chunk"`
				}
				if json.Unmarshal(ev.data, &l) != nil {
					return nil
				}
				end := seen + len(l.Chunk)
				if end > printed {
					from := max(printed-seen, 0)
					io.WriteString(w, cleanText(l.Chunk[from:]))
					printed = end
				}
				seen = end
			}
			return nil
		})
		res.Body.Close()
		if err == nil && terminalStatus[status] {
			// A finished deployment's stream carries only its status, also when it finished
			// while the stream was down; print the part of the stored log not shown yet.
			if seen == 0 {
				if err := c.printBuildLog(ctx, org, dep, w, printed); err != nil {
					return "", "", err
				}
			}
			return status, msg, nil
		}
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		if progressed {
			failures = 0
		}
		if failures++; failures > 5 {
			return "", "", errors.New("lost the deployment stream; check it with berth deployments get")
		}
		if err := sleep(ctx, backoff(failures)); err != nil {
			return "", "", err
		}
	}
}

func backoff(n int) time.Duration {
	d := time.Duration(1<<min(n-1, 4)) * time.Second
	return min(d, 15*time.Second)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func deploymentsListFlags(fs *flag.FlagSet, o *opts) {
	withService(fs, o)
	fs.StringVar(&o.env, "env", "", "Environment ID (default: all)")
	fs.StringVar(&o.status, "status", "", "Comma-separated statuses")
	fs.IntVar(&o.limit, "limit", 0, "Page size 1-100 (default 20)")
	fs.StringVar(&o.before, "before", "", "Cursor from a previous page's next")
}

func runDeploymentsList(ctx context.Context, c *client, o *opts) error {
	if err := ids("org", o.org, "service", o.service); err != nil {
		return err
	}
	if err := optionalID("env", o.env); err != nil {
		return err
	}
	q := url.Values{"environment": {o.env}, "status": {o.status}, "before": {o.before}}
	if o.limit != 0 {
		if o.limit < 1 || o.limit > 100 {
			return errors.New("--limit must be 1-100")
		}
		q.Set("limit", strconv.Itoa(o.limit))
	}
	return c.print(ctx, "GET", "/orgs/"+o.org+"/services/"+o.service+"/deployments", q, nil)
}

func runDeploymentGet(ctx context.Context, c *client, o *opts) error {
	if err := ids("org", o.org, "deployment", o.deployment); err != nil {
		return err
	}
	return c.print(ctx, "GET", "/orgs/"+o.org+"/deployments/"+o.deployment, nil, nil)
}

func runDeploymentAction(action string) func(context.Context, *client, *opts) error {
	return func(ctx context.Context, c *client, o *opts) error {
		if err := ids("org", o.org, "deployment", o.deployment); err != nil {
			return err
		}
		return c.print(ctx, "POST", "/orgs/"+o.org+"/deployments/"+o.deployment+"/"+action, nil, nil)
	}
}

func deploymentLogFlags(fs *flag.FlagSet, o *opts) {
	withDeployment(fs, o)
	fs.BoolVar(&o.follow, "follow", false, "Keep printing until the deployment finishes")
}

func runDeploymentLog(ctx context.Context, c *client, o *opts) error {
	if err := ids("org", o.org, "deployment", o.deployment); err != nil {
		return err
	}
	if o.follow {
		status, msg, err := c.followDeployment(ctx, o.org, o.deployment, c.out)
		if c.stoppedFollowing(ctx, err, o.deployment) {
			return nil
		}
		if err != nil {
			return err
		}
		if status != "live" {
			if msg != "" {
				return fmt.Errorf("deployment ended %s: %s", status, cleanText(msg))
			}
			return fmt.Errorf("deployment ended %s", status)
		}
		return nil
	}
	return c.printBuildLog(ctx, o.org, o.deployment, c.out, 0)
}

// printBuildLog prints the stored deployment log from byte offset skip on; the offset counts
// the raw log, as streamed build_log chunks do.
func (c *client) printBuildLog(ctx context.Context, org, dep string, w io.Writer, skip int) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	res, err := c.do(ctx, c.h, "GET", "/orgs/"+org+"/deployments/"+dep+"/build-log", nil, nil, "text/plain")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 2<<20))
	if err != nil {
		return errors.New("could not read the deployment log")
	}
	if skip >= len(b) {
		return nil
	}
	_, err = io.WriteString(w, cleanText(string(b[skip:])))
	return err
}

// stoppedFollowing reports whether err is the user's Ctrl-C, which stops following a
// deployment but not the deployment itself.
func (c *client) stoppedFollowing(ctx context.Context, err error, dep string) bool {
	if !errors.Is(err, context.Canceled) || ctx.Err() == nil {
		return false
	}
	fmt.Fprintf(c.err, "\nStopped following; deployment %s continues. Check it with berth deployments get.\n", dep)
	return true
}

// Runtime logs and instances.

func logsFlags(fs *flag.FlagSet, o *opts) {
	withServiceEnv(fs, o)
	fs.IntVar(&o.tail, "tail", 200, "Lines of history per instance (0-10000)")
	fs.BoolVar(&o.follow, "follow", false, "Keep streaming new lines")
	fs.StringVar(&o.instance, "instance", "", "Only this instance ID")
	fs.StringVar(&o.since, "since", "", "Only lines after this RFC 3339 time")
	fs.BoolVar(&o.jsonOut, "json", false, "Print each line as a JSON object")
}

type logLine struct {
	InstanceID string `json:"instance_id"`
	At         string `json:"at"`
	Stderr     bool   `json:"stderr"`
	Line       string `json:"line"`
}

func runLogs(ctx context.Context, c *client, o *opts) error {
	if err := ids("org", o.org, "service", o.service); err != nil {
		return err
	}
	if err := optionalID("env", o.env); err != nil {
		return err
	}
	if err := optionalID("instance", o.instance); err != nil {
		return err
	}
	if o.tail < 0 || o.tail > 10000 {
		return errors.New("--tail must be 0-10000")
	}
	since := o.since
	if since != "" {
		if _, err := time.Parse(time.RFC3339Nano, since); err != nil {
			return errors.New("--since must be an RFC 3339 time")
		}
	}
	follow := "0"
	if o.follow {
		follow = "1"
	}
	tail := o.tail
	// Nodes apply since with whole-second precision, so a reconnect repeats the rest of the
	// last second; lines of that second already printed are skipped. Instances stream
	// independently, so each one keeps its own position.
	cursors := map[string]*logCursor{}
	failures := 0
	for {
		q := url.Values{"environment": {o.env}, "tail": {strconv.Itoa(tail)}, "follow": {follow}, "instance": {o.instance}, "since": {since}}
		res, err := c.do(ctx, c.sh, "GET", "/orgs/"+o.org+"/services/"+o.service+"/logs", q, nil, "text/event-stream")
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if !o.follow || !retryable(err) {
				return err
			}
			if failures++; failures > 10 {
				return errors.New("lost the log stream")
			}
			if sleep(ctx, backoff(failures)) != nil {
				return nil
			}
			continue
		}
		progressed := false
		err = readSSE(res.Body, func(ev sseEvent) error {
			if ev.name != "log" {
				return nil
			}
			progressed = true
			var l logLine
			if json.Unmarshal(ev.data, &l) != nil {
				return nil
			}
			if at, perr := time.Parse(time.RFC3339Nano, l.At); perr == nil {
				cur := cursors[l.InstanceID]
				if cur == nil {
					cur = &logCursor{printed: map[string]bool{}}
					cursors[l.InstanceID] = cur
				}
				if !cur.admit(at, l.At+"\x00"+l.Line) {
					return nil
				}
			}
			return writeLogLine(c.out, l, ev.data, o.jsonOut)
		})
		res.Body.Close()
		if !o.follow || ctx.Err() != nil {
			if ctx.Err() != nil {
				return nil // Ctrl-C ends a followed log normally
			}
			if err == nil || errors.Is(err, io.EOF) {
				return nil
			}
			return errors.New("the log stream was interrupted")
		}
		if progressed {
			failures = 0
		}
		if failures++; failures > 10 {
			return errors.New("lost the log stream")
		}
		// Resume from the instance that is furthest behind; the others skip what they showed.
		var oldest time.Time
		for _, cur := range cursors {
			if oldest.IsZero() || cur.last.Before(oldest) {
				oldest = cur.last
			}
		}
		if !oldest.IsZero() {
			since = oldest.Format(time.RFC3339Nano)
			tail = 10000 // fill the gap since the last line shown
		}
		if err := sleep(ctx, backoff(failures)); err != nil {
			return nil
		}
	}
}

// logCursor is one instance's position in a log stream.
type logCursor struct {
	last    time.Time       // newest line shown
	second  time.Time       // its whole second
	printed map[string]bool // lines of that second already shown
}

// admit reports whether a line is new for this instance and records it.
func (c *logCursor) admit(at time.Time, key string) bool {
	sec := at.Truncate(time.Second)
	switch {
	case sec.Before(c.second):
		return false
	case sec.After(c.second):
		c.second = sec
		clear(c.printed)
	case c.printed[key]:
		return false
	}
	c.printed[key] = true
	if at.After(c.last) {
		c.last = at
	}
	return true
}

func writeLogLine(w io.Writer, l logLine, raw []byte, asJSON bool) error {
	if asJSON {
		var b bytes.Buffer
		if json.Compact(&b, raw) != nil {
			return nil
		}
		b.WriteByte('\n')
		_, err := w.Write(b.Bytes())
		return err
	}
	_, err := io.WriteString(w, cleanText(strings.TrimRight(l.Line, "\r\n"))+"\n")
	return err
}

func runInstances(ctx context.Context, c *client, o *opts) error {
	if err := ids("org", o.org, "service", o.service); err != nil {
		return err
	}
	if err := optionalID("env", o.env); err != nil {
		return err
	}
	return c.print(ctx, "GET", "/orgs/"+o.org+"/services/"+o.service+"/instances", url.Values{"environment": {o.env}}, nil)
}

// Variables. Values only ever travel from a file or stdin to the panel, never through argv.

func runVariablesList(ctx context.Context, c *client, o *opts) error {
	if err := ids("org", o.org, "env", o.env); err != nil {
		return err
	}
	return c.print(ctx, "GET", "/orgs/"+o.org+"/environments/"+o.env+"/variables", nil, nil)
}

func variablesSetFlags(fs *flag.FlagSet, o *opts) {
	withEnv(fs, o)
	fs.StringVar(&o.file, "file", "", "Dotenv file with KEY=VALUE lines (- for stdin)")
	fs.StringVar(&o.service, "service", "", "Only this service ID (default: all services of the environment)")
	fs.BoolVar(&o.buildTime, "build-time", false, "Also expose the variables to builds")
}

type variableItem struct {
	Key       string `json:"key"`
	Value     string `json:"value"`
	ServiceID string `json:"service_id,omitempty"`
	BuildTime bool   `json:"build_time,omitempty"`
}

func runVariablesSet(ctx context.Context, c *client, o *opts) error {
	if err := ids("org", o.org, "env", o.env); err != nil {
		return err
	}
	if err := optionalID("service", o.service); err != nil {
		return err
	}
	if o.file == "" {
		return errors.New("--file is required (use - for stdin); values are never accepted as arguments")
	}
	b, err := readInput(c, o.file, 1<<20)
	if err != nil {
		return err
	}
	vars, err := parseDotenv(b)
	if err != nil {
		return err
	}
	if len(vars) == 0 || len(vars) > 500 {
		return errors.New("the file must hold 1-500 variables")
	}
	items := make([]variableItem, len(vars))
	for i, v := range vars {
		items[i] = variableItem{Key: v[0], Value: v[1], ServiceID: o.service, BuildTime: o.buildTime}
	}
	body, err := json.Marshal(map[string]any{"items": items})
	if err != nil {
		return err
	}
	return c.print(ctx, "PUT", "/orgs/"+o.org+"/environments/"+o.env+"/variables", nil, body)
}

// parseDotenv reads KEY=VALUE lines: blank lines and # comments are skipped, "export " is
// allowed, values may be single-quoted (literal) or double-quoted (\n, \t, \", \\ escapes).
// Errors name the line, never its content.
func parseDotenv(b []byte) ([][2]string, error) {
	var out [][2]string
	seen := map[string]int{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || !validKey(key) {
			return nil, fmt.Errorf("line %d: expected KEY=VALUE with a key of letters, digits and _", n)
		}
		value = strings.TrimSpace(value)
		switch {
		case len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'':
			value = value[1 : len(value)-1]
		case len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"':
			v, err := unescapeDouble(value[1 : len(value)-1])
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", n, err)
			}
			value = v
		case strings.HasPrefix(value, "'") || strings.HasPrefix(value, "\""):
			return nil, fmt.Errorf("line %d: unterminated quote (multi-line values are not supported; use \\n)", n)
		}
		if i, dup := seen[key]; dup {
			out[i][1] = value // the last definition wins, as in a shell
			continue
		}
		seen[key] = len(out)
		out = append(out, [2]string{key, value})
	}
	if err := sc.Err(); err != nil {
		return nil, errors.New("could not read the dotenv file")
	}
	return out, nil
}

func validKey(k string) bool {
	if k == "" || len(k) > 256 || (k[0] >= '0' && k[0] <= '9') {
		return false
	}
	for _, r := range k {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-') {
			return false
		}
	}
	return true
}

func unescapeDouble(s string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		if i++; i == len(s) {
			return "", errors.New("trailing backslash in a quoted value")
		}
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case '"', '\\', '$':
			b.WriteByte(s[i])
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String(), nil
}

func runVariablesDelete(ctx context.Context, c *client, o *opts) error {
	if err := ids("org", o.org, "variable", o.variable); err != nil {
		return err
	}
	if err := c.print(ctx, "DELETE", "/orgs/"+o.org+"/variables/"+o.variable, nil, nil); err != nil {
		return err
	}
	fmt.Fprintln(c.err, "Variable deleted. Redeploy the services that use it.")
	return nil
}

func variablesCopyFlags(fs *flag.FlagSet, o *opts) {
	withEnv(fs, o)
	fs.StringVar(&o.from, "from", "", "Source environment ID (same project)")
	fs.StringVar(&o.keys, "keys", "", "Comma-separated variable keys to copy")
}

func runVariablesCopy(ctx context.Context, c *client, o *opts) error {
	if err := ids("org", o.org, "env", o.env, "from", o.from); err != nil {
		return err
	}
	var keys []string
	for _, k := range strings.Split(o.keys, ",") {
		if k = strings.TrimSpace(k); k != "" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return errors.New("--keys is required")
	}
	body, _ := json.Marshal(map[string]any{"from_environment": o.from, "keys": keys})
	return c.print(ctx, "POST", "/orgs/"+o.org+"/environments/"+o.env+"/variables/copy", nil, body)
}

func variablesRevealFlags(fs *flag.FlagSet, o *opts) {
	withVariable(fs, o)
	fs.StringVar(&o.env, "env", "", "Environment ID")
}

func runVariablesReveal(ctx context.Context, c *client, o *opts) error {
	if err := ids("org", o.org, "env", o.env, "variable", o.variable); err != nil {
		return err
	}
	var v struct {
		Value *string `json:"value"`
	}
	if err := c.callJSON(ctx, "POST", "/orgs/"+o.org+"/environments/"+o.env+"/variables/"+o.variable+"/reveal", nil, nil, &v); err != nil {
		return err
	}
	if v.Value == nil {
		return errors.New("API returned no value")
	}
	// The raw value, so it can be piped; it is printed nowhere else and never stored.
	_, err := fmt.Fprintln(c.out, *v.Value)
	return err
}

// Domains.

func runDomainsList(ctx context.Context, c *client, o *opts) error {
	if err := ids("org", o.org, "service", o.service); err != nil {
		return err
	}
	if err := optionalID("env", o.env); err != nil {
		return err
	}
	return c.print(ctx, "GET", "/orgs/"+o.org+"/services/"+o.service+"/domains", url.Values{"environment": {o.env}}, nil)
}

func domainsAddFlags(fs *flag.FlagSet, o *opts) {
	withService(fs, o)
	fs.StringVar(&o.env, "env", "", "Environment ID")
	fs.StringVar(&o.hostname, "hostname", "", "Hostname, e.g. www.example.com")
}

func runDomainsAdd(ctx context.Context, c *client, o *opts) error {
	if err := ids("org", o.org, "service", o.service, "env", o.env); err != nil {
		return err
	}
	if o.hostname == "" {
		return errors.New("--hostname is required")
	}
	body, _ := json.Marshal(map[string]string{"environment_id": o.env, "hostname": o.hostname})
	return c.print(ctx, "POST", "/orgs/"+o.org+"/services/"+o.service+"/domains", nil, body)
}

func domainsRemoveFlags(fs *flag.FlagSet, o *opts) {
	orgFlag(fs, o)
	fs.StringVar(&o.domain, "domain", "", "Domain ID")
}

func runDomainsRemove(ctx context.Context, c *client, o *opts) error {
	if err := ids("org", o.org, "domain", o.domain); err != nil {
		return err
	}
	if err := c.print(ctx, "DELETE", "/orgs/"+o.org+"/domains/"+o.domain, nil, nil); err != nil {
		return err
	}
	fmt.Fprintln(c.err, "Domain removed.")
	return nil
}
