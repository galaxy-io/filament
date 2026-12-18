-- +goose Up
-- Cumulative certified receipt evidence per source resource after this epoch:
-- the previous epoch's snapshot with this certificate's receipt evidence applied.
ALTER TABLE stream_epochs
  ADD COLUMN evidence JSONB NOT NULL DEFAULT '{}'::jsonb
  CHECK (jsonb_typeof(evidence) = 'object');

-- +goose Down
ALTER TABLE stream_epochs DROP COLUMN evidence;
