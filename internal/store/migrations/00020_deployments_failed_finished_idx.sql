-- +goose Up
CREATE INDEX deployments_failed_finished_idx ON deployments (finished_at) WHERE state = 'failed';
