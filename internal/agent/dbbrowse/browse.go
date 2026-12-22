// Package dbbrowse executes bounded, fixed read-only operations in managed database containers.
package dbbrowse

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/valkey"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const maxOutput = 512 << 10
const limit = 50

// redisElementCost is charged per reply element: a stream of one-character fields costs about
// 200 bytes per field once decoded and re-encoded, far more than its payload.
const redisElementCost = 128

const browseTooLargeMsg = "result exceeds 512 KiB; select a smaller table or key"

type Result struct {
	Columns []string   `json:"columns"`
	Rows    [][]string `json:"rows"`
	More    bool       `json:"more"`
	Cursor  string     `json:"cursor,omitempty"`
	Objects bool       `json:"objects"`
}
type Runner struct {
	Docker *client.Client
	// api replaces Docker for command execution in tests.
	api    docker.ExecClient
	active sync.Map
}

func (r *Runner) execAPI() docker.ExecClient {
	if r.api != nil {
		return r.api
	}
	return r.Docker
}

func (r *Runner) Browse(ctx context.Context, q *agentpb.DatabaseBrowse) (*agentpb.DatabaseBrowseResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// A slow browser must not start several clients alongside the database process.
	if _, busy := r.active.LoadOrStore(q.GetContainerId(), true); busy {
		return nil, errors.New("database browsing already in progress")
	}
	defer r.active.Delete(q.GetContainerId())
	if q.GetOffset() < 0 || q.GetOffset() > 10000 || len(q.GetCollection()) > 200 || len(q.GetSchema()) > 100 || strings.ContainsAny(q.GetCollection()+q.GetSchema(), "\x00\r\n") {
		return nil, errors.New("invalid browsing parameters")
	}
	c, env, err := Scoped(ctx, r.Docker, q.GetContainerId(), Scope{Instance: q.GetInstanceId(), Org: q.GetOrgId(), Service: q.GetServiceId(), Env: q.GetEnvironmentId()})
	if err != nil {
		return nil, err
	}
	var out *Result
	switch q.GetKind() {
	case "redis":
		out, err = r.redis(ctx, q, c, env)
	case "libsql":
		out, err = r.libsql(ctx, q, c)
	default:
		argv, extra, e := plan(q, env)
		if e != nil {
			return nil, e
		}
		raw, e := r.exec(ctx, q.GetContainerId(), argv, extra)
		if e != nil {
			return nil, e
		}
		switch q.GetKind() {
		case "postgres":
			out, err = csvResult(raw, ',')
		case "mysql":
			out, err = tsvResult(raw)
		case "mongodb":
			out, err = mongoResult(raw, q.GetCollection() == "")
		}
	}
	if ctx.Err() != nil {
		return nil, errors.New("database browsing timed out after 10 seconds")
	}
	if errors.Is(err, valkey.ErrTooLarge) {
		return nil, errors.New(browseTooLargeMsg)
	}
	if err != nil {
		return nil, errors.New("database browsing failed; check engine availability and permissions")
	}
	if out == nil {
		return nil, errors.New("database browsing unavailable")
	}
	out.Objects = q.GetCollection() == ""
	if q.GetKind() != "redis" && len(out.Rows) > limit {
		out.More = true
		out.Rows = out.Rows[:limit]
	}
	raw, err := json.Marshal(out)
	if err != nil || len(raw) > maxOutput {
		return nil, errors.New(browseTooLargeMsg)
	}
	return &agentpb.DatabaseBrowseResult{Json: raw}, nil
}

// Scope is the instance a panel command names; the container must carry all of it as labels.
type Scope struct{ Instance, Org, Service, Env string }

// Scoped inspects the running container id, checks it belongs to scope and returns it with
// its environment.
func Scoped(ctx context.Context, docker *client.Client, id string, scope Scope) (container.InspectResponse, map[string]string, error) {
	ins, err := docker.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return container.InspectResponse{}, nil, errors.New("database container unavailable")
	}
	c := ins.Container
	if c.Config == nil || c.State == nil || !c.State.Running {
		return c, nil, errors.New("database is not running")
	}
	for key, want := range map[string]string{"berth.instance": scope.Instance, "berth.org": scope.Org, "berth.service": scope.Service, "berth.env": scope.Env} {
		if want == "" || c.Config.Labels[key] != want {
			return c, nil, errors.New("database container scope mismatch")
		}
	}
	env := map[string]string{}
	for _, v := range c.Config.Env {
		if k, x, ok := strings.Cut(v, "="); ok {
			env[k] = x
		}
	}
	return c, env, nil
}

