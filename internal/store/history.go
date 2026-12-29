package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const (
	DefaultPageSize  = 50
	MaxPageSize      = 200
	MaxHistoryEvents = 500
)

type DeploymentFilter struct {
	App         string
	Environment string
	States      []core.State
	Kinds       []core.Kind
	CommitSHA   string
	Digest      core.Digest
	Version     core.Digest
	Before      core.DeploymentID
	Limit       int
}

type SuccessFilter struct {
	Exclude      core.Version
	CommitBlocks bool
	Images       []string
}

type DeploymentPage struct {
	Items []core.Deployment
	Next  core.DeploymentID
}

type DeploymentHistory struct {
	Deployment      core.Deployment
	Events          []core.Event
	EventsTruncated bool
	Gates           []core.GateResult
	Rollbacks       []core.Deployment
	Retries         []core.Deployment
}

const listDeploymentsSQL = `SELECT` + deploymentColumns + deploymentTables + `
WHERE ($1::text = '' OR a.name = $1)
  AND ($2::text = '' OR a.environment = $2)
  AND (cardinality($3::text[]) = 0 OR d.state = ANY($3))
  AND (cardinality($4::text[]) = 0 OR d.kind = ANY($4))
  AND ($5::text = '' OR d.commit_sha = $5)
  AND ($6::text = '' OR d.image_digest = $6 OR d.images_digest = $6 OR d.images @> jsonb_build_array(jsonb_build_object('digest', $6::text)))
  AND ($7::text = '' OR COALESCE(d.image_digest, d.images_digest) = $7)
  AND ($8::bigint = 0 OR d.id < $8)
ORDER BY d.id DESC
LIMIT $9`

const selectEventsSQL = `
SELECT id, type, COALESCE(from_state, ''), COALESCE(to_state, ''), actor, message, data, occurred_at
FROM deployment_events
WHERE deployment_id = $1
ORDER BY id DESC
LIMIT $2`

const selectTimeInStateSQL = `
SELECT (EXTRACT(EPOCH FROM now() - occurred_at) * 1000000)::bigint
FROM deployment_events
WHERE deployment_id = $1 AND type = 'transition' AND to_state = $2
ORDER BY id DESC
LIMIT 1`

const selectRelatedDeploymentsSQL = `SELECT` + deploymentColumns + deploymentTables + `
WHERE d.rollback_of_id = $1 OR d.parent_id = $1
ORDER BY d.id DESC`

const lastSuccessfulDeploymentSQL = `SELECT` + deploymentColumns + deploymentTables + `
WHERE a.name = $1
  AND a.environment = $2
  AND d.state = 'succeeded'
  AND d.finished_at IS NOT NULL
  AND COALESCE(d.image_digest, d.images_digest) IS NOT NULL
  AND ($3::text = '' OR COALESCE(d.image_digest, d.images_digest) IS DISTINCT FROM $3 OR ($4::text <> '' AND d.commit_sha IS DISTINCT FROM $4))
  AND COALESCE((SELECT array_agg(i->>'repository' ORDER BY i->>'repository' COLLATE "C") FROM jsonb_array_elements(d.images) i), '{}') = $6::text[]
  AND NOT EXISTS (
      SELECT 1 FROM blocks b
      WHERE b.app_id = d.app_id AND b.cleared_at IS NULL
        AND (b.digest = d.image_digest OR b.digest = d.images_digest
             OR d.images @> jsonb_build_array(jsonb_build_object('digest', b.digest))
             OR ($5::boolean AND b.commit_sha = d.commit_sha))
  )
ORDER BY d.finished_at DESC, d.id DESC
LIMIT 1`

const lastSuccessfulPromotionSQL = `SELECT` + deploymentColumns + deploymentTables + `
WHERE a.name = $1
  AND a.environment = $2
  AND d.state = 'succeeded'
  AND d.finished_at IS NOT NULL
  AND d.image_repository = ''
  AND d.image_digest IS NULL
  AND d.pin_commit_sha IS NOT NULL
  AND d.commit_sha <> $4
  AND ($3::text = '' OR d.content_version IS DISTINCT FROM $3)
  AND NOT EXISTS (
      SELECT 1 FROM blocks b
      WHERE b.app_id = d.app_id AND b.commit_sha = d.commit_sha AND b.digest IS NULL AND b.cleared_at IS NULL
  )
ORDER BY d.finished_at DESC, d.id DESC
LIMIT 1`

