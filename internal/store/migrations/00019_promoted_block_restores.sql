-- +goose Up
CREATE TABLE promoted_block_restores (
    app_id bigint PRIMARY KEY REFERENCES apps (id),
    restored_at timestamptz NOT NULL DEFAULT now()
);
