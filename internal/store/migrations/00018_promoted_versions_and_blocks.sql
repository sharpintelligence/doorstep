-- +goose Up
ALTER TABLE deployments ADD COLUMN content_version text
    CONSTRAINT deployments_content_version_check CHECK (content_version ~ '^[0-9a-f]{64}$');

ALTER TABLE blocks ADD COLUMN files jsonb;

ALTER TABLE blocks ADD CONSTRAINT blocks_files_check CHECK (
    files IS NULL OR (jsonb_typeof(files) = 'array' AND jsonb_array_length(files) > 0 AND digest IS NULL AND commit_sha IS NOT NULL)
);
