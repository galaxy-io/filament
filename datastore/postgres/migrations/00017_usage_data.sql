-- +goose Up
CREATE TABLE usage_data (
  install_id TEXT        PRIMARY KEY,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE usage_data;
