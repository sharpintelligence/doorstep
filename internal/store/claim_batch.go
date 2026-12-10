package store

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sharpintelligence/doorstep/internal/core"
)

type BatchLimit func(core.Target) int

type ClaimedBatch struct {
	Deployment core.Deployment
	Claim      Claim
	Superseded []core.DeploymentID
}

const headPrioritySQL = `SELECT priority FROM queue_entries WHERE deployment_id = $1`

const batchWindowSQL = `
SELECT q.deployment_id,
    (SELECT min(f.id) FROM deployments f WHERE f.app_id = q.app_id AND f.commit_sha = d.commit_sha)
FROM queue_entries q
JOIN deployments d ON d.id = q.deployment_id
WHERE q.app_id = $1
  AND q.priority = $2
  AND q.deployment_id >= $3
  AND d.state = 'queued'
  AND d.kind = 'deploy'
ORDER BY q.deployment_id
LIMIT $4
FOR NO KEY UPDATE OF q`

const olderLowerPrioritySQL = `
SELECT q.deployment_id
FROM queue_entries q
JOIN deployments d ON d.id = q.deployment_id
WHERE q.app_id = $1
  AND q.priority < $2
  AND q.deployment_id < $3
  AND d.state = 'queued'
  AND d.kind = 'deploy'
ORDER BY q.deployment_id
FOR NO KEY UPDATE OF q`

const commitsSeenBeforeSQL = `
WITH first_seen AS (
    SELECT commit_sha, min(id) AS id
    FROM deployments
    WHERE app_id = $1
      AND commit_sha IN (SELECT commit_sha FROM deployments WHERE id = ANY($2::bigint[]) OR id = $3)
    GROUP BY commit_sha
)
SELECT d.id
FROM deployments d
JOIN first_seen c ON c.commit_sha = d.commit_sha
WHERE d.id = ANY($2::bigint[])
  AND c.id < (SELECT f.id FROM first_seen f JOIN deployments w ON w.commit_sha = f.commit_sha WHERE w.id = $3)
ORDER BY d.id`

const supersedeSQL = `
UPDATE deployments
SET state = 'superseded', superseded_by_id = $2, finished_at = now()
WHERE id = ANY($1::bigint[]) AND state = 'queued'
RETURNING id`

const deleteQueueEntriesSQL = `DELETE FROM queue_entries WHERE deployment_id = ANY($1::bigint[])`

const deploymentNumberSQL = `SELECT number FROM deployments WHERE id = $1`

const insertSupersededEventsSQL = `
INSERT INTO deployment_events (deployment_id, app_id, type, from_state, to_state, actor, message)
SELECT id, $2, 'transition', 'queued', 'superseded', $3, $4
FROM unnest($1::bigint[]) WITH ORDINALITY AS s (id, n)
ORDER BY n`

const leaseWinnerSQL = `
WITH previous AS (
    SELECT deployment_id, coalesce(lease_owner, last_lease_owner, '') AS holder,
        CASE WHEN lease_owner IS NOT NULL THEN lease_expires_at END AS expired_lease
    FROM queue_entries
    WHERE deployment_id = $1
)
UPDATE queue_entries q
SET lease_owner = $2,
    lease_expires_at = now() + $3::interval,
    attempts = q.attempts + 1,
    available_at = LEAST(q.available_at, now())
FROM previous
WHERE q.deployment_id = previous.deployment_id
RETURNING q.attempts, q.lease_expires_at, previous.holder, previous.expired_lease`

func (s *Store) ClaimBatch(ctx context.Context, workerID string, lease time.Duration, limit BatchLimit, shared Shared) (ClaimedBatch, bool, error) {
	if err := validateClaimArgs(workerID, lease); err != nil {
		return ClaimedBatch{}, false, fmt.Errorf("claim batch: %w", err)
	}
	if limit == nil {
		limit = func(core.Target) int { return 1 }
	}
	r, err := s.claimRetrying(ctx, workerID, lease, limit, shared)
	if err != nil || !r.found {
		return ClaimedBatch{}, false, err
	}
	return ClaimedBatch{Deployment: r.deployment, Claim: r.claim, Superseded: r.superseded}, true, nil
}

