CREATE TABLE db_instance_assignments (
    instance_id BIGINT PRIMARY KEY REFERENCES db_instances(id) ON DELETE CASCADE,
    node_id TEXT NOT NULL,
    hostname TEXT NOT NULL,
    selection TEXT NOT NULL,
    image TEXT NOT NULL,
    initialized BOOLEAN NOT NULL DEFAULT false
);

CREATE TABLE db_instance_operations (
    instance_id BIGINT NOT NULL REFERENCES db_instances(id) ON DELETE CASCADE,
    request_id UUID NOT NULL,
    action TEXT NOT NULL,
    revision TEXT NOT NULL,
    state TEXT NOT NULL,
    reason TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (instance_id, request_id)
);

CREATE INDEX db_instance_operations_recent ON db_instance_operations (instance_id, created_at DESC);
