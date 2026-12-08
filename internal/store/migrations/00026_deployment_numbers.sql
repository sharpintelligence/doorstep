-- +goose Up
ALTER TABLE apps ADD COLUMN deployment_seq bigint NOT NULL DEFAULT 0;

ALTER TABLE deployments ADD COLUMN number bigint
    CONSTRAINT deployments_number_check CHECK (number > 0);

ALTER TABLE deployments DISABLE TRIGGER deployments_set_updated_at;

UPDATE deployments d
SET number = n.number
FROM (
    SELECT id, row_number() OVER (PARTITION BY app_id ORDER BY id) AS number
    FROM deployments
) n
WHERE d.id = n.id;

ALTER TABLE deployments ENABLE TRIGGER deployments_set_updated_at;

UPDATE apps a
SET deployment_seq = n.number
FROM (
    SELECT app_id, max(number) AS number
    FROM deployments
    GROUP BY app_id
) n
WHERE a.id = n.app_id;

CREATE UNIQUE INDEX deployments_app_id_number_key ON deployments (app_id, number);

-- +goose StatementBegin
CREATE FUNCTION assign_deployment_number() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    UPDATE apps SET deployment_seq = deployment_seq + 1
    WHERE id = NEW.app_id
    RETURNING deployment_seq INTO NEW.number;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER deployments_assign_number BEFORE INSERT ON deployments
    FOR EACH ROW EXECUTE FUNCTION assign_deployment_number();
