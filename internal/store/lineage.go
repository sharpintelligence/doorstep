package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const lineagePatchSQL = `image_digest = CASE WHEN $8::jsonb IS NULL THEN COALESCE(NULLIF($2::text, ''), image_digest) END,
    images_digest = CASE WHEN $8::jsonb IS NULL THEN images_digest ELSE $2::text END,
    images = COALESCE($8::jsonb, images),
    previous_digest = COALESCE(NULLIF($3::text, ''), previous_digest),
    gitops_repository = COALESCE(NULLIF($4::text, ''), gitops_repository),
    pin_commit_sha = COALESCE(NULLIF($5::text, ''), pin_commit_sha),
    argocd_revision = COALESCE(NULLIF($6::text, ''), argocd_revision),
    content_version = COALESCE(NULLIF($7::text, ''), content_version)`

const setLineageSQL = `
UPDATE deployments
SET ` + lineagePatchSQL + `
WHERE id = $1 AND state <> ALL($9::text[])
RETURNING app_id`

const lineageRecordedMessage = "lineage recorded"

var errEmptyLineage = errors.New("lineage patch sets no fields")

func (s *Store) SetLineage(ctx context.Context, id core.DeploymentID, l core.Lineage, actor, leaseHolder string) (core.Deployment, error) {
	if l.IsZero() {
		return core.Deployment{}, fmt.Errorf("set deployment %d lineage: %w", id, errEmptyLineage)
	}
	if err := l.Validate(); err != nil {
		return core.Deployment{}, fmt.Errorf("set deployment %d lineage: %w", id, err)
	}
	data, err := eventData(nil, l)
	if err != nil {
		return core.Deployment{}, fmt.Errorf("set deployment %d lineage: %w", id, err)
	}

	var updated core.Deployment
	err = s.InTx(ctx, func(tx *Store) error {
		if err := tx.holdLease(ctx, id, leaseHolder); err != nil {
			return err
		}
		var appID AppID
		err := tx.db.QueryRow(ctx, setLineageSQL,
			id, l.Digest, l.PreviousDigest, l.GitOpsRepository, l.PinCommitSHA, l.ArgoCDRevision, l.ContentVersion, imagesJSON(l.Images), core.TerminalStates(),
		).Scan(&appID)
		if errors.Is(err, pgx.ErrNoRows) {
			return tx.missedUpdate(ctx, id, func(current core.State) error {
				return fmt.Errorf("%w: deployment %d is %s, lineage of a finished deployment is final", core.ErrStateConflict, id, current)
			})
		}
		if err != nil {
			return fmt.Errorf("update deployment %d: %w", id, err)
		}
		err = tx.insertEvent(ctx, event{
			deploymentID: id,
			appID:        appID,
			typ:          core.EventNote,
			actor:        actor,
			message:      lineageRecordedMessage,
			data:         data,
		})
		if err != nil {
			return err
		}
		updated, err = tx.GetDeployment(ctx, id)
		return err
	})
	if err != nil {
		return core.Deployment{}, fmt.Errorf("set deployment %d lineage: %w", id, err)
	}
	return updated, nil
}

const (
	keyImageDigest      = "image_digest"
	keyPreviousDigest   = "previous_digest"
	keyGitOpsRepository = "gitops_repository"
	keyPinCommitSHA     = "pin_commit_sha"
	keyArgoCDRevision   = "argocd_revision"
	keyContentVersion   = "content_version"
	keyImagesDigest     = "images_digest"
	keyImages           = "images"
)

var lineageKeys = []string{keyArgoCDRevision, keyContentVersion, keyGitOpsRepository, keyImageDigest, keyImages, keyImagesDigest, keyPinCommitSHA, keyPreviousDigest}

func lineageFields(l core.Lineage) map[string]any {
	digestKey := keyImageDigest
	if len(l.Images) > 0 {
		digestKey = keyImagesDigest
	}
	texts := map[string]string{
		digestKey:           l.Digest.String(),
		keyPreviousDigest:   l.PreviousDigest.String(),
		keyGitOpsRepository: l.GitOpsRepository,
		keyPinCommitSHA:     l.PinCommitSHA,
		keyArgoCDRevision:   l.ArgoCDRevision,
		keyContentVersion:   l.ContentVersion,
	}
	fields := make(map[string]any, len(texts)+1)
	for key, value := range texts {
		if value != "" {
			fields[key] = value
		}
	}
	if len(l.Images) > 0 {
		fields[keyImages] = l.Images
	}
	return fields
}
