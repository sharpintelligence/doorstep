-- +goose Up
ALTER TABLE queue_entries
    ADD COLUMN last_lease_owner text,
    ADD CONSTRAINT queue_entries_last_lease_owner_check
        CHECK (last_lease_owner IS NULL OR btrim(last_lease_owner) <> '');
