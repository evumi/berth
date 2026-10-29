package sqlite

import (
	"context"

	"github.com/evumi/berth/internal/panel/store"
)

func (s *systemStore) RetainedImages(ctx context.Context, keep int) ([]string, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT DISTINCT image FROM (
		SELECT org_id, id, image, status,
			ROW_NUMBER() OVER (PARTITION BY org_id, service_id, environment_id
				ORDER BY CASE WHEN status = 'superseded' AND image != '' THEN 0 ELSE 1 END,
				created_at DESC, rowid DESC) AS rn
		FROM deployments) AS d
		WHERE image != '' AND (
			status NOT IN ('live','failed','rolled_back','superseded','cancelled')
			OR status = 'live'
			OR (status = 'superseded' AND rn <= ?)
			OR EXISTS (SELECT 1 FROM instances i WHERE i.org_id = d.org_id AND i.deployment_id = d.id
				AND i.state IN ('starting','healthy','draining')))
		ORDER BY image`, max(keep, 0))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var img string
		if err := rows.Scan(&img); err != nil {
			return nil, err
		}
		out = append(out, img)
	}
	return out, rows.Err()
}

func (s *systemStore) VolumeScopes(ctx context.Context) ([]store.DeployScope, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT s.org_id, s.id, e.id FROM services s
		JOIN environments e ON e.org_id = s.org_id AND e.project_id = s.project_id
		WHERE s.deleting_at = 0 AND e.status NOT IN ('deleted','archiving','archived')
		ORDER BY s.org_id, s.id, e.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.DeployScope
	for rows.Next() {
		var sc store.DeployScope
		if err := rows.Scan(&sc.OrgID, &sc.ServiceID, &sc.EnvironmentID); err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}
