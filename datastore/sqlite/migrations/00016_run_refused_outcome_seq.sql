-- +goose Up
ALTER TABLE runs ADD COLUMN refused_outcome_seq INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE runs DROP COLUMN refused_outcome_seq;
