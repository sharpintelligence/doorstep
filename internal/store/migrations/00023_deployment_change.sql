-- +goose Up
ALTER TABLE deployments
    ADD COLUMN change_subject text NOT NULL DEFAULT '',
    ADD COLUMN change_pull_number integer
        CONSTRAINT deployments_change_pull_number_check CHECK (change_pull_number > 0),
    ADD COLUMN change_pull_title text NOT NULL DEFAULT '';
