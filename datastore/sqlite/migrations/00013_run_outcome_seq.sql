-- +goose Up
ALTER TABLE runs ADD COLUMN outcome_seq INTEGER NOT NULL DEFAULT 0;

-- Runs that already hold an outcome keep it when an older fact is redelivered.
UPDATE runs SET outcome_seq = coalesce(
    (SELECT d.last_seq FROM run_dedup_seen d WHERE d.tenant_id = runs.tenant_id AND d.run_id = runs.id),
    0
)
WHERE status IN (2, 3, 4, 5, 6);

-- +goose Down
ALTER TABLE runs DROP COLUMN outcome_seq;
