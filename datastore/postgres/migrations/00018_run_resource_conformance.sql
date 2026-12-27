-- +goose Up
-- The values a run altered to fit the sink's types, counted per column and
-- rule. NULL means none were.
ALTER TABLE run_resource_states ADD COLUMN conformance JSONB;

-- +goose Down
ALTER TABLE run_resource_states DROP COLUMN conformance;
