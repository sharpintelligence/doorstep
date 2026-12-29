package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const insertDeploymentSQL = `
INSERT INTO deployments (
    app_id, kind, state, source, requested_by,
    source_repository, commit_sha, image_repository, image_tag,
    image_digest, images_digest, images, previous_digest, pin_commit_sha,
    parent_id, rollback_of_id, failure_reason,
    migration, migration_reason,
    change_subject, change_pull_number, change_pull_title
) VALUES (
    $1, $2, $3, $4, $5,
    $6, $7, $8, $9,
    CASE WHEN $11::jsonb IS NULL THEN NULLIF($10::text, '') END, CASE WHEN $11::jsonb IS NOT NULL THEN $10::text END, $11::jsonb, NULLIF($12, ''), NULLIF($13, ''),
    $14, $15, $16,
    $17, $18,
    $19, NULLIF($20, 0), $21
)
RETURNING id`

const systemActor = "doorstep"

const insertQueueEntrySQL = `
INSERT INTO queue_entries (deployment_id, app_id, priority) VALUES ($1, $2, $3)`

const insertEventSQL = `
INSERT INTO deployment_events (deployment_id, app_id, type, from_state, to_state, actor, message, data)
VALUES ($1, $2, $3, NULLIF($4::text, ''), NULLIF($5::text, ''), $6, $7, $8::jsonb)`

const deploymentColumns = `
    d.id, d.number, a.name, a.environment, d.kind, d.state, d.source, d.requested_by,
    d.source_repository, d.commit_sha,
    d.change_subject, COALESCE(d.change_pull_number, 0), d.change_pull_title,
    d.image_repository, d.image_tag,
    COALESCE(d.image_digest, d.images_digest, ''), COALESCE(d.previous_digest, ''), COALESCE(d.pin_commit_sha, ''), d.images,
    COALESCE(d.gitops_repository, ''), COALESCE(d.argocd_revision, ''), COALESCE(d.content_version, ''),
    d.parent_id, d.rollback_of_id, d.superseded_by_id,
    COALESCE((SELECT r.number FROM deployments r WHERE r.id = d.parent_id), 0),
    COALESCE((SELECT r.number FROM deployments r WHERE r.id = d.rollback_of_id), 0),
    COALESCE((SELECT r.number FROM deployments r WHERE r.id = d.superseded_by_id), 0),
    d.failure_reason,
    d.migration, d.migration_reason,
    CASE WHEN d.state = 'skipped' THEN COALESCE((
        SELECT e.message FROM deployment_events e
        WHERE e.deployment_id = d.id AND e.type = 'transition' AND e.to_state = 'skipped'
        ORDER BY e.id DESC
        LIMIT 1
    ), '') ELSE '' END,
    d.created_at, d.updated_at, d.started_at, d.finished_at`

const deploymentTables = `
FROM deployments d
JOIN apps a ON a.id = d.app_id`

const selectDeploymentSQL = `
SELECT` + deploymentColumns + deploymentTables + `
WHERE d.id = $1`

const selectDeploymentByNumberSQL = `
SELECT` + deploymentColumns + deploymentTables + `
WHERE a.name = $1 AND a.environment = $2 AND d.number = $3`

func deploymentFields(d *core.Deployment) []any {
	return []any{
		&d.ID, &d.Number, &d.Target.App, &d.Target.Environment, &d.Kind, &d.State, &d.Source, &d.RequestedBy,
		&d.Commit.Repository, &d.Commit.SHA,
		&d.Change.Subject, &d.Change.PullNumber, &d.Change.PullTitle,
		&d.Image.Repository, &d.Image.Tag,
		&d.Digest, &d.PreviousDigest, &d.PinCommitSHA, &d.Images,
		&d.GitOpsRepository, &d.ArgoCDRevision, &d.ContentVersion,
		&d.ParentID, &d.RollbackOfID, &d.SupersededByID,
		&d.ParentNumber, &d.RollbackOfNumber, &d.SupersededByNumber,
		&d.FailureReason,
		&d.Migration, &d.MigrationReason,
		&d.SkipReason,
		&d.CreatedAt, &d.UpdatedAt, &d.StartedAt, &d.FinishedAt,
	}
}

func imagesJSON(images core.ImageSet) any {
	if len(images) == 0 {
		return nil
	}
	return images
}

type event struct {
	deploymentID core.DeploymentID
	appID        AppID
	typ          core.EventType
	from, to     core.State
	actor        string
	message      string
	data         []byte
}

func (s *Store) insertEvent(ctx context.Context, e event) error {
	data := e.data
	if len(data) == 0 {
		data = []byte("{}")
	}
	_, err := s.db.Exec(ctx, insertEventSQL, e.deploymentID, e.appID, e.typ, e.from, e.to, e.actor, e.message, string(data))
	if err != nil {
		return fmt.Errorf("record deployment %d %s event: %w", e.deploymentID, e.typ, err)
	}
	return nil
}

func scanDeployment(row pgx.Row) (core.Deployment, error) {
	var d core.Deployment
	err := row.Scan(deploymentFields(&d)...)
	return d, err
}

