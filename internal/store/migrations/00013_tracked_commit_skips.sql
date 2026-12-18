-- +goose Up
ALTER TABLE tracked_commits
    ADD COLUMN skipped_at timestamptz,
    ADD COLUMN skip_reason text,
    ADD CONSTRAINT tracked_commits_skipped_check
        CHECK ((skipped_at IS NULL) = (skip_reason IS NULL)),
    ADD CONSTRAINT tracked_commits_skip_reason_check
        CHECK (skip_reason IS NULL OR char_length(skip_reason) BETWEEN 1 AND 200);
