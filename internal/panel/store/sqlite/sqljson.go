package sqlite

// The few queries that read inside JSON text columns. SQLite and PostgreSQL spell that
// differently, so each has one function returning the statement for the engine in use. The
// columns are TEXT on both engines; PostgreSQL casts them to jsonb where needed.

// unlinkGitSource removes a deleted connection's ids from every service's source document.
func unlinkGitSource(pg bool) string {
	if pg {
		return `UPDATE services SET source = ((source::jsonb) - 'git_connection_id' - 'git_repo_id')::text,
			git_connection_id = '', git_repo_id = 0 WHERE org_id = ? AND git_connection_id = ?`
	}
	return `UPDATE services SET source = json_remove(source, '$.git_connection_id', '$.git_repo_id'),
			git_connection_id = '', git_repo_id = 0 WHERE org_id = ? AND git_connection_id = ?`
}

// dropQueueBinding removes one service id from the bindings array of every queue in the org.
func dropQueueBinding(pg bool) string {
	if pg {
		return `UPDATE queues SET bindings=(SELECT COALESCE(jsonb_agg(v), '[]'::jsonb)::text FROM jsonb_array_elements_text(CASE WHEN jsonb_typeof(queues.bindings::jsonb) = 'array' THEN queues.bindings::jsonb ELSE '[]'::jsonb END) v WHERE v <> ?) WHERE org_id=?`
	}
	return `UPDATE queues SET bindings=(SELECT json_group_array(value) FROM json_each(queues.bindings) WHERE value <> ?) WHERE org_id=?`
}

// registryCredentialUses counts services that reference a registry credential id (three
// placeholders: org, id, id).
func registryCredentialUses(pg bool) string {
	if pg {
		return `SELECT COUNT(*) FROM services WHERE org_id = ? AND
			((source::jsonb->>'registry_credential_id') = ? OR
			CASE WHEN build <> '' THEN (build::jsonb->'actions'->>'registry_credential_id') END = ?)`
	}
	return `SELECT COUNT(*) FROM services WHERE org_id = ? AND
			(json_extract(source, '$.registry_credential_id') = ? OR
			CASE WHEN build <> '' THEN json_extract(build, '$.actions.registry_credential_id') END = ?)`
}

// wafRuleMatch is the WAF event filter on one matched rule id (one placeholder).
func wafRuleMatch(pg bool) string {
	if pg {
		return ` AND EXISTS (SELECT 1 FROM jsonb_array_elements(convert_from(event, 'UTF8')::jsonb->'matches') m WHERE CAST(m->>'rule_id' AS BIGINT) = ?)`
	}
	return ` AND EXISTS (SELECT 1 FROM json_each(event,'$.matches') WHERE json_extract(value,'$.rule_id') = ?)`
}

// httpMetricsQuery groups the per-minute status maps into buckets before rows reach Go.
func httpMetricsQuery(pg bool) string {
	if pg {
		return `WITH selected AS (
        SELECT *, at / ? * ? AS bucket FROM http_metrics
        WHERE org_id=? AND service_id=? AND environment_id=? AND at>=?
      ), observed AS (SELECT bucket,COUNT(DISTINCT at) AS minutes FROM selected GROUP BY bucket)
      SELECT s.bucket,MAX(s.last_sample),j.key,SUM(j.value::bigint)::bigint,SUM(CAST(j.value AS DOUBLE PRECISION)/s.seconds)/o.minutes
      FROM selected s JOIN observed o ON o.bucket=s.bucket,jsonb_each_text(s.statuses::jsonb) j
      GROUP BY s.bucket,j.key,o.minutes ORDER BY s.bucket,j.key`
	}
	return `WITH selected AS (
        SELECT *, at / ? * ? AS bucket FROM http_metrics
        WHERE org_id=? AND service_id=? AND environment_id=? AND at>=?
      ), observed AS (SELECT bucket,COUNT(DISTINCT at) AS minutes FROM selected GROUP BY bucket)
      SELECT s.bucket,MAX(s.last_sample),j.key,SUM(j.value),SUM(CAST(j.value AS REAL)/s.seconds)/o.minutes
      FROM selected s JOIN observed o ON o.bucket=s.bucket,json_each(s.statuses) j
      GROUP BY s.bucket,j.key ORDER BY s.bucket,j.key`
}