func (s *Store) queryDeployments(ctx context.Context, sql string, args ...any) ([]core.Deployment, error) {
	rows, err := s.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (core.Deployment, error) {
		return scanDeployment(row)
	})
}

func newDeployment(d core.Deployment) (core.Deployment, error) {
	if d.State == "" {
		d.State = core.StateQueued
	}
	if d.State != core.StateQueued {
		return core.Deployment{}, fmt.Errorf("new deployments start %s, got %s", core.StateQueued, d.State)
	}
	if d.SupersededByID != nil {
		return core.Deployment{}, errors.New("a new deployment cannot already be superseded")
	}
	if err := d.Validate(); err != nil {
		return core.Deployment{}, err
	}
	return d, nil
}

func (s *Store) CreateDeployment(ctx context.Context, d core.Deployment, priority int) (core.Deployment, error) {
	d, err := newDeployment(d)
	if err != nil {
		return core.Deployment{}, fmt.Errorf("create deployment: %w", err)
	}

	var created core.Deployment
	err = s.InTx(ctx, func(tx *Store) error {
		id, appID, err := tx.insertDeployment(ctx, d)
		if err != nil {
			return err
		}
		if _, err := tx.db.Exec(ctx, insertQueueEntrySQL, id, appID, priority); err != nil {
			return fmt.Errorf("enqueue deployment %d: %w", id, err)
		}
		created, err = tx.GetDeployment(ctx, id)
		return err
	})
	if err != nil {
		return core.Deployment{}, fmt.Errorf("create deployment for %s: %w", d.Target, err)
	}
	return created, nil
}

func (s *Store) CreateSkippedDeployment(ctx context.Context, d core.Deployment, reason string) (core.Deployment, error) {
	d, err := newDeployment(d)
	if err != nil {
		return core.Deployment{}, fmt.Errorf("create skipped deployment: %w", err)
	}
	reason = core.CleanSkipReason(reason)
	if reason == "" {
		return core.Deployment{}, errors.New("create skipped deployment: a reason is required")
	}
	var skipped core.Deployment
	err = s.InTx(ctx, func(tx *Store) error {
		id, _, err := tx.insertDeployment(ctx, d)
		if err != nil {
			return err
		}
		skipped, err = tx.TransitionDeployment(ctx, Transition{
			ID:      id,
			From:    core.StateQueued,
			To:      core.StateSkipped,
			Actor:   systemActor,
			Message: reason,
		})
		return err
	})
	if err != nil {
		return core.Deployment{}, fmt.Errorf("create skipped deployment for %s: %w", d.Target, err)
	}
	return skipped, nil
}

func (s *Store) insertDeployment(ctx context.Context, d core.Deployment) (core.DeploymentID, AppID, error) {
	appID, err := s.EnsureApp(ctx, d.Target)
	if err != nil {
		return 0, 0, err
	}
	if err := s.lockApp(ctx, appID); err != nil {
		return 0, 0, err
	}
	var id core.DeploymentID
	err = s.db.QueryRow(ctx, insertDeploymentSQL,
		appID, d.Kind, d.State, d.Source, d.RequestedBy,
		d.Commit.Repository, d.Commit.SHA, d.Image.Repository, d.Image.Tag,
		d.Digest, imagesJSON(d.Images), d.PreviousDigest, d.PinCommitSHA,
		d.ParentID, d.RollbackOfID, d.FailureReason,
		d.Migration, d.MigrationReason,
		d.Change.Subject, d.Change.PullNumber, d.Change.PullTitle,
	).Scan(&id)
	if err != nil {
		return 0, 0, fmt.Errorf("insert deployment: %w", err)
	}
	err = s.insertEvent(ctx, event{
		deploymentID: id,
		appID:        appID,
		typ:          core.EventTransition,
		to:           d.State,
		actor:        d.RequestedBy,
		message:      "queued from " + string(d.Source),
	})
	if err != nil {
		return 0, 0, err
	}
	return id, appID, nil
}

func (s *Store) GetDeployment(ctx context.Context, id core.DeploymentID) (core.Deployment, error) {
	d, err := scanDeployment(s.db.QueryRow(ctx, selectDeploymentSQL, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return core.Deployment{}, fmt.Errorf("deployment %d: %w", id, core.ErrNotFound)
	}
	if err != nil {
		return core.Deployment{}, fmt.Errorf("get deployment %d: %w", id, err)
	}
	return d, nil
}

func (s *Store) GetDeploymentByNumber(ctx context.Context, t core.Target, number core.DeploymentNumber) (core.Deployment, error) {
	d, err := scanDeployment(s.db.QueryRow(ctx, selectDeploymentByNumberSQL, t.App, t.Environment, number))
	if errors.Is(err, pgx.ErrNoRows) {
		return core.Deployment{}, fmt.Errorf("deployment %s of %s: %w", number.Ref(), t, core.ErrNotFound)
	}
	if err != nil {
		return core.Deployment{}, fmt.Errorf("get deployment %s of %s: %w", number.Ref(), t, err)
	}
	return d, nil
}
