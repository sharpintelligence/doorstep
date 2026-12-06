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
SELECT COALESCE(e.data->>$2, ''), a.name
FROM deployment_events e
JOIN apps a ON a.id = e.app_id
WHERE e.deployment_id = $1 AND e.type = 'transition' AND e.to_state = 'staging'
ORDER BY e.id DESC
LIMIT 1`

const selectDeploymentAppSQL = `SELECT app_id FROM deployments WHERE id = $1`

const claimStagingSweepSQL = `
UPDATE staging_sweep_state
SET next_sweep_at = now() + $1::interval
WHERE next_sweep_at <= now()
RETURNING next_sweep_at`

type StagingVerdict func(locks []core.Lock) (status core.GateStatus, message string, evidence json.RawMessage, err error)

type StagingRelease struct {
	Transition Transition
	Gate       core.GateResult
	Judge      StagingVerdict
}

type StagingReleased struct {
	Deployment core.Deployment
	Gate       core.GateResult
	Changed    bool
	Released   bool
}

func (s *Store) StagingRun(ctx context.Context, id core.DeploymentID) (core.StagingRun, error) {
	var nonce, app string
	err := s.db.QueryRow(ctx, selectStagingNonceSQL, id, core.StagingNonceEventKey).Scan(&nonce, &app)
	if errors.Is(err, pgx.ErrNoRows) {
		return core.StagingRun{}, fmt.Errorf("deployment %d never entered staging: %w", id, core.ErrNotFound)
	}
	if err != nil {
		return core.StagingRun{}, fmt.Errorf("read the staging run of deployment %d: %w", id, err)
	}
	run := core.StagingRun{App: app, Deployment: id, Nonce: nonce}
	if err := run.Validate(); err != nil {
		return core.StagingRun{}, fmt.Errorf("staging run of deployment %d: %w", id, err)
	}
	return run, nil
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