const failedPinsSQL = `
WITH latest AS (
    SELECT DISTINCT ON (e.app_id) e.deployment_id
    FROM deployment_events e
    JOIN apps a ON a.id = e.app_id
    JOIN unnest($1::text[], $2::text[]) AS p (name, environment)
        ON a.name = p.name AND a.environment = p.environment
    WHERE e.type = 'transition' AND e.to_state = 'syncing'
    ORDER BY e.app_id, e.id DESC
)
SELECT` + deploymentColumns + deploymentTables + `
WHERE d.id IN (SELECT deployment_id FROM latest)
  AND d.state IN ('failed', 'cancelled')
ORDER BY d.finished_at DESC NULLS LAST, d.id DESC`

const currentDeploymentSQL = `SELECT` + deploymentColumns + deploymentTables + `
WHERE a.name = $1
  AND a.environment = $2
  AND (
      d.state = ANY($3::text[])
      OR d.state = 'succeeded'
      OR (d.state IN ('failed', 'cancelled') AND d.pin_commit_sha IS NOT NULL)
  )
ORDER BY COALESCE(d.started_at, d.created_at) DESC, d.id DESC
LIMIT 1`

const currentDeploymentsSQL = `SELECT` + deploymentColumns + `
FROM apps a
CROSS JOIN LATERAL (
    SELECT * FROM deployments c
    WHERE c.app_id = a.id
      AND (
          c.state = ANY($1::text[])
          OR c.state = 'succeeded'
          OR (c.state IN ('failed', 'cancelled') AND c.pin_commit_sha IS NOT NULL)
      )
    ORDER BY COALESCE(c.started_at, c.created_at) DESC, c.id DESC
    LIMIT 1
) d
ORDER BY a.name, a.environment`

const latestDeploymentsSQL = `SELECT` + deploymentColumns + `
FROM apps a
CROSS JOIN LATERAL (
    SELECT * FROM deployments l
    WHERE l.app_id = a.id
    ORDER BY l.id DESC
    LIMIT 1
) d
ORDER BY a.name, a.environment`

const countFailedByTargetSinceSQL = `SELECT a.name, a.environment, f.n
FROM (
    SELECT app_id, count(*) AS n FROM deployments
    WHERE state = 'failed' AND finished_at >= $1
    GROUP BY app_id
) f
JOIN apps a ON a.id = f.app_id`

func (f DeploymentFilter) validate() error {
	var errs []error
	for _, s := range f.States {
		if !s.Valid() {
			errs = append(errs, fmt.Errorf("%w: %q", core.ErrUnknownState, s))
		}
	}
	for _, k := range f.Kinds {
		if !k.Valid() {
			errs = append(errs, fmt.Errorf("unknown deployment kind %q", k))
		}
	}
	if f.CommitSHA != "" {
		errs = append(errs, core.ValidateCommitSHA(f.CommitSHA))
	}
	if f.Digest != "" {
		errs = append(errs, f.Digest.Validate())
	}
	if f.Version != "" {
		errs = append(errs, f.Version.Validate())
	}
	if f.Before < 0 {
		errs = append(errs, fmt.Errorf("cursor must not be negative, got %d", f.Before))
	}
	return errors.Join(errs...)
}

func pageSize(limit int) int {
	if limit <= 0 {
		return DefaultPageSize
	}
	return min(limit, MaxPageSize)
}

