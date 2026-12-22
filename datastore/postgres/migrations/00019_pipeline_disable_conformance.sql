-- +goose Up
-- Every pipeline fits values to its sink's types unless it opts out.
ALTER TABLE pipelines ADD COLUMN disable_conformance BOOLEAN NOT NULL DEFAULT FALSE;

-- +goose Down
ALTER TABLE pipelines DROP COLUMN disable_conformance;
