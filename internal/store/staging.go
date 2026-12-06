package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const selectStagingNonceSQL = `
SELECT COALESCE(e.data->>$2, ''), COALESCE(e.data->>$3, ''), COALESCE(e.data->>$4, ''), a.name
FROM deployment_events e
JOIN apps a ON a.id = e.app_id
WHERE e.deployment_id = $1 AND e.type = 'transition' AND e.to_state = 'staging'
ORDER BY e.id DESC
LIMIT 1`

const selectStagingLocationsSQL = `
SELECT DISTINCT e.data->>$1, e.data->>$2
FROM deployment_events e
JOIN deployments d ON d.id = e.deployment_id
WHERE e.type = 'transition' AND e.to_state = 'staging'
  AND e.data ? $1 AND e.data ? $2
  AND (d.finished_at IS NULL OR d.finished_at > now() - $3::interval)
ORDER BY 1, 2`

const selectDeploymentAppSQL = `SELECT app_id FROM deployments WHERE id = $1`

const selectQueuePrioritySQL = `SELECT priority FROM queue_entries WHERE deployment_id = $1`

const claimStagingSweepSQL = `
UPDATE staging_sweep_state
SET next_sweep_at = now() + $1::interval * 0.9
WHERE next_sweep_at <= now()
RETURNING next_sweep_at`

type StagingVerdict func(locks []core.Lock) (status core.GateStatus, message string, evidence json.RawMessage, err error)

type StagingRelease struct {
	Transition Transition
	Gate       core.GateResult
	Judge      StagingVerdict
	Shared     Shared
}

type StagingReleased struct {
	Deployment core.Deployment
	Gate       core.GateResult
	Changed    bool
	Released   bool
}

func (s *Store) StagingRun(ctx context.Context, id core.DeploymentID) (core.StagingRun, error) {
	var nonce, app string
	var location core.StagingLocation
	err := s.db.QueryRow(ctx, selectStagingNonceSQL, id, core.StagingNonceEventKey, core.StagingRepositoryEventKey, core.StagingBranchEventKey).
		Scan(&nonce, &location.Repository, &location.Branch, &app)
	if errors.Is(err, pgx.ErrNoRows) {
		return core.StagingRun{}, fmt.Errorf("deployment %d never entered staging: %w", id, core.ErrNotFound)
	}
	if err != nil {
		return core.StagingRun{}, fmt.Errorf("read the staging run of deployment %d: %w", id, err)
	}
	run := core.StagingRun{App: app, Deployment: id, Nonce: nonce, Location: location}
	if err := run.Validate(); err != nil {
		return core.StagingRun{}, fmt.Errorf("staging run of deployment %d: %w", id, err)
	}
	return run, nil
}

func (s *Store) StagingLocations(ctx context.Context, finishedWithin time.Duration) ([]core.StagingLocation, error) {
	rows, err := s.db.Query(ctx, selectStagingLocationsSQL, core.StagingRepositoryEventKey, core.StagingBranchEventKey, finishedWithin)
	if err != nil {
		return nil, fmt.Errorf("list staging locations: %w", err)
	}
	locations, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (core.StagingLocation, error) {
		var l core.StagingLocation
		err := row.Scan(&l.Repository, &l.Branch)
		return l, err
	})
	if err != nil {
		return nil, fmt.Errorf("list staging locations: %w", err)
	}
	return locations, nil
}

func (s *Store) ReleaseStaging(ctx context.Context, r StagingRelease) (StagingReleased, error) {
	t := r.Transition
	if t.From != core.StateStaging || t.To != core.StatePinning || t.ID != r.Gate.DeploymentID || r.Judge == nil {
		return StagingReleased{}, fmt.Errorf("release staging of deployment %d: %w", t.ID, core.ErrInvalidTransition)
	}
	var out StagingReleased
	err := s.InTx(ctx, func(tx *Store) error {
		out = StagingReleased{}
		if _, err := tx.db.Exec(ctx, lockGlobalFreezeSharedSQL); err != nil {
			return fmt.Errorf("wait for global freeze: %w", err)
		}
		var appID AppID
		err := tx.db.QueryRow(ctx, selectDeploymentAppSQL, t.ID).Scan(&appID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("deployment %d: %w", t.ID, core.ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("read the app of deployment %d: %w", t.ID, err)
		}
		if _, err := tx.db.Exec(ctx, lockAppSQL, appID); err != nil {
			return fmt.Errorf("lock the app of deployment %d: %w", t.ID, err)
		}
		d, err := tx.GetDeployment(ctx, t.ID)
		if err != nil {
			return err
		}
		if d.State != t.From {
			return fmt.Errorf("%w: deployment %d is %s, expected %s", core.ErrStateConflict, d.ID, d.State, t.From)
		}
		locks, err := tx.queryLocks(ctx, blockingFreezesSQL, d.Target.App, d.Target.Environment)
		if err != nil {
			return fmt.Errorf("read freezes of %s: %w", d.Target, err)
		}
		gate := r.Gate
		gate.Status, gate.Message, gate.Evidence, err = r.Judge(locks)
		if err != nil {
			return err
		}
		if gate.Status == core.GatePassed && r.Shared != nil {
			if err := tx.holdForSharedApplication(ctx, d, r.Shared(d.Target), &gate); err != nil {
				return err
			}
		}
		out.Gate, out.Changed, err = tx.RecordGateResult(ctx, gate)
		if err != nil {
			return err
		}
		out.Deployment = d
		if out.Gate.Status != core.GatePassed {
			return nil
		}
		out.Deployment, err = tx.TransitionDeployment(ctx, t)
		out.Released = err == nil
		return err
	})
	if err != nil {
		return StagingReleased{}, fmt.Errorf("release staging of deployment %d: %w", t.ID, err)
	}
	return out, nil
}

func (s *Store) ClaimStagingSweep(ctx context.Context, every time.Duration) (bool, error) {
	if every <= 0 {
		return false, fmt.Errorf("claim staging sweep: interval must be positive, got %s", every)
	}
	var next time.Time
	err := s.db.QueryRow(ctx, claimStagingSweepSQL, every).Scan(&next)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("claim staging sweep: %w", err)
	}
	return true, nil
}

func (s *Store) holdForSharedApplication(ctx context.Context, d core.Deployment, shared SharedApplication, gate *core.GateResult) error {
	if shared.Key == "" || len(shared.Peers) == 0 {
		return nil
	}
	var priority core.Priority
	err := s.db.QueryRow(ctx, selectQueuePrioritySQL, d.ID).Scan(&priority)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("deployment %d in staging has no queue entry: %w", d.ID, core.ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("read the queue priority of deployment %d: %w", d.ID, err)
	}
	w, held, err := s.lockSharedHolder(ctx, d.ID, priority, shared)
	if err != nil || !held {
		return err
	}
	evidence, err := json.Marshal(map[string]any{"argocd_application": w.ArgoCDApplication, "app": w.App, "deployment_id": w.DeploymentID})
	if err != nil {
		return err
	}
	gate.Status = core.GatePending
	gate.Message = fmt.Sprintf("waiting for %s deployment %d, which shares Argo CD Application %s", w.App, w.DeploymentID, w.ArgoCDApplication)
	gate.Evidence = evidence
	return nil
}