func (s *Store) ListDeployments(ctx context.Context, f DeploymentFilter) (DeploymentPage, error) {
	if err := f.validate(); err != nil {
		return DeploymentPage{}, fmt.Errorf("list deployments: %w", err)
	}
	limit := pageSize(f.Limit)
	states := make([]string, 0, len(f.States))
	for _, st := range f.States {
		states = append(states, string(st))
	}
	kinds := make([]string, 0, len(f.Kinds))
	for _, k := range f.Kinds {
		kinds = append(kinds, string(k))
	}

	items, err := s.queryDeployments(ctx, listDeploymentsSQL,
		f.App, f.Environment, states, kinds, f.CommitSHA, f.Digest, f.Version, f.Before, limit+1)
	if err != nil {
		return DeploymentPage{}, fmt.Errorf("list deployments: %w", err)
	}
	page := DeploymentPage{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		page.Next = page.Items[limit-1].ID
	}
	return page, nil
}

func (s *Store) GetDeploymentHistory(ctx context.Context, id core.DeploymentID) (DeploymentHistory, error) {
	if s.pool == nil {
		return s.readHistory(ctx, id)
	}
	var h DeploymentHistory
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		h, err = (&Store{db: tx}).readHistory(ctx, id)
		return err
	})
	if err != nil {
		return DeploymentHistory{}, err
	}
	return h, nil
}

func (s *Store) readHistory(ctx context.Context, id core.DeploymentID) (DeploymentHistory, error) {
	d, err := s.GetDeployment(ctx, id)
	if err != nil {
		return DeploymentHistory{}, err
	}
	h := DeploymentHistory{Deployment: d}

	h.Events, err = s.events(ctx, d, MaxHistoryEvents+1)
	if err != nil {
		return DeploymentHistory{}, err
	}
	if len(h.Events) > MaxHistoryEvents {
		h.Events = h.Events[:MaxHistoryEvents]
		h.EventsTruncated = true
	}
	slices.Reverse(h.Events)

	h.Gates, err = s.gateResults(ctx, id)
	if err != nil {
		return DeploymentHistory{}, err
	}

	related, err := s.queryDeployments(ctx, selectRelatedDeploymentsSQL, id)
	if err != nil {
		return DeploymentHistory{}, fmt.Errorf("list deployments related to %d: %w", id, err)
	}
	for _, r := range related {
		if r.RollbackOfID != nil && *r.RollbackOfID == id {
			h.Rollbacks = append(h.Rollbacks, r)
		}
		if r.ParentID != nil && *r.ParentID == id {
			h.Retries = append(h.Retries, r)
		}
	}
	return h, nil
}

func (s *Store) events(ctx context.Context, d core.Deployment, limit int) ([]core.Event, error) {
	rows, err := s.db.Query(ctx, selectEventsSQL, d.ID, limit)
	if err != nil {
		return nil, fmt.Errorf("list deployment %d events: %w", d.ID, err)
	}
	events, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (core.Event, error) {
		e := core.Event{DeploymentID: d.ID, Target: d.Target}
		err := row.Scan(&e.ID, &e.Type, &e.From, &e.To, &e.Actor, &e.Message, &e.Data, &e.OccurredAt)
		return e, err
	})
	if err != nil {
		return nil, fmt.Errorf("list deployment %d events: %w", d.ID, err)
	}
	return events, nil
}

func (s *Store) gateResults(ctx context.Context, id core.DeploymentID) ([]core.GateResult, error) {
	gates, err := s.ListGateResults(ctx, id)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(gates, func(a, b core.GateResult) int { return strings.Compare(a.Name, b.Name) })
	return gates, nil
}

func (s *Store) LastSuccessfulDeployment(ctx context.Context, t core.Target, f SuccessFilter) (core.Deployment, error) {
	if err := errors.Join(t.Validate(), f.Exclude.Validate()); err != nil {
		return core.Deployment{}, fmt.Errorf("last successful deployment: %w", err)
	}
	d, err := scanDeployment(s.db.QueryRow(ctx, lastSuccessfulDeploymentSQL, t.App, t.Environment, f.Exclude.Digest, f.Exclude.CommitSHA, f.CommitBlocks, sortedImages(f.Images)))
	if errors.Is(err, pgx.ErrNoRows) {
		return core.Deployment{}, fmt.Errorf("last successful deployment of %s: %w", t, core.ErrNotFound)
	}
	if err != nil {
		return core.Deployment{}, fmt.Errorf("last successful deployment of %s: %w", t, err)
	}
	return d, nil
}

