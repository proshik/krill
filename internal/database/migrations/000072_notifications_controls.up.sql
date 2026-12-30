ALTER TABLE notification_channels ADD COLUMN revision BIGINT NOT NULL DEFAULT 1;

CREATE TABLE notification_operations (
    id TEXT PRIMARY KEY,
    org_id BIGINT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    actor TEXT NOT NULL,
    kind TEXT NOT NULL,
    revision BIGINT NOT NULL,
    part_count SMALLINT NOT NULL,
    accepted_parts SMALLINT NOT NULL DEFAULT 0,
    state TEXT NOT NULL,
    admitted_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    deadline TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp() + interval '30 seconds'
);

CREATE INDEX notification_operations_org_recent ON notification_operations (org_id, admitted_at DESC);
