package store

import (
	"context"
	"fmt"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const endedUnreportedSQL = `SELECT` + deploymentColumns + deploymentTables + `
WHERE d.github_reported_at IS NULL
  AND d.finished_at IS NOT NULL
  AND d.state IN ('succeeded', 'failed', 'cancelled', 'superseded', 'skipped')
  AND d.finished_at > now() - $1::interval
  AND d.finished_at <= now() - $2::interval
  AND a.name = ANY($4::text[])
ORDER BY d.finished_at DESC, d.id DESC
LIMIT $3`

const markGitHubReportedSQL = `
UPDATE deployments SET github_reported_at = now()
WHERE id = $1 AND github_reported_at IS NULL AND finished_at IS NOT NULL`

const succeededSinceSQL = `
SELECT EXISTS (
    SELECT 1
    FROM deployments d
    JOIN deployments n ON n.app_id = d.app_id
    WHERE d.id = $1
      AND n.state = 'succeeded'
      AND n.finished_at > d.finished_at
)`

func (s *Store) SucceededSince(ctx context.Context, id core.DeploymentID) (bool, error) {
	var since bool
	if err := s.db.QueryRow(ctx, succeededSinceSQL, id).Scan(&since); err != nil {
		return false, fmt.Errorf("find deployments that succeeded after deployment %d: %w", id, err)
	}
	return since, nil
}

func (s *Store) EndedUnreported(ctx context.Context, apps []string, within, settled time.Duration, limit int) ([]core.Deployment, error) {
	deployments, err := s.queryDeployments(ctx, endedUnreportedSQL, within, settled, limit, apps)
	if err != nil {
		return nil, fmt.Errorf("ended deployments not reported to github: %w", err)
	}
	return deployments, nil
}

func (s *Store) MarkGitHubReported(ctx context.Context, id core.DeploymentID) error {
	if _, err := s.db.Exec(ctx, markGitHubReportedSQL, id); err != nil {
		return fmt.Errorf("mark deployment %d reported to github: %w", id, err)
	}
	return nil
}
