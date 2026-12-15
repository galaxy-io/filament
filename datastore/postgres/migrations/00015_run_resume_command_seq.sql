-- +goose Up
ALTER TABLE runs
  ADD COLUMN resume_command_seq BIGINT NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE runs DROP COLUMN resume_command_seq;