func (s *Store) batch(ctx context.Context, r *claimResult, workerID string, lease time.Duration, limit BatchLimit) error {
	head := r.deployment
	if head.State != core.StateQueued || head.Kind != core.KindDeploy {
		return nil
	}
	var priority int
	if err := s.db.QueryRow(ctx, headPrioritySQL, head.ID).Scan(&priority); err != nil {
		return fmt.Errorf("read priority of deployment %d: %w", head.ID, err)
	}

	window, err := s.batchWindow(ctx, r.appID, priority, head.ID, max(limit(head.Target), 1))
	if err != nil {
		return fmt.Errorf("select batch for deployment %d: %w", head.ID, err)
	}
	if len(window) == 0 {
		return nil
	}
	newest := slices.MaxFunc(window, func(a, b windowEntry) int {
		return cmp.Or(cmp.Compare(a.firstSeen, b.firstSeen), cmp.Compare(a.id, b.id))
	})
	winner := newest.id
	older, err := s.deploymentIDs(ctx, olderLowerPrioritySQL, r.appID, priority, winner)
	if err != nil {
		return fmt.Errorf("select deploys older than deployment %d: %w", winner, err)
	}
	candidates := older
	for _, e := range window {
		if e.id != winner {
			candidates = append(candidates, e.id)
		}
	}
	superseded, err := s.supersede(ctx, r.appID, candidates, winner)
	if err != nil {
		return err
	}
	r.superseded = superseded
	if winner == head.ID {
		return nil
	}

	if err := s.db.QueryRow(ctx, leaseWinnerSQL, winner, workerID, lease).Scan(&r.claim.Attempt, &r.claim.LeaseExpiresAt, &r.claim.PreviousHolder, &r.claim.ExpiredLease); err != nil {
		return fmt.Errorf("lease deployment %d: %w", winner, err)
	}
	r.deployment, err = s.GetDeployment(ctx, winner)
	return err
}

type windowEntry struct {
	id        core.DeploymentID
	firstSeen core.DeploymentID
}

func (s *Store) batchWindow(ctx context.Context, appID AppID, priority int, head core.DeploymentID, limit int) ([]windowEntry, error) {
	rows, err := s.db.Query(ctx, batchWindowSQL, appID, priority, head, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (windowEntry, error) {
		var e windowEntry
		err := row.Scan(&e.id, &e.firstSeen)
		return e, err
	})
}

func (s *Store) supersede(ctx context.Context, appID AppID, ids []core.DeploymentID, winner core.DeploymentID) ([]core.DeploymentID, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	older, err := s.deploymentIDs(ctx, commitsSeenBeforeSQL, appID, ids, winner)
	if err != nil {
		return nil, fmt.Errorf("order commits against deployment %d: %w", winner, err)
	}
	if len(older) == 0 {
		return nil, nil
	}
	superseded, err := s.deploymentIDs(ctx, supersedeSQL, older, winner)
	if err != nil {
		return nil, fmt.Errorf("supersede deployments by %d: %w", winner, err)
	}
	if len(superseded) == 0 {
		return nil, nil
	}
	slices.Sort(superseded)
	if _, err := s.db.Exec(ctx, deleteQueueEntriesSQL, superseded); err != nil {
		return nil, fmt.Errorf("dequeue deployments superseded by %d: %w", winner, err)
	}
	if err := s.settleGates(ctx, superseded); err != nil {
		return nil, err
	}
	var number core.DeploymentNumber
	if err := s.db.QueryRow(ctx, deploymentNumberSQL, winner).Scan(&number); err != nil {
		return nil, fmt.Errorf("read the number of deployment %d: %w", winner, err)
	}
	message := "superseded by deployment " + number.Ref()
	if _, err := s.db.Exec(ctx, insertSupersededEventsSQL, superseded, appID, systemActor, message); err != nil {
		return nil, fmt.Errorf("record deployments superseded by %d: %w", winner, err)
	}
	return superseded, nil
}

func (s *Store) deploymentIDs(ctx context.Context, sql string, args ...any) ([]core.DeploymentID, error) {
	rows, err := s.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[core.DeploymentID])
}
