-- +goose Up
ALTER TABLE gate_results DROP CONSTRAINT gate_results_status_check;
ALTER TABLE gate_results ADD CONSTRAINT gate_results_status_check CHECK (status IN ('pending', 'passed', 'failed', 'skipped', 'not_evaluated'));

ALTER TABLE gate_results ADD COLUMN posted_at timestamptz;
ALTER TABLE gate_results ADD COLUMN post_outcome text
    CONSTRAINT gate_results_post_outcome_check CHECK (post_outcome IN ('accepted', 'refused'));

CREATE OR REPLACE TRIGGER gate_results_set_updated_at BEFORE UPDATE ON gate_results
    FOR EACH ROW WHEN (NOT (OLD.posted_at IS NULL AND NEW.posted_at IS NOT NULL))
    EXECUTE FUNCTION set_updated_at();

CREATE INDEX gate_results_unposted_idx ON gate_results (deployment_id)
    WHERE status IN ('pending', 'not_evaluated') AND posted_at IS NULL;

UPDATE gate_results
SET status = 'not_evaluated', finished_at = now()
WHERE status = 'pending'
  AND deployment_id IN (SELECT id FROM deployments WHERE state IN ('failed', 'cancelled', 'superseded', 'skipped'));
