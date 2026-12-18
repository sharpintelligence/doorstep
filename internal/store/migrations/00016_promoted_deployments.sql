-- +goose Up
ALTER TABLE deployments DROP CONSTRAINT deployments_image_repository_check;
ALTER TABLE deployments ADD CONSTRAINT deployments_image_repository_check
    CHECK (image_repository = '' OR btrim(image_repository) <> '');

ALTER TABLE deployments DROP CONSTRAINT deployments_image_tag_check;
ALTER TABLE deployments ADD CONSTRAINT deployments_image_tag_check
    CHECK ((image_tag = '') = (image_repository = '') AND (image_tag = '' OR btrim(image_tag) <> ''));
