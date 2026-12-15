package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const runtimeLogCols = `id, service_id, environment_id, deployment_id, instance_id, node_id, at, stderr, line, system`

func scanRuntimeLog(sc interface{ Scan(...any) error }, org string) (core.RuntimeLogLine, error) {
	var l core.RuntimeLogLine
	var at int64
	var stderr, system int
	if err := sc.Scan(&l.ID, &l.ServiceID, &l.EnvironmentID, &l.DeploymentID, &l.InstanceID, &l.NodeID, &at, &stderr, &l.Line, &system); err != nil {
		return l, err
	}
	l.OrgID, l.At, l.Stderr, l.System = org, fromTS(at), stderr != 0, system != 0
	return l, nil
}

func (s *orgStore) AppendRuntimeLogs(ctx context.Context, lines []core.RuntimeLogLine, received time.Time) error {
	if len(lines) == 0 {
		return nil
	}
	return s.tx(ctx, func(x *orgStore) error {
		cursors := map[string]time.Time{}
		for _, l := range lines {
			if !l.System && l.InstanceID != "" && l.At.After(cursors[l.InstanceID]) {
				cursors[l.InstanceID] = l.At
			}
		}
		if err := x.appendRuntimeLogs(ctx, lines, received); err != nil {
			return err
		}
		return x.putRuntimeLogCursors(ctx, cursors, received)
	})
}

// appendRuntimeLogs inserts lines inside the caller's transaction and adds their bytes to the
// running usage totals. Only (service, environment) pairs of this org and the same project
// are written.
func (s *orgStore) appendRuntimeLogs(ctx context.Context, lines []core.RuntimeLogLine, received time.Time) error {
	if len(lines) == 0 {
		return nil
	}
	valid := map[[2]string]bool{}
	usage := map[[2]string]int64{}
	stmt, err := s.d.q.PrepareContext(ctx, `INSERT INTO runtime_logs(org_id, service_id, environment_id, deployment_id, instance_id,
		node_id, at, received_at, stderr, line, size_bytes, system) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return mapErr(err, "runtime logs")
	}
	defer stmt.Close()
	recTS := ts(received)
	for _, l := range lines {
		key := [2]string{l.ServiceID, l.EnvironmentID}
		ok, seen := valid[key]
		if !seen {
			var n int
			if err := s.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM services s JOIN environments e ON e.project_id = s.project_id
				WHERE s.org_id = ? AND s.id = ? AND e.org_id = ? AND e.id = ?`, s.org, l.ServiceID, s.org, l.EnvironmentID).Scan(&n); err != nil {
				return mapErr(err, "runtime logs")
			}
			ok = n > 0
			valid[key] = ok
		}
		if !ok {
			continue
		}
		line := core.CleanRuntimeLogLine(l.Line, 0)
		size := int64(len(line) + store.RuntimeLogOverhead)
		if _, err := stmt.ExecContext(ctx,
			s.org, l.ServiceID, l.EnvironmentID, l.DeploymentID, l.InstanceID, l.NodeID, ts(l.At), recTS, b2i(l.Stderr),
			line, size, b2i(l.System)); err != nil {
			return mapErr(err, "runtime logs")
		}
		usage[key] += size
	}
	usageKeys := make([][2]string, 0, len(usage))
	for key := range usage {
		usageKeys = append(usageKeys, key)
	}
	slices.SortFunc(usageKeys, func(a, b [2]string) int {
		if c := strings.Compare(a[0], b[0]); c != 0 {
			return c
		}
		return strings.Compare(a[1], b[1])
	})
	for _, key := range usageKeys {
		n := usage[key]
		if _, err := s.d.q.ExecContext(ctx, `INSERT INTO runtime_log_usage(org_id, service_id, environment_id, bytes) VALUES (?,?,?,?)
			ON CONFLICT(org_id, service_id, environment_id) DO UPDATE SET bytes = runtime_log_usage.bytes + excluded.bytes`, s.org, key[0], key[1], n); err != nil {
			return mapErr(err, "runtime log usage")
		}
	}
	return nil
}

