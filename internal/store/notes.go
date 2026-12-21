package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const insertStepNoteSQL = `
INSERT INTO deployment_events (deployment_id, app_id, type, actor, message, data)
SELECT d.id, d.app_id, 'note', $3, $4, $5::jsonb
FROM deployments d
JOIN queue_entries q ON q.deployment_id = d.id
WHERE d.id = $1
  AND q.lease_owner = $2
  AND q.lease_expires_at > now()`

const pinPullRequestSQL = `
SELECT COALESCE((
    SELECT (data->>'pull_request')::int
    FROM deployment_events
    WHERE deployment_id = $1 AND type = 'note' AND data->>'step' = 'pin_merge'
    ORDER BY id DESC
    LIMIT 1), 0)`

// PinPullRequest returns the pull request whose merge was last requested for a deployment, or 0.
func (s *Store) PinPullRequest(ctx context.Context, id core.DeploymentID) (int, error) {
	var number int
	if err := s.db.QueryRow(ctx, pinPullRequestSQL, id).Scan(&number); err != nil {
		return 0, fmt.Errorf("read the pin pull request of deployment %d: %w", id, err)
	}
	return number, nil
}

const insertStrayPinSQL = `
INSERT INTO deployment_events (deployment_id, app_id, type, actor, message, data)
SELECT d.id, d.app_id, 'note', $2, $3, '{"step":"pin_stray"}'
FROM deployments d
WHERE d.id = $1
  AND NOT EXISTS (SELECT 1 FROM deployment_events WHERE deployment_id = $1 AND type = 'note' AND data->>'step' = 'pin_stray')`

// RecordStrayPin notes once that a person must check a deployment's pin, and reports whether this call did.
func (s *Store) RecordStrayPin(ctx context.Context, id core.DeploymentID, message string) (bool, error) {
	first := false
	err := s.InTx(ctx, func(tx *Store) error {
		if _, err := tx.db.Exec(ctx, `SELECT 1 FROM deployments WHERE id = $1 FOR UPDATE`, id); err != nil {
			return err
		}
		tag, err := tx.db.Exec(ctx, insertStrayPinSQL, id, systemActor, message)
		first = err == nil && tag.RowsAffected() == 1
		return err
	})
	if err != nil {
		return false, fmt.Errorf("record the stray pin of deployment %d: %w", id, err)
	}
	return first, nil
}

type StepNote struct {
	LeaseHolder string
	Message     string
	Data        json.RawMessage
}

func (s *Store) RecordStepNote(ctx context.Context, id core.DeploymentID, n StepNote) error {
	if strings.TrimSpace(n.LeaseHolder) == "" {
		return errors.New("record step note: lease holder must not be empty")
	}
	data := n.Data
	if len(data) == 0 {
		data = json.RawMessage("{}")
	}
	tag, err := s.db.Exec(ctx, insertStepNoteSQL, id, n.LeaseHolder, systemActor, n.Message, string(data))
	if err != nil {
		return fmt.Errorf("record step note of deployment %d: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("record step note: %w: %s no longer holds deployment %d", core.ErrLeaseLost, n.LeaseHolder, id)
	}
	return nil
}
