-- +goose Up
-- Every pipeline fits values to its sink's types unless it opts out.
ALTER TABLE pipelines ADD COLUMN disable_conformance INTEGER NOT NULL DEFAULT 0 CHECK (disable_conformance IN (0, 1));

-- +goose Down
ALTER TABLE pipelines DROP COLUMN disable_conformance;
