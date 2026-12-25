-- +goose Up
ALTER TABLE runs ADD COLUMN outcome_seq BIGINT NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE runs DROP COLUMN outcome_seq;
