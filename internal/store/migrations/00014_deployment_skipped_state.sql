-- +goose Up
ALTER TABLE deployments DROP CONSTRAINT deployments_state_check;
ALTER TABLE deployments ADD CONSTRAINT deployments_state_check CHECK (state IN (
    'queued', 'resolving', 'pinning', 'syncing', 'verifying',
    'succeeded', 'failed', 'cancelled', 'superseded', 'skipped'
));

ALTER TABLE deployment_events DROP CONSTRAINT deployment_events_from_state_check;
ALTER TABLE deployment_events ADD CONSTRAINT deployment_events_from_state_check CHECK (from_state IN (
    'queued', 'resolving', 'pinning', 'syncing', 'verifying',
    'succeeded', 'failed', 'cancelled', 'superseded', 'skipped'
));

ALTER TABLE deployment_events DROP CONSTRAINT deployment_events_to_state_check;
ALTER TABLE deployment_events ADD CONSTRAINT deployment_events_to_state_check CHECK (to_state IN (
    'queued', 'resolving', 'pinning', 'syncing', 'verifying',
    'succeeded', 'failed', 'cancelled', 'superseded', 'skipped'
));
