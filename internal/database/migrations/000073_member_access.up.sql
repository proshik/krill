CREATE TABLE api_token_member_grants (
    token_id BIGINT PRIMARY KEY REFERENCES api_tokens(id) ON DELETE CASCADE,
    member_id BIGINT NOT NULL REFERENCES members(id) ON DELETE CASCADE,
    access TEXT NOT NULL CHECK (access IN ('read', 'manage'))
);

CREATE TABLE member_join_requests (
    id TEXT PRIMARY KEY,
    org_id BIGINT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role TEXT NOT NULL CHECK (role IN ('admin', 'member')),
    expires_at TIMESTAMPTZ NOT NULL,
    accepted_member_id BIGINT NULL
);

CREATE INDEX member_join_requests_org_user ON member_join_requests (org_id, user_id);