func sortedImages(repositories []string) []string {
	sorted := append([]string{}, repositories...)
	slices.Sort(sorted)
	return sorted
}

func (s *Store) LastSuccessfulPromotion(ctx context.Context, t core.Target, exclude core.Deployment) (core.Deployment, error) {
	if err := t.Validate(); err != nil {
		return core.Deployment{}, fmt.Errorf("last successful promotion: %w", err)
	}
	d, err := scanDeployment(s.db.QueryRow(ctx, lastSuccessfulPromotionSQL, t.App, t.Environment, exclude.ContentVersion, exclude.Commit.SHA))
	if errors.Is(err, pgx.ErrNoRows) {
		return core.Deployment{}, fmt.Errorf("last successful promotion of %s: %w", t, core.ErrNotFound)
	}
	if err != nil {
		return core.Deployment{}, fmt.Errorf("last successful promotion of %s: %w", t, err)
	}
	return d, nil
}

func (s *Store) FailedPins(ctx context.Context, targets []core.Target) ([]core.Deployment, error) {
	names := make([]string, 0, len(targets))
	environments := make([]string, 0, len(targets))
	for _, t := range targets {
		names = append(names, t.App)
		environments = append(environments, t.Environment)
	}
	items, err := s.queryDeployments(ctx, failedPinsSQL, names, environments)
	if err != nil {
		return nil, fmt.Errorf("failed pins: %w", err)
	}
	return items, nil
}

func (s *Store) CurrentDeployment(ctx context.Context, t core.Target) (core.Deployment, error) {
	if err := t.Validate(); err != nil {
		return core.Deployment{}, fmt.Errorf("current deployment: %w", err)
	}
	d, err := scanDeployment(s.db.QueryRow(ctx, currentDeploymentSQL, t.App, t.Environment, core.ActiveStates()))
	if errors.Is(err, pgx.ErrNoRows) {
		return core.Deployment{}, fmt.Errorf("current deployment of %s: %w", t, core.ErrNotFound)
	}
	if err != nil {
		return core.Deployment{}, fmt.Errorf("current deployment of %s: %w", t, err)
	}
	return d, nil
}

func (s *Store) CurrentDeployments(ctx context.Context) ([]core.Deployment, error) {
	items, err := s.queryDeployments(ctx, currentDeploymentsSQL, core.ActiveStates())
	if err != nil {
		return nil, fmt.Errorf("current deployments: %w", err)
	}
	return items, nil
}

func (s *Store) LatestDeployments(ctx context.Context) ([]core.Deployment, error) {
	items, err := s.queryDeployments(ctx, latestDeploymentsSQL)
	if err != nil {
		return nil, fmt.Errorf("latest deployments: %w", err)
	}
	return items, nil
}

func (s *Store) CountFailedByTargetSince(ctx context.Context, since time.Time) (map[core.Target]int, error) {
	rows, err := s.db.Query(ctx, countFailedByTargetSinceSQL, since)
	if err != nil {
		return nil, fmt.Errorf("count failed deployments: %w", err)
	}
	defer rows.Close()

	counts := make(map[core.Target]int)
	for rows.Next() {
		var target core.Target
		var n int
		if err := rows.Scan(&target.App, &target.Environment, &n); err != nil {
			return nil, fmt.Errorf("scan failed deployment count: %w", err)
		}
		counts[target] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("count failed deployments: %w", err)
	}
	return counts, nil
}

func (s *Store) TimeInState(ctx context.Context, id core.DeploymentID, state core.State) (time.Duration, error) {
	var micros int64
	err := s.db.QueryRow(ctx, selectTimeInStateSQL, id, state).Scan(&micros)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("deployment %d never entered %s: %w", id, state, core.ErrNotFound)
	}
	if err != nil {
		return 0, fmt.Errorf("read how long deployment %d has been %s: %w", id, state, err)
	}
	return time.Duration(micros) * time.Microsecond, nil
}

