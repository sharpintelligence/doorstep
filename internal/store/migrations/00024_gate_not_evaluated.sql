-- +goose Up
ALTER TABLE gate_results DROP CONSTRAINT gate_results_status_check;
ALTER TABLE gate_results ADD CONSTRAINT gate_results_status_check CHECK (status IN ('pending', 'passed', 'failed', 'skipped', 'not_evaluated'));

UPDATE gate_results
SET status = 'not_evaluated', finished_at = now()
WHERE status = 'pending'
  AND deployment_id IN (SELECT id FROM deployments WHERE state IN ('failed', 'cancelled', 'superseded', 'skipped'));
