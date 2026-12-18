package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const foreignKeyViolation = "23503"

const gateResultColumns = `deployment_id, name, type, phase, status, message, evidence, coalesce(failure_class, ''), started_at, finished_at, updated_at`

const insertGateResultSQL = `
INSERT INTO gate_results (deployment_id, name, type, phase, status, message, evidence, failure_class, finished_at)
VALUES ($1, $2, $3, $4, $5::text, $6, $7::jsonb, NULLIF($8::text, ''), CASE WHEN $5::text = 'pending' THEN NULL ELSE now() END)
ON CONFLICT (deployment_id, name) DO NOTHING
RETURNING ` + gateResultColumns

const lockGateResultSQL = `
SELECT status FROM gate_results WHERE deployment_id = $1 AND name = $2 FOR UPDATE`

const updateGateResultSQL = `
UPDATE gate_results AS g SET
    type = $3,
    phase = $4,
    status = $5::text,
    message = $6,
    evidence = $7::jsonb,
    failure_class = NULLIF($8::text, ''),
    started_at = CASE
        WHEN g.status <> 'pending' AND $5::text = 'pending' THEN now()
        ELSE g.started_at
    END,
    finished_at = CASE
        WHEN $5::text = 'pending' THEN NULL
        WHEN g.status = $5::text THEN g.finished_at
        ELSE now()
    END,
    posted_at = CASE WHEN g.status = $5::text THEN g.posted_at END,
    post_outcome = CASE WHEN g.status = $5::text THEN g.post_outcome END
WHERE deployment_id = $1 AND name = $2
RETURNING ` + gateResultColumns

const insertGateEventSQL = `
INSERT INTO deployment_events (deployment_id, app_id, type, message, data)
SELECT d.id, d.app_id, 'gate', $2, $3::jsonb FROM deployments d WHERE d.id = $1`

const selectGateResultsSQL = `
SELECT ` + gateResultColumns + `
FROM gate_results
WHERE deployment_id = $1
ORDER BY id`

const selectGateResultsForSQL = `
SELECT ` + gateResultColumns + `
FROM gate_results
WHERE deployment_id = ANY($1::bigint[])
ORDER BY deployment_id, id`

const ownedByLaterDeploymentSQL = `
EXISTS (
    SELECT 1
    FROM deployments od
    JOIN apps oa ON oa.id = od.app_id
    JOIN apps la ON la.name = oa.name
    JOIN deployments ld ON ld.app_id = la.id AND ld.commit_sha = od.commit_sha AND ld.id > od.id
    JOIN gate_results lr ON lr.deployment_id = ld.id AND lr.phase = r.phase AND lr.name = r.name
    WHERE od.id = r.deployment_id
)`

const settleGateResultsSQL = `
UPDATE gate_results SET status = 'not_evaluated', finished_at = now(), posted_at = NULL, post_outcome = NULL`

const settleGatesSQL = settleGateResultsSQL + `
WHERE deployment_id = ANY($1::bigint[]) AND status = 'pending'`

const lockDeploymentStateSQL = `SELECT state FROM deployments WHERE id = $1 FOR SHARE`

const settleEndedGatesSQL = settleGateResultsSQL + `
WHERE status = 'pending'
  AND deployment_id IN (
    SELECT id FROM deployments
    WHERE state IN ` + settlingStatesSQL + ` AND finished_at > now() - $1::interval
  )`

const settlingStatesSQL = `('failed', 'cancelled', 'superseded', 'skipped')`

const unpostedSQL = `
AND r.posted_at IS NULL
AND NOT ` + ownedByLaterDeploymentSQL

const unsettledGateSQL = `
r.status IN ('pending', 'not_evaluated')` + unpostedSQL

const unpostedVerdictSQL = `
r.status IN ('passed', 'failed', 'skipped')` + unpostedSQL

const endedWithUnpostedGatesSQL = `SELECT` + deploymentColumns + deploymentTables + `
WHERE d.state IN ('succeeded', 'failed', 'cancelled', 'superseded', 'skipped')
  AND d.finished_at > now() - $1::interval
  AND a.name = ANY($3::text[])
  AND (
    d.id IN (SELECT r.deployment_id FROM gate_results r WHERE ` + unpostedVerdictSQL + `)
    OR (d.state IN ` + settlingStatesSQL + ` AND d.id IN (SELECT r.deployment_id FROM gate_results r WHERE ` + unsettledGateSQL + `))
  )
ORDER BY d.finished_at DESC, d.id DESC
LIMIT $2`

