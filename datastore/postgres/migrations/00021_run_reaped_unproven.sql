-- +goose Up
-- A run the reaper failed without proof that its worker stopped. Its worker may
-- still commit, so its replication stream is not given up for it until the run
-- reports its own outcome.
ALTER TABLE runs ADD COLUMN reaped_unproven BOOLEAN NOT NULL DEFAULT FALSE;

-- +goose Down
ALTER TABLE runs DROP COLUMN reaped_unproven;
