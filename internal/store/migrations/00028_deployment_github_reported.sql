-- +goose Up
ALTER TABLE deployments ADD COLUMN github_reported_at timestamptz;

CREATE OR REPLACE TRIGGER deployments_set_updated_at BEFORE UPDATE ON deployments
    FOR EACH ROW WHEN (NOT (OLD.github_reported_at IS NULL AND NEW.github_reported_at IS NOT NULL))
    EXECUTE FUNCTION set_updated_at();

CREATE INDEX deployments_github_unreported_idx ON deployments (finished_at)
    WHERE github_reported_at IS NULL AND finished_at IS NOT NULL;

UPDATE deployments SET github_reported_at = finished_at
WHERE finished_at < now() - interval '7 days';