func quoted(s, quote string) string { return quote + strings.ReplaceAll(s, quote, quote+quote) + quote }
func plan(q *agentpb.DatabaseBrowse, env map[string]string) ([]string, []string, error) {
	off := strconv.Itoa(int(q.GetOffset()))
	table := q.GetCollection()
	schema := q.GetSchema()
	switch q.GetKind() {
	case "postgres":
		sql := `SELECT table_schema AS schema, table_name AS name FROM information_schema.tables WHERE table_type='BASE TABLE' AND table_schema NOT IN ('pg_catalog','information_schema') ORDER BY 1,2 LIMIT 51 OFFSET ` + off
		if table != "" {
			if schema == "" {
				schema = "public"
			}
			sql = "SELECT * FROM " + quoted(schema, `"`) + "." + quoted(table, `"`) + " LIMIT 51 OFFSET " + off
		}
		return []string{"psql", "-X", "--no-password", "--csv", "--set=ON_ERROR_STOP=1", "--command", sql}, []string{"PGUSER=" + env["POSTGRES_USER"], "PGDATABASE=" + env["POSTGRES_DB"], "PGPASSWORD=" + env["POSTGRES_PASSWORD"], "PGOPTIONS=-c default_transaction_read_only=on -c statement_timeout=5000 -c lock_timeout=1000"}, nil
	case "mysql":
		sql := `SELECT TABLE_NAME AS name FROM information_schema.tables WHERE TABLE_SCHEMA=DATABASE() AND TABLE_TYPE='BASE TABLE' ORDER BY TABLE_NAME LIMIT 51 OFFSET ` + off
		if table != "" {
			sql = "SELECT /*+ MAX_EXECUTION_TIME(5000) */ * FROM " + quoted(table, "`") + " LIMIT 51 OFFSET " + off
		}
		sql = "SET SESSION max_execution_time=5000; SET SESSION lock_wait_timeout=2; START TRANSACTION READ ONLY; " + sql + "; ROLLBACK;"
		return []string{"mysql", "--connect-timeout=3", "--batch", "--column-names", "--default-character-set=utf8mb4", "--user=" + env["MYSQL_USER"], "--database=" + env["MYSQL_DATABASE"], "--execute", sql}, []string{"MYSQL_PWD=" + env["MYSQL_PASSWORD"]}, nil
	case "mongodb":
		encoded, _ := json.Marshal(table)
		script := `const c=new Mongo("mongodb://127.0.0.1:27017/?serverSelectionTimeoutMS=3000&connectTimeoutMS=3000&socketTimeoutMS=6000");const a=c.getDB("admin");a.auth(process.env.MONGO_INITDB_ROOT_USERNAME,process.env.MONGO_INITDB_ROOT_PASSWORD);const d=c.getDB("app");let n=0;print("[");function emit(x){const s=EJSON.stringify(x);if(n)print(",");print(s);n++;}`
		if table == "" {
			script += `let res=d.runCommand({listCollections:1,filter:{type:"collection"},nameOnly:true,cursor:{batchSize:1},maxTimeMS:5000});let skipped=0;while(res.ok&&res.cursor){for(const x of res.cursor.firstBatch||res.cursor.nextBatch||[]){if(skipped++>=` + off + `&&n<51)emit({name:x.name});}if(n>=51||res.cursor.id.isZero())break;res=d.runCommand({getMore:res.cursor.id,collection:"$cmd.listCollections",batchSize:1,maxTimeMS:5000});}if(!res.ok)throw new Error("list collections failed");if(res.cursor&&!res.cursor.id.isZero())d.runCommand({killCursors:"$cmd.listCollections",cursors:[res.cursor.id]});`
		} else {
			// Size the document on the server before transferring it. A legal 16 MiB
			// document must not be materialized 51 times inside the database's mongosh.
			script += `const cur=d.getCollection(` + string(encoded) + `).aggregate([{$skip:` + off + `},{$limit:51},{$replaceWith:{$cond:[{$lte:[{$bsonSize:"$$ROOT"},4096]},"$$ROOT",{preview:"Document exceeds 4 KiB; use a database client to read it"}]}}],{batchSize:1,maxTimeMS:5000,allowDiskUse:false});try{while(cur.hasNext())emit(cur.next());}finally{cur.close();}`
		}
		script += `print("]");`
		return []string{"mongosh", "--quiet", "--nodb", "--eval", script}, nil, nil
	}
	return nil, nil, errors.New("unsupported database engine")
}

