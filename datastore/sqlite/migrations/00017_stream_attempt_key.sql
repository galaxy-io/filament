-- +goose Up
ALTER TABLE stream_attempts ADD COLUMN dispatch_key_id TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE stream_attempts DROP COLUMN dispatch_key_id;
