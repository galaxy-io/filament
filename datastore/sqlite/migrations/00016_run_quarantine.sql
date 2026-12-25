-- +goose Up
ALTER TABLE runs ADD COLUMN quarantined TEXT NOT NULL DEFAULT '[]';

-- +goose Down
ALTER TABLE runs DROP COLUMN quarantined;
