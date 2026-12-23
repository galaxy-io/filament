-- +goose Up
CREATE TABLE usage_data (
  install_id TEXT    PRIMARY KEY,
  created_at INTEGER NOT NULL
);

-- +goose Down
DROP TABLE usage_data;
