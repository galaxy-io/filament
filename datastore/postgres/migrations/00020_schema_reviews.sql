-- +goose Up
CREATE TABLE run_schema_history (
    tenant_id UUID NOT NULL,
    run_id UUID NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    resource_name TEXT NOT NULL,
    event_seq BIGINT NOT NULL,
    snapshot TEXT NOT NULL,
    PRIMARY KEY (tenant_id, run_id, event_seq)
);

CREATE TABLE schema_reviews (
    tenant_id UUID NOT NULL,
    pipeline_id UUID NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    route TEXT NOT NULL,
    source_id TEXT NOT NULL,
    sink_id TEXT NOT NULL,
    resource_name TEXT NOT NULL,
    observation_id UUID NOT NULL,
    is_check INTEGER NOT NULL DEFAULT 0,
    event_seq BIGINT NOT NULL,
    opened_seq BIGINT NOT NULL,
    fingerprint TEXT NOT NULL,
    snapshot TEXT NOT NULL,
    lifecycle TEXT NOT NULL DEFAULT '[]',
    PRIMARY KEY (tenant_id, pipeline_id, route, source_id, sink_id, resource_name)
);

CREATE TABLE schema_proposal_events (
    id BIGSERIAL PRIMARY KEY,
    tenant_id UUID NOT NULL,
    pipeline_id UUID NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    transition_data TEXT NOT NULL
);
CREATE INDEX schema_proposal_history ON schema_proposal_events (tenant_id, pipeline_id, id DESC);

-- +goose Down
DROP TABLE schema_proposal_events;
DROP TABLE schema_reviews;
DROP TABLE run_schema_history;