type limitedBuffer struct{ bytes.Buffer }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > maxOutput {
		return 0, errors.New("result too large")
	}
	return b.Buffer.Write(p)
}
func (r *Runner) exec(ctx context.Context, id string, argv, env []string) ([]byte, error) {
	// Docker disconnect does not terminate exec processes. The in-container watchdog
	// bounds the client even if the agent disconnects; missing timeout fails closed.
	argv = append([]string{"timeout", "-s", "KILL", "8"}, argv...)
	ex, err := r.execAPI().ExecCreate(ctx, id, client.ExecCreateOptions{Cmd: argv, Env: env, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return nil, errors.New("database client unavailable")
	}
	att, err := r.execAPI().ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return nil, errors.New("database client unavailable")
	}
	defer att.Close()
	stop := context.AfterFunc(ctx, func() { att.Close() })
	defer stop()
	var out, stderr limitedBuffer
	if _, err = stdcopy.StdCopy(&out, &stderr, att.Reader); err != nil {
		return nil, errors.New("database output interrupted or too large")
	}
	// The engine records the exit code a moment after it closes the output.
	if code, err := docker.ExecExit(ctx, r.execAPI(), ex.ID); err != nil || code != 0 {
		return nil, errors.New("database query failed")
	}
	return out.Bytes(), nil
}
func csvResult(raw []byte, delimiter rune) (*Result, error) {
	probe := csv.NewReader(bytes.NewReader(raw))
	probe.Comma = delimiter
	if first, err := probe.Read(); err == nil && len(first) == 1 {
		raw = quoteBlankLines(raw)
	}
	r := csv.NewReader(bytes.NewReader(raw))
	r.Comma = delimiter
	rows, err := r.ReadAll()
	if err != nil {
		return nil, err
	}
	out := &Result{Columns: []string{}, Rows: [][]string{}}
	if len(rows) > 0 {
		out.Columns = rows[0]
		out.Rows = rows[1:]
	}
	return out, nil
}

// quoteBlankLines turns each empty record of a one-column CSV into "". The reader skips
// blank lines, which would drop every NULL and empty value; with several columns an
// empty record cannot occur, so only this case needs it.
func quoteBlankLines(raw []byte) []byte {
	out := make([]byte, 0, len(raw))
	inQuote, lineStart := false, true
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if !inQuote && lineStart && (c == '\n' || (c == '\r' && i+1 < len(raw) && raw[i+1] == '\n')) {
			out = append(out, '"', '"')
		}
		if c == '"' {
			inQuote = !inQuote
		}
		lineStart = !inQuote && c == '\n'
		out = append(out, c)
	}
	return out
}
func tsvResult(raw []byte) (*Result, error) {
	out := &Result{Columns: []string{}, Rows: [][]string{}}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(raw) == 0 {
		return out, nil
	}
	out.Columns = strings.Split(lines[0], "\t")
	for _, line := range lines[1:] {
		out.Rows = append(out.Rows, strings.Split(line, "\t"))
	}
	return out, nil
}
func mongoResult(raw []byte, objects bool) (*Result, error) {
	var docs []json.RawMessage
	if err := json.Unmarshal(raw, &docs); err != nil {
		return nil, err
	}
	out := &Result{Columns: []string{"document"}, Rows: [][]string{}}
	if objects {
		out.Columns = []string{"name"}
	}
	for _, doc := range docs {
		value := string(doc)
		if objects {
			var x struct {
				Name string `json:"name"`
			}
			if err := json.Unmarshal(doc, &x); err != nil {
				return nil, err
			}
			value = x.Name
		}
		out.Rows = append(out.Rows, []string{value})
	}
	return out, nil
}

