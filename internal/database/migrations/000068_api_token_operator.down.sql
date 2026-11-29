-- A schema downgrade has the same fail-closed fallback as a binary rollback.
UPDATE api_tokens SET level = 'read' WHERE level = 'operator';
ALTER TABLE api_tokens DROP CONSTRAINT api_tokens_level_check;
ALTER TABLE api_tokens ADD CONSTRAINT api_tokens_level_check
    CHECK (level IN ('read', 'write', 'provision'));
