-- +goose Up
ALTER TABLE blocks ADD COLUMN last_held_at timestamptz;
