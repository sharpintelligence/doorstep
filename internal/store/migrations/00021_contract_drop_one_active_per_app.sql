-- +goose Up
DROP INDEX deployments_one_active_per_app;

UPDATE schema_compatibility SET min_binary_schema = 20;
