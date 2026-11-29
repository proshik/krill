-- Widen the existing CHECK without rejecting any writes of the previous
-- binary. That binary recognizes only write/provision for mutations, so an
-- operator token falls back to read-only on a binary rollback.
ALTER TABLE api_tokens DROP CONSTRAINT api_tokens_level_check;
ALTER TABLE api_tokens ADD CONSTRAINT api_tokens_level_check
    CHECK (level IN ('read', 'write', 'provision', 'operator'));
