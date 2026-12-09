-- +goose Up
CREATE INDEX gate_results_unposted_verdicts_idx ON gate_results (deployment_id)
    WHERE status IN ('passed', 'failed', 'skipped') AND posted_at IS NULL;

UPDATE gate_results SET posted_at = coalesce(finished_at, now())
WHERE status IN ('passed', 'failed', 'skipped')
  AND posted_at IS NULL
  AND deployment_id IN (SELECT id FROM deployments WHERE finished_at IS NOT NULL);
