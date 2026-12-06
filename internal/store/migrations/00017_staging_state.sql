-- +goose Up
ALTER TABLE deployments DROP CONSTRAINT deployments_state_check;
ALTER TABLE deployments ADD CONSTRAINT deployments_state_check CHECK (state IN (
    'queued', 'resolving', 'staging', 'pinning', 'syncing', 'verifying',
    'succeeded', 'failed', 'cancelled', 'superseded', 'skipped'
));

ALTER TABLE deployment_events DROP CONSTRAINT deployment_events_from_state_check;
ALTER TABLE deployment_events ADD CONSTRAINT deployment_events_from_state_check CHECK (from_state IN (
    'queued', 'resolving', 'staging', 'pinning', 'syncing', 'verifying',
    'succeeded', 'failed', 'cancelled', 'superseded', 'skipped'
));

ALTER TABLE deployment_events DROP CONSTRAINT deployment_events_to_state_check;
ALTER TABLE deployment_events ADD CONSTRAINT deployment_events_to_state_check CHECK (to_state IN (
    'queued', 'resolving', 'staging', 'pinning', 'syncing', 'verifying',
    'succeeded', 'failed', 'cancelled', 'superseded', 'skipped'
));

ALTER TABLE gate_results DROP CONSTRAINT gate_results_phase_check;
ALTER TABLE gate_results ADD CONSTRAINT gate_results_phase_check CHECK (phase IN ('before', 'staging', 'after'));

CREATE UNIQUE INDEX deployments_one_in_flight_per_app ON deployments (app_id)
    WHERE state IN ('resolving', 'staging', 'pinning', 'syncing', 'verifying');

CREATE TABLE staging_sweep_state (
    id boolean PRIMARY KEY DEFAULT true
        CONSTRAINT staging_sweep_state_id_check CHECK (id),
    next_sweep_at timestamptz NOT NULL DEFAULT '-infinity'
);

INSERT INTO staging_sweep_state DEFAULT VALUES;