// The only destinations are bindings inspected from the scoped container. Never follow redirects.
func backend(c container.InspectResponse, port string) (string, error) {
	if c.NetworkSettings != nil {
		for p, bs := range c.NetworkSettings.Ports {
			if p.String() != port {
				continue
			}
			for _, b := range bs {
				if b.HostIP.IsValid() && !b.HostIP.IsUnspecified() {
					return net.JoinHostPort(b.HostIP.String(), b.HostPort), nil
				}
			}
		}
	}
	return "", errors.New("database backend unavailable")
}
func (r *Runner) redis(ctx context.Context, q *agentpb.DatabaseBrowse, c container.InspectResponse, env map[string]string) (*Result, error) {
	addr, err := backend(c, "6379/tcp")
	if err != nil {
		return nil, err
	}
	cmd := []string{"SCAN", q.GetCursor(), "COUNT", "50"}
	if cmd[1] == "" {
		cmd[1] = "0"
	}
	if _, err = strconv.ParseUint(cmd[1], 10, 64); err != nil {
		return nil, err
	}
	out := &Result{Columns: []string{"name"}, Rows: [][]string{}}
	run := func(args []string) (*agentpb.ValkeyReply, error) {
		c := &agentpb.ValkeyCommand{}
		for _, s := range args {
			c.Args = append(c.Args, []byte(s))
		}
		res, e := valkey.RunCounted(ctx, addr, "", env["REDIS_PASSWORD"], []*agentpb.ValkeyCommand{c}, redisElementCost)
		if e != nil {
			return nil, e
		}
		if len(res.GetReplies()) != 1 || res.Replies[0].GetError() != "" {
			return nil, errors.New("Redis read failed")
		}
		return res.Replies[0], nil
	}
	if q.GetCollection() == "" {
		rep, e := run(cmd)
		if e != nil {
			return nil, e
		}
		arr := rep.GetArray()
		if len(arr) != 2 {
			return nil, errors.New("invalid SCAN response")
		}
		out.Cursor = string(arr[0].GetStr())
		if out.Cursor == "" {
			out.Cursor = string(arr[0].GetStr())
		}
		out.More = out.Cursor != "0"
		for _, key := range arr[1].GetArray() {
			out.Rows = append(out.Rows, []string{string(key.GetStr())})
		}
		return out, nil
	}
	key := q.GetCollection()
	typ, err := run([]string{"TYPE", key})
	if err != nil {
		return nil, err
	}
	kind := string(typ.GetStr())
	out.Columns = []string{"type", "value"}
	switch kind {
	case "string":
		cmd = []string{"GETRANGE", key, "0", "4095"}
	case "list":
		cmd = []string{"LRANGE", key, "0", "49"}
	case "set":
		cmd = []string{"SSCAN", key, "0", "COUNT", "50"}
	case "hash":
		cmd = []string{"HSCAN", key, "0", "COUNT", "50"}
	case "zset":
		cmd = []string{"ZRANGE", key, "0", "49", "WITHSCORES"}
	case "stream":
		cmd = []string{"XRANGE", key, "-", "+", "COUNT", "20"}
	default:
		out.Rows = append(out.Rows, []string{kind, ""})
		return out, nil
	}
	rep, err := run(cmd)
	if err != nil {
		return nil, err
	}
	b, _ := json.Marshal(redisValue(rep))
	out.Rows = append(out.Rows, []string{kind, string(b)})
	return out, nil
}
func redisValue(r *agentpb.ValkeyReply) any {
	if r.GetArray() != nil {
		out := []any{}
		for _, x := range r.GetArray() {
			out = append(out, redisValue(x))
		}
		return out
	}
	if r.GetStr() != nil {
		return string(r.GetStr())
	}
	if r.GetIsNil() {
		return nil
	}
	return r.GetInt()
}
func (r *Runner) libsql(ctx context.Context, q *agentpb.DatabaseBrowse, c container.InspectResponse) (*Result, error) {
	addr, err := backend(c, "8080/tcp")
	if err != nil {
		return nil, err
	}
	sql := `SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name LIMIT 51 OFFSET ` + strconv.Itoa(int(q.GetOffset()))
	if q.GetCollection() != "" {
		sql = "SELECT * FROM " + quoted(q.GetCollection(), `"`) + " LIMIT 51 OFFSET " + strconv.Itoa(int(q.GetOffset()))
	}
	body, _ := json.Marshal(map[string]any{"requests": []any{map[string]any{"type": "execute", "stmt": map[string]any{"sql": sql, "want_rows": true}}, map[string]any{"type": "close"}}})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/v2/pipeline", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+q.GetToken())
	hc := &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer hc.CloseIdleConnections()
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, errors.New("libSQL query rejected")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxOutput+1))
	if err != nil || len(raw) > maxOutput {
		return nil, errors.New("result too large")
	}
	var data struct {
		Results []struct {
			Type     string `json:"type"`
			Response struct {
				Result struct {
					Cols []struct {
						Name string `json:"name"`
					} `json:"cols"`
					Rows [][]struct {
						Type   string `json:"type"`
						Value  any    `json:"value"`
						Base64 string `json:"base64"`
					} `json:"rows"`
				} `json:"result"`
			} `json:"response"`
		} `json:"results"`
	}
	if err = json.Unmarshal(raw, &data); err != nil || len(data.Results) == 0 || data.Results[0].Type != "ok" {
		return nil, errors.New("libSQL query failed")
	}
	out := &Result{Columns: []string{}, Rows: [][]string{}}
	for _, col := range data.Results[0].Response.Result.Cols {
		out.Columns = append(out.Columns, col.Name)
	}
	for _, row := range data.Results[0].Response.Result.Rows {
		vals := []string{}
		for _, v := range row {
			x := fmt.Sprint(v.Value)
			if v.Type == "blob" {
				x = v.Base64
			}
			if v.Type == "null" {
				x = "NULL"
			}
			vals = append(vals, x)
		}
		out.Rows = append(out.Rows, vals)
	}
	return out, nil
}
