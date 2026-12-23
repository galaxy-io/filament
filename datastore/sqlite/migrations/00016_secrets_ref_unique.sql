-- +goose Up
-- A ref names one secret across every tenant, as it does in Postgres, so a
-- read by ref alone can never find another tenant's row.
CREATE UNIQUE INDEX secrets_ref_key ON secrets (ref);

-- +goose Down
DROP INDEX secrets_ref_key;