// putRuntimeLogCursors moves this org's collection checkpoints forward; an instance id that
// already has another org's checkpoint is left alone.
func (s *orgStore) putRuntimeLogCursors(ctx context.Context, cursors map[string]time.Time, received time.Time) error {
	ids := make([]string, 0, len(cursors))
	for id := range cursors {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		at := cursors[id]
		if id == "" || at.IsZero() {
			continue
		}
		if _, err := s.d.q.ExecContext(ctx, `INSERT INTO runtime_log_cursors(instance_id, org_id, at, updated_at) VALUES (?,?,?,?)
			ON CONFLICT(instance_id) DO UPDATE SET at = MAX(runtime_log_cursors.at, excluded.at), updated_at = excluded.updated_at
			WHERE runtime_log_cursors.org_id = excluded.org_id`, id, s.org, ts(at), ts(received)); err != nil {
			return mapErr(err, "runtime log cursor")
		}
	}
	return nil
}

func (s *systemStore) WriteRuntimeLogs(ctx context.Context, writes []store.RuntimeLogWrite, received time.Time) error {
	if len(writes) == 0 {
		return nil
	}
	return s.d.atomic(ctx, func(t *DB) error {
		for _, w := range writes {
			if w.OrgID == "" {
				continue
			}
			os := &orgStore{d: t, org: w.OrgID}
			if err := os.appendRuntimeLogs(ctx, w.Lines, received); err != nil {
				return err
			}
			if err := os.putRuntimeLogCursors(ctx, w.Cursors, received); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *orgStore) RuntimeLogs(ctx context.Context, f store.RuntimeLogFilter) ([]core.RuntimeLogLine, error) {
	if f.ServiceID == "" || f.EnvironmentID == "" {
		return nil, fmt.Errorf("runtime logs: %w", core.ErrInvalid)
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	limit = min(limit, 1000)
	var where strings.Builder
	where.WriteString(`org_id = ? AND service_id = ? AND environment_id = ?`)
	args := []any{s.org, f.ServiceID, f.EnvironmentID}
	add := func(cond string, a ...any) {
		where.WriteString(" AND " + cond)
		args = append(args, a...)
	}
	if f.InstanceID != "" {
		add(`instance_id = ?`, f.InstanceID)
	}
	if f.NodeID != "" {
		add(`node_id = ?`, f.NodeID)
	}
	if f.Stderr != nil {
		add(`stderr = ?`, b2i(*f.Stderr))
	}
	if !f.From.IsZero() {
		add(`at >= ?`, ts(f.From))
	}
	if !f.To.IsZero() {
		add(`at < ?`, ts(f.To))
	}
	if !f.ReceivedSince.IsZero() {
		add(`received_at >= ?`, ts(f.ReceivedSince))
	}
	order := `at DESC, id DESC`
	if f.Asc {
		order = `at ASC, id ASC`
		if !f.After.At.IsZero() || f.After.ID != 0 {
			add(`(at > ? OR (at = ? AND id > ?))`, ts(f.After.At), ts(f.After.At), f.After.ID)
		}
	} else if !f.Before.At.IsZero() || f.Before.ID != 0 {
		add(`(at < ? OR (at = ? AND id < ?))`, ts(f.Before.At), ts(f.Before.At), f.Before.ID)
	}
	args = append(args, limit)
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+runtimeLogCols+` FROM runtime_logs WHERE `+where.String()+` ORDER BY `+order+` LIMIT ?`, args...)
	if err != nil {
		return nil, mapErr(err, "runtime logs")
	}
	defer rows.Close()
	out := []core.RuntimeLogLine{}
	for rows.Next() {
		l, err := scanRuntimeLog(rows, s.org)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *orgStore) RuntimeLogLine(ctx context.Context, id int64) (*core.RuntimeLogLine, error) {
	l, err := scanRuntimeLog(s.d.q.QueryRowContext(ctx, `SELECT `+runtimeLogCols+` FROM runtime_logs WHERE org_id = ? AND id = ?`, s.org, id), s.org)
	if err != nil {
		return nil, mapErr(err, "runtime log line")
	}
	return &l, nil
}

func (s *systemStore) RuntimeLogCursors(ctx context.Context) (map[string]time.Time, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT instance_id, at FROM runtime_log_cursors`)
	if err != nil {
		return nil, mapErr(err, "runtime log cursors")
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var id string
		var at int64
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		out[id] = fromTS(at)
	}
	return out, rows.Err()
}

const (
	defaultPruneChunk = 5000
	defaultPrunePause = 20 * time.Millisecond
)

type usageKey struct{ org, service, env string }

// deleteRuntimeLogs deletes the lines `where` selects (at most one chunk; the caller bounds it)
// in one transaction and takes their bytes off the running usage totals.
func (s *systemStore) deleteRuntimeLogs(ctx context.Context, where string, args ...any) (int64, error) {
	var n int64
	err := s.d.atomic(ctx, func(t *DB) error {
		rows, err := t.q.QueryContext(ctx, `DELETE FROM runtime_logs WHERE `+where+` RETURNING org_id, service_id, environment_id, size_bytes`, args...)
		if err != nil {
			return mapErr(err, "prune runtime logs")
		}
		freed := map[usageKey]int64{}
		for rows.Next() {
			var k usageKey
			var size int64
			if err := rows.Scan(&k.org, &k.service, &k.env, &size); err != nil {
				rows.Close()
				return err
			}
			freed[k] += size
			n++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return mapErr(err, "prune runtime logs")
		}
		freedKeys := make([]usageKey, 0, len(freed))
		for k := range freed {
			freedKeys = append(freedKeys, k)
		}
		slices.SortFunc(freedKeys, func(a, b usageKey) int {
			if c := strings.Compare(a.org, b.org); c != 0 {
				return c
			}
			if c := strings.Compare(a.service, b.service); c != 0 {
				return c
			}
			return strings.Compare(a.env, b.env)
		})
		for _, k := range freedKeys {
			b := freed[k]
			if _, err := t.q.ExecContext(ctx, `UPDATE runtime_log_usage SET bytes = MAX(0, bytes - ?)
				WHERE org_id = ? AND service_id = ? AND environment_id = ?`, b, k.org, k.service, k.env); err != nil {
				return mapErr(err, "runtime log usage")
			}
		}
		return nil
	})
	return n, err
}

func pause(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func queryUsage(ctx context.Context, q querier, query string, args ...any) ([][]any, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapErr(err, "runtime log usage")
	}
	defer rows.Close()
	var out [][]any
	cols, _ := rows.Columns()
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		out = append(out, vals)
	}
	return out, rows.Err()
}

func asString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	}
	return fmt.Sprint(v)
}

func asInt(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case float64:
		return int64(x)
	case string: // PostgreSQL returns SUM() as numeric
		n, _ := strconv.ParseInt(x, 10, 64)
		return n
	case []byte:
		n, _ := strconv.ParseInt(string(x), 10, 64)
		return n
	}
	return 0
}

func (s *systemStore) PruneRuntimeLogs(ctx context.Context, r store.RuntimeLogRetention) (int64, error) {
	chunk := r.ChunkRows
	if chunk <= 0 {
		chunk = defaultPruneChunk
	}
	wait := r.ChunkPause
	if wait == 0 {
		wait = defaultPrunePause
	}
	var total int64
	// drain deletes chunk by chunk until a chunk comes back short.
	drain := func(where string, args ...any) error {
		for {
			n, err := s.deleteRuntimeLogs(ctx, where, append(args, chunk)...)
			total += n
			if err != nil {
				return err
			}
			if n < int64(chunk) {
				return nil
			}
			if err := pause(ctx, wait); err != nil {
				return err
			}
		}
	}
	if !r.ReceivedBefore.IsZero() {
		if err := drain(`id IN (SELECT id FROM runtime_logs WHERE received_at < ? ORDER BY received_at LIMIT ?)`, ts(r.ReceivedBefore)); err != nil {
			return total, err
		}
		// A cursor of an instance that is no longer live and has not collected anything within
		// the window has nothing left to protect.
		if _, err := s.d.q.ExecContext(ctx, `DELETE FROM runtime_log_cursors WHERE updated_at < ? AND instance_id NOT IN
			(SELECT id FROM instances WHERE state IN ('starting','healthy','draining'))`, ts(r.ReceivedBefore)); err != nil {
			return total, mapErr(err, "prune runtime log cursors")
		}
	}
	// Lines of deleted services and environments (deletes do not cascade into the log table).
	gone, err := queryUsage(ctx, s.d.q, `SELECT org_id, service_id, environment_id FROM runtime_log_usage u
		WHERE NOT EXISTS (SELECT 1 FROM services s WHERE s.id = u.service_id AND s.org_id = u.org_id)
		OR NOT EXISTS (SELECT 1 FROM environments e WHERE e.id = u.environment_id AND e.org_id = u.org_id)`)
	if err != nil {
		return total, err
	}
	for _, g := range gone {
		org, svc, env := asString(g[0]), asString(g[1]), asString(g[2])
		if err := drain(`id IN (SELECT id FROM runtime_logs WHERE org_id = ? AND service_id = ? AND environment_id = ? LIMIT ?)`, org, svc, env); err != nil {
			return total, err
		}
		if _, err := s.d.q.ExecContext(ctx, `DELETE FROM runtime_log_usage WHERE org_id = ? AND service_id = ? AND environment_id = ?
			AND NOT EXISTS (SELECT 1 FROM runtime_logs WHERE org_id = ? AND service_id = ? AND environment_id = ?)`,
			org, svc, env, org, svc, env); err != nil {
			return total, mapErr(err, "runtime log usage")
		}
	}
	// Byte budgets, from the running totals: the oldest lines (by receipt order) of a service
	// or org over its budget go until it fits.
	trim := func(col, id string, excess int64) error {
		for excess > 0 {
			rows, err := queryUsage(ctx, s.d.q, `SELECT id, size_bytes FROM runtime_logs WHERE `+col+` = ? ORDER BY id LIMIT ?`, id, chunk)
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				// The totals drifted (nothing left to delete): start them over.
				_, err := s.d.q.ExecContext(ctx, `UPDATE runtime_log_usage SET bytes = 0 WHERE `+col+` = ?`, id)
				return mapErr(err, "runtime log usage")
			}
			var cut, freed int64
			for _, row := range rows {
				cut, freed = asInt(row[0]), freed+asInt(row[1])
				if freed >= excess {
					break
				}
			}
			n, err := s.deleteRuntimeLogs(ctx, col+` = ? AND id <= ?`, id, cut)
			total += n
			if err != nil {
				return err
			}
			excess -= freed
			if excess > 0 {
				if err := pause(ctx, wait); err != nil {
					return err
				}
			}
		}
		return nil
	}
	budget := func(col string, max int64) error {
		if max <= 0 {
			return nil
		}
		over, err := queryUsage(ctx, s.d.q, `SELECT `+col+`, SUM(bytes) FROM runtime_log_usage GROUP BY `+col+` HAVING SUM(bytes) > ?`, max)
		if err != nil {
			return err
		}
		for _, o := range over {
			if err := trim(col, asString(o[0]), asInt(o[1])-max); err != nil {
				return err
			}
		}
		return nil
	}
	if err := budget("service_id", r.ServiceMaxBytes); err != nil {
		return total, err
	}
	if err := budget("org_id", r.OrgMaxBytes); err != nil {
		return total, err
	}
	return total, nil
}

const logDrainCols = `id, org_id, name, protocol, endpoint, header_meta, project_ids, include_build_logs, enabled, created_by,
	created_at, updated_at, last_success_at, last_error_at, last_error_class`

func scanLogDrain(sc interface{ Scan(...any) error }) (*core.LogDrain, error) {
	var d core.LogDrain
	var meta, projects string
	var build, enabled int
	var created, updated, success, failed int64
	if err := sc.Scan(&d.ID, &d.OrgID, &d.Name, &d.Protocol, &d.Endpoint, &meta, &projects, &build, &enabled, &d.CreatedBy,
		&created, &updated, &success, &failed, &d.LastErrorClass); err != nil {
		return nil, err
	}
	d.Headers, d.ProjectIDs = []core.LogDrainHeader{}, []string{}
	if err := json.Unmarshal([]byte(meta), &d.Headers); err != nil {
		return nil, fmt.Errorf("log drain header metadata: %w", err)
	}
	if err := json.Unmarshal([]byte(projects), &d.ProjectIDs); err != nil {
		return nil, fmt.Errorf("log drain projects: %w", err)
	}
	if d.Headers == nil {
		d.Headers = []core.LogDrainHeader{}
	}
	if d.ProjectIDs == nil {
		d.ProjectIDs = []string{}
	}
	d.IncludeBuildLogs, d.Enabled = build != 0, enabled != 0
	d.CreatedAt, d.UpdatedAt, d.LastSuccessAt, d.LastErrorAt = fromTS(created), fromTS(updated), fromTS(success), fromTS(failed)
	return &d, nil
}

func queryLogDrains(ctx context.Context, q querier, query string, args ...any) ([]core.LogDrain, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapErr(err, "log drains")
	}
	defer rows.Close()
	out := []core.LogDrain{}
	for rows.Next() {
		d, err := scanLogDrain(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

func validLogDrain(d *core.LogDrain) error {
	if d.ID == "" || d.Name == "" || d.Endpoint == "" || (d.Protocol != core.LogDrainHTTP && d.Protocol != core.LogDrainGRPC) {
		return fmt.Errorf("log drain: %w", core.ErrInvalid)
	}
	return nil
}

func logDrainJSON(d *core.LogDrain) (meta, projects string, err error) {
	h, p := d.Headers, d.ProjectIDs
	if h == nil {
		h = []core.LogDrainHeader{}
	}
	if p == nil {
		p = []string{}
	}
	mb, err := json.Marshal(h)
	if err != nil {
		return "", "", err
	}
	pb, err := json.Marshal(p)
	return string(mb), string(pb), err
}

// checkDrainProjects refuses project ids that are not the org's.
func (s *orgStore) checkDrainProjects(ctx context.Context, ids []string) error {
	for _, id := range ids {
		var n int
		if err := s.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE org_id = ? AND id = ?`, s.org, id).Scan(&n); err != nil {
			return mapErr(err, "project")
		}
		if n == 0 {
			return fmt.Errorf("project %s: %w", id, core.ErrNotFound)
		}
	}
	return nil
}

func (s *orgStore) LogDrains(ctx context.Context) ([]core.LogDrain, error) {
	return queryLogDrains(ctx, s.d.q, `SELECT `+logDrainCols+` FROM log_drains WHERE org_id = ? ORDER BY name`, s.org)
}

func (s *orgStore) LogDrain(ctx context.Context, id string) (*core.LogDrain, error) {
	d, err := scanLogDrain(s.d.q.QueryRowContext(ctx, `SELECT `+logDrainCols+` FROM log_drains WHERE org_id = ? AND id = ?`, s.org, id))
	return d, mapErr(err, "log drain")
}

func (s *orgStore) LogDrainHeaders(ctx context.Context, id string) (store.SealedSecret, error) {
	var sec store.SealedSecret
	err := s.d.q.QueryRowContext(ctx, `SELECT headers, headers_nonce FROM log_drains WHERE org_id = ? AND id = ?`, s.org, id).
		Scan(&sec.Cipher, &sec.Nonce)
	return sec, mapErr(err, "log drain")
}

func (s *orgStore) CreateLogDrain(ctx context.Context, d *core.LogDrain, headers store.SealedSecret) error {
	if err := validLogDrain(d); err != nil {
		return err
	}
	meta, projects, err := logDrainJSON(d)
	if err != nil {
		return err
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = now()
	}
	d.UpdatedAt, d.OrgID = d.CreatedAt, s.org
	return s.tx(ctx, func(x *orgStore) error {
		if err := x.checkDrainProjects(ctx, d.ProjectIDs); err != nil {
			return err
		}
		_, err := x.d.q.ExecContext(ctx, `INSERT INTO log_drains(id, org_id, name, protocol, endpoint, header_meta, headers, headers_nonce,
			project_ids, include_build_logs, enabled, created_by, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			d.ID, s.org, d.Name, d.Protocol, d.Endpoint, meta, headers.Cipher, headers.Nonce, projects, b2i(d.IncludeBuildLogs),
			b2i(d.Enabled), d.CreatedBy, ts(d.CreatedAt), ts(d.UpdatedAt))
		return mapErr(err, "log drain")
	})
}

func (s *orgStore) UpdateLogDrain(ctx context.Context, d *core.LogDrain, headers *store.SealedSecret) error {
	if err := validLogDrain(d); err != nil {
		return err
	}
	meta, projects, err := logDrainJSON(d)
	if err != nil {
		return err
	}
	d.UpdatedAt = now()
	return s.tx(ctx, func(x *orgStore) error {
		if err := x.checkDrainProjects(ctx, d.ProjectIDs); err != nil {
			return err
		}
		var res sql.Result
		if headers != nil {
			res, err = x.d.q.ExecContext(ctx, `UPDATE log_drains SET name = ?, protocol = ?, endpoint = ?, header_meta = ?, headers = ?,
				headers_nonce = ?, project_ids = ?, include_build_logs = ?, enabled = ?, updated_at = ? WHERE org_id = ? AND id = ?`,
				d.Name, d.Protocol, d.Endpoint, meta, headers.Cipher, headers.Nonce, projects, b2i(d.IncludeBuildLogs), b2i(d.Enabled),
				ts(d.UpdatedAt), s.org, d.ID)
		} else {
			res, err = x.d.q.ExecContext(ctx, `UPDATE log_drains SET name = ?, protocol = ?, endpoint = ?, project_ids = ?,
				include_build_logs = ?, enabled = ?, updated_at = ? WHERE org_id = ? AND id = ?`,
				d.Name, d.Protocol, d.Endpoint, projects, b2i(d.IncludeBuildLogs), b2i(d.Enabled), ts(d.UpdatedAt), s.org, d.ID)
		}
		return affected(res, err, "log drain")
	})
}

func (s *orgStore) DeleteLogDrain(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM log_drains WHERE org_id = ? AND id = ?`, s.org, id)
	return affected(res, err, "log drain")
}

func (s *orgStore) PutLogDrainDelivery(ctx context.Context, id string, lastSuccess, lastError time.Time, class string) error {
	_, err := s.d.q.ExecContext(ctx, `UPDATE log_drains SET last_success_at = ?, last_error_at = ?, last_error_class = ?
		WHERE org_id = ? AND id = ?`, ts(lastSuccess), ts(lastError), class, s.org, id)
	return mapErr(err, "log drain")
}

func (s *systemStore) AllLogDrains(ctx context.Context) ([]core.LogDrain, error) {
	return queryLogDrains(ctx, s.d.q, `SELECT `+logDrainCols+` FROM log_drains ORDER BY org_id, name`)
}
