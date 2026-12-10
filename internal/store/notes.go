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
