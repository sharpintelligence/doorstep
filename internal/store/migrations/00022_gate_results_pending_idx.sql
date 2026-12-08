-- +goose Up
CREATE INDEX gate_results_pending_idx ON gate_results (deployment_id) WHERE status = 'pending';
