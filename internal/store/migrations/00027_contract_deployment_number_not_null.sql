-- +goose Up
ALTER TABLE deployments ALTER COLUMN number SET NOT NULL;

UPDATE schema_compatibility SET min_binary_schema = 26;