const selectUnpostedGatesSQL = `
SELECT ` + gateResultColumns + `
FROM gate_results r
WHERE r.deployment_id = ANY($1::bigint[])
  AND (
    (` + unpostedVerdictSQL + `)
    OR (r.deployment_id IN (SELECT id FROM deployments WHERE state IN ` + settlingStatesSQL + `) AND ` + unsettledGateSQL + `)
  )
ORDER BY r.deployment_id, r.id`

const markGatePostedSQL = `
UPDATE gate_results SET posted_at = now(), post_outcome = $4
WHERE deployment_id = $1 AND name = $2 AND status = $3 AND posted_at IS NULL`

type gateEventData struct {
	Gate   string          `json:"gate"`
	Type   string          `json:"type"`
	Phase  core.GatePhase  `json:"phase"`
	Status core.GateStatus `json:"status"`
}

func (s *Store) RecordGateResult(ctx context.Context, r core.GateResult, leaseHolder string) (core.GateResult, bool, error) {
	evidence, err := validateGateResult(r)
	if err != nil {
		return core.GateResult{}, false, fmt.Errorf("record gate result: %w", err)
	}
	r.Message = core.CleanGateMessage(r.Message)

	var (
		stored  core.GateResult
		changed bool
	)
	err = s.InTx(ctx, func(tx *Store) error {
		if err := tx.holdLease(ctx, r.DeploymentID, leaseHolder); err != nil {
			return err
		}
		ended, err := tx.deploymentEnded(ctx, r.DeploymentID)
		if err != nil {
			return err
		}
		if ended && r.Status == core.GatePending {
			r.Status = core.GateNotEvaluated
		}
		var upsertErr error
		stored, changed, upsertErr = tx.upsertGateResult(ctx, r, evidence)
		if upsertErr != nil || !changed {
			return upsertErr
		}
		return tx.recordGateEvent(ctx, stored)
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == foreignKeyViolation {
		return core.GateResult{}, false, fmt.Errorf("record gate %s: deployment %d: %w", r.Name, r.DeploymentID, core.ErrNotFound)
	}
	if err != nil {
		return core.GateResult{}, false, fmt.Errorf("record gate %s for deployment %d: %w", r.Name, r.DeploymentID, err)
	}
	return stored, changed, nil
}

func (s *Store) recordGateEvent(ctx context.Context, r core.GateResult) error {
	data, err := json.Marshal(gateEventData{Gate: r.Name, Type: r.Type, Phase: r.Phase, Status: r.Status})
	if err != nil {
		return fmt.Errorf("encode gate event: %w", err)
	}
	if _, err := s.db.Exec(ctx, insertGateEventSQL, r.DeploymentID, r.Name+" "+string(r.Status), string(data)); err != nil {
		return fmt.Errorf("record gate event: %w", err)
	}
	return nil
}

func (s *Store) deploymentEnded(ctx context.Context, id core.DeploymentID) (bool, error) {
	var state core.State
	err := s.db.QueryRow(ctx, lockDeploymentStateSQL, id).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("deployment %d: %w", id, core.ErrNotFound)
	}
	if err != nil {
		return false, fmt.Errorf("lock deployment %d: %w", id, err)
	}
	return state.SettlesGates(), nil
}

func (s *Store) upsertGateResult(ctx context.Context, r core.GateResult, evidence json.RawMessage) (core.GateResult, bool, error) {
	args := []any{r.DeploymentID, r.Name, r.Type, r.Phase, r.Status, r.Message, string(evidence), r.FailureClass}
	inserted, err := scanGateResult(s.db.QueryRow(ctx, insertGateResultSQL, args...))
	if err == nil {
		return inserted, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return core.GateResult{}, false, fmt.Errorf("insert: %w", err)
	}
	var previous core.GateStatus
	if err := s.db.QueryRow(ctx, lockGateResultSQL, r.DeploymentID, r.Name).Scan(&previous); err != nil {
		return core.GateResult{}, false, fmt.Errorf("lock: %w", err)
	}
	if err := s.checkReportAgrees(ctx, r); err != nil {
		return core.GateResult{}, false, err
	}
	updated, err := scanGateResult(s.db.QueryRow(ctx, updateGateResultSQL, args...))
	if err != nil {
		return core.GateResult{}, false, fmt.Errorf("update: %w", err)
	}
	return updated, previous != updated.Status, nil
}

func (s *Store) ListGateResults(ctx context.Context, id core.DeploymentID) ([]core.GateResult, error) {
	results, err := s.queryGateResults(ctx, selectGateResultsSQL, id)
	if err != nil {
		return nil, fmt.Errorf("list gate results for deployment %d: %w", id, err)
	}
	return results, nil
}

func (s *Store) ListGateResultsFor(ctx context.Context, ids []core.DeploymentID) (map[core.DeploymentID][]core.GateResult, error) {
	if len(ids) == 0 {
		return map[core.DeploymentID][]core.GateResult{}, nil
	}
	results, err := s.queryGateResults(ctx, selectGateResultsForSQL, ids)
	if err != nil {
		return nil, fmt.Errorf("list gate results: %w", err)
	}
	return byDeployment(results), nil
}

func (s *Store) SettleEndedGates(ctx context.Context, within time.Duration) (int64, error) {
	tag, err := s.db.Exec(ctx, settleEndedGatesSQL, within)
	if err != nil {
		return 0, fmt.Errorf("settle pending gates of ended deployments: %w", err)
	}
	return tag.RowsAffected(), nil
}

func (s *Store) EndedWithUnpostedGates(ctx context.Context, apps []string, within time.Duration, limit int) ([]core.PendingGates, error) {
	deployments, err := s.queryDeployments(ctx, endedWithUnpostedGatesSQL, within, limit, apps)
	if err != nil {
		return nil, fmt.Errorf("ended deployments with unposted gates: %w", err)
	}
	ids := make([]core.DeploymentID, len(deployments))
	for i, d := range deployments {
		ids[i] = d.ID
	}
	results, err := s.queryGateResults(ctx, selectUnpostedGatesSQL, ids)
	if err != nil {
		return nil, fmt.Errorf("unposted gates of ended deployments: %w", err)
	}
	unposted := byDeployment(results)
	out := make([]core.PendingGates, 0, len(deployments))
	for _, d := range deployments {
		if len(unposted[d.ID]) > 0 {
			out = append(out, core.PendingGates{Deployment: d, Results: unposted[d.ID]})
		}
	}
	return out, nil
}

func (s *Store) MarkGatePosted(ctx context.Context, id core.DeploymentID, gate string, status core.GateStatus, outcome core.GatePostOutcome) error {
	if _, err := s.db.Exec(ctx, markGatePostedSQL, id, gate, status, outcome); err != nil {
		return fmt.Errorf("mark gate %s of deployment %d posted: %w", gate, id, err)
	}
	return nil
}

func (s *Store) settleGates(ctx context.Context, ids []core.DeploymentID) error {
	if _, err := s.db.Exec(ctx, settleGatesSQL, ids); err != nil {
		return fmt.Errorf("settle pending gates: %w", err)
	}
	return nil
}

func validateGateResult(r core.GateResult) (json.RawMessage, error) {
	var errs []error
	if r.DeploymentID <= 0 {
		errs = append(errs, fmt.Errorf("invalid deployment id %d", r.DeploymentID))
	}
	if strings.TrimSpace(r.Name) == "" {
		errs = append(errs, errors.New("gate name is empty"))
	}
	if strings.TrimSpace(r.Type) == "" {
		errs = append(errs, errors.New("gate type is empty"))
	}
	if !r.Phase.Valid() {
		errs = append(errs, fmt.Errorf("unknown gate phase %q", r.Phase))
	}
	if !r.Status.Valid() {
		errs = append(errs, fmt.Errorf("unknown gate status %q", r.Status))
	}
	if err := core.ValidateGateEvidence(r.Evidence); err != nil {
		errs = append(errs, err)
	}
	if r.FailureClass != "" && (r.FailureClass != core.FailureConfiguration || r.Status != core.GateFailed) {
		errs = append(errs, fmt.Errorf("gate failure class %q on a %s gate; only a failed gate may be failed as %s", r.FailureClass, r.Status, core.FailureConfiguration))
	}
	evidence := r.Evidence
	if len(evidence) == 0 {
		evidence = json.RawMessage(`{}`)
	}
	return evidence, errors.Join(errs...)
}

func (s *Store) queryGateResults(ctx context.Context, sql string, args ...any) ([]core.GateResult, error) {
	rows, err := s.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (core.GateResult, error) {
		return scanGateResult(row)
	})
}

func byDeployment(results []core.GateResult) map[core.DeploymentID][]core.GateResult {
	out := map[core.DeploymentID][]core.GateResult{}
	for _, r := range results {
		out[r.DeploymentID] = append(out[r.DeploymentID], r)
	}
	return out
}

func scanGateResult(row pgx.Row) (core.GateResult, error) {
	var (
		r        core.GateResult
		evidence []byte
	)
	if err := row.Scan(
		&r.DeploymentID, &r.Name, &r.Type, &r.Phase, &r.Status, &r.Message, &evidence, &r.FailureClass,
		&r.StartedAt, &r.FinishedAt, &r.UpdatedAt,
	); err != nil {
		return core.GateResult{}, err
	}
	r.Evidence = json.RawMessage(evidence)
	return r, nil
}