const MaxMigrationsBetween = 20

const migrationsBetweenSQL = `SELECT` + deploymentColumns + deploymentTables + `
WHERE a.name = $1
  AND a.environment = $2
  AND d.kind = 'deploy'
  AND d.migration
  AND d.commit_sha <> $3
  AND d.id > COALESCE((
      SELECT min(f.id) FROM deployments f
      WHERE f.app_id = d.app_id AND f.kind = 'deploy' AND f.commit_sha = $3
  ), 0)
  AND d.id <= $4
ORDER BY d.id
LIMIT $5`

const lastDeployCommitSQL = `
SELECT d.source_repository, d.commit_sha` + deploymentTables + `
WHERE a.name = $1
  AND a.environment = $2
  AND d.kind = 'deploy'
  AND d.state <> 'skipped'
ORDER BY d.id DESC
LIMIT 1`

const deployBaselineSQL = `
SELECT` + deploymentColumns + deploymentTables + `
WHERE a.name = $1
  AND a.environment = $2
  AND d.state = 'succeeded'
ORDER BY d.id DESC
LIMIT 1`

const MaxUnreleasedMigrations = 20

const unreleasedMigrationsSQL = `
SELECT d.number` + deploymentTables + `
WHERE a.name = $1
  AND a.environment = $2
  AND d.kind = 'deploy'
  AND d.migration
  AND d.state <> 'succeeded'
  AND d.pin_commit_sha IS NULL
  AND d.id > COALESCE((
      SELECT max(r.id) FROM deployments r
      WHERE r.app_id = d.app_id
        AND r.kind = 'deploy'
        AND (r.state = 'succeeded' OR r.pin_commit_sha IS NOT NULL)
  ), 0)
ORDER BY d.id
LIMIT $3`

func (s *Store) MigrationsBetween(ctx context.Context, t core.Target, to, current core.Deployment) ([]core.Deployment, error) {
	if err := t.Validate(); err != nil {
		return nil, fmt.Errorf("migrations between deployments: %w", err)
	}
	if err := core.ValidateCommitSHA(to.Commit.SHA); err != nil {
		return nil, fmt.Errorf("migrations between deployments: target: %w", err)
	}
	crossed, err := s.queryDeployments(ctx, migrationsBetweenSQL, t.App, t.Environment, to.Commit.SHA, current.ID, MaxMigrationsBetween)
	if err != nil {
		return nil, fmt.Errorf("migrations of %s between deployment %d and %d: %w", t, to.ID, current.ID, err)
	}
	return crossed, nil
}

func (s *Store) LastDeployCommit(ctx context.Context, t core.Target) (core.Commit, bool, error) {
	if err := t.Validate(); err != nil {
		return core.Commit{}, false, fmt.Errorf("last deploy commit: %w", err)
	}
	var c core.Commit
	err := s.db.QueryRow(ctx, lastDeployCommitSQL, t.App, t.Environment).Scan(&c.Repository, &c.SHA)
	if errors.Is(err, pgx.ErrNoRows) {
		return core.Commit{}, false, nil
	}
	if err != nil {
		return core.Commit{}, false, fmt.Errorf("last deploy commit of %s: %w", t, err)
	}
	return c, true, nil
}

func (s *Store) DeployBaseline(ctx context.Context, t core.Target) (core.Deployment, bool, error) {
	if err := t.Validate(); err != nil {
		return core.Deployment{}, false, fmt.Errorf("deploy baseline: %w", err)
	}
	d, err := scanDeployment(s.db.QueryRow(ctx, deployBaselineSQL, t.App, t.Environment))
	if errors.Is(err, pgx.ErrNoRows) {
		return core.Deployment{}, false, nil
	}
	if err != nil {
		return core.Deployment{}, false, fmt.Errorf("deploy baseline of %s: %w", t, err)
	}
	return d, true, nil
}

