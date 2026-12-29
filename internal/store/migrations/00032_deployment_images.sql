-- +goose Up
ALTER TABLE deployments
    ADD COLUMN images_digest text
        CONSTRAINT deployments_images_digest_check CHECK (images_digest ~ '^sha256:[0-9a-f]{64}$'),
    ADD COLUMN images jsonb;

ALTER TABLE deployments ADD CONSTRAINT deployments_images_check CHECK (
    (images IS NULL) = (images_digest IS NULL)
    AND (images IS NULL OR (jsonb_typeof(images) = 'array' AND jsonb_array_length(images) > 1 AND image_digest IS NULL))
);
