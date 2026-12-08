-- +goose Up
ALTER TABLE apps ADD COLUMN track_seq bigint NOT NULL DEFAULT 0;