func (s *Store) UnreleasedMigrations(ctx context.Context, t core.Target) ([]core.DeploymentNumber, error) {
	if err := t.Validate(); err != nil {
		return nil, fmt.Errorf("unreleased migrations: %w", err)
	}
	rows, err := s.db.Query(ctx, unreleasedMigrationsSQL, t.App, t.Environment, MaxUnreleasedMigrations)
	if err != nil {
		return nil, fmt.Errorf("unreleased migrations of %s: %w", t, err)
	}
	numbers, err := pgx.CollectRows(rows, pgx.RowTo[core.DeploymentNumber])
	if err != nil {
		return nil, fmt.Errorf("unreleased migrations of %s: %w", t, err)
	}
	return numbers, nil
}

type RetryState struct {
	Retries     int
	Delay       time.Duration
	MaxAttempts int
	Unreachable int
}

const retryStateSQL = `
SELECT count(*)::int,
    COALESCE((array_agg((data->'retry'->>'delay_ms')::bigint ORDER BY id DESC))[1], 0),
    COALESCE((array_agg((data->'retry'->>'max_attempts')::int ORDER BY id DESC))[1], 0),
    (count(*) FILTER (WHERE data->>'sync_reason' = 'repository_unreachable'))::int
FROM deployment_events
WHERE deployment_id = $1
  AND type = 'transition'
  AND from_state = 'syncing'
  AND to_state = 'syncing'
  AND data ? 'retry'`

func (s *Store) RetryState(ctx context.Context, id core.DeploymentID) (RetryState, error) {
	var state RetryState
	var delayMS int64
	if err := s.db.QueryRow(ctx, retryStateSQL, id).Scan(&state.Retries, &delayMS, &state.MaxAttempts, &state.Unreachable); err != nil {
		return RetryState{}, fmt.Errorf("read the retries of deployment %d: %w", id, err)
	}
	state.Delay = time.Duration(max(delayMS, 0)) * time.Millisecond
	return state, nil
}

const (
	DefaultDiagnosisWindow = 7 * 24 * time.Hour
	MaxDiagnoses           = 50
)

type Diagnoses struct {
	Deployment []json.RawMessage
	Recent     []json.RawMessage
}

const diagnosesSQL = `
SELECT e.deployment_id = cur.id, e.data->'diagnosis'
FROM deployments cur
JOIN deployment_events e ON e.app_id = cur.app_id
JOIN deployments d ON d.id = e.deployment_id
WHERE cur.id = $1
  AND e.type = 'transition'
  AND jsonb_typeof(e.data->'diagnosis') = 'object'
  AND (
      e.deployment_id = cur.id
      OR (
          e.deployment_id < cur.id
          AND COALESCE(d.image_digest, d.images_digest) IS NOT NULL
          AND COALESCE(d.image_digest, d.images_digest) IS DISTINCT FROM COALESCE(cur.image_digest, cur.images_digest)
          AND e.occurred_at > now() - $2::interval
      )
  )
ORDER BY e.id DESC
LIMIT $3`

func (s *Store) Diagnoses(ctx context.Context, id core.DeploymentID, window time.Duration, limit int) (Diagnoses, error) {
	if window <= 0 {
		window = DefaultDiagnosisWindow
	}
	if limit <= 0 || limit > MaxDiagnoses {
		limit = MaxDiagnoses
	}
	rows, err := s.db.Query(ctx, diagnosesSQL, id, window, limit)
	if err != nil {
		return Diagnoses{}, fmt.Errorf("read diagnoses for deployment %d: %w", id, err)
	}
	type row struct {
		own       bool
		diagnosis json.RawMessage
	}
	found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var out row
		err := r.Scan(&out.own, &out.diagnosis)
		return out, err
	})
	if err != nil {
		return Diagnoses{}, fmt.Errorf("read diagnoses for deployment %d: %w", id, err)
	}
	slices.Reverse(found)
	var out Diagnoses
	for _, r := range found {
		if r.own {
			out.Deployment = append(out.Deployment, r.diagnosis)
		} else {
			out.Recent = append(out.Recent, r.diagnosis)
		}
	}
	return out, nil
}
