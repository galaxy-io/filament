-- +goose Up
ALTER TABLE runs ADD COLUMN quarantined JSONB NOT NULL DEFAULT '[]'::jsonb;

-- +goose Down
ALTER TABLE runs DROP COLUMN quarantined;
