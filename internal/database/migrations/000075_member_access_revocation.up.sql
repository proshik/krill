CREATE FUNCTION revoke_member_access() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        DELETE FROM api_tokens WHERE org_id = OLD.organization_id AND user_id = OLD.user_id;
        DELETE FROM member_join_requests WHERE org_id = OLD.organization_id AND user_id = OLD.user_id;
    ELSE
        DELETE FROM api_tokens AS t
        WHERE t.org_id = OLD.organization_id AND t.user_id = OLD.user_id
          AND (t.level IN ('write', 'provision', 'operator') OR EXISTS (
              SELECT 1 FROM api_token_member_grants AS g WHERE g.token_id = t.id
          ));
    END IF;
    RETURN NULL;
END;
$$;

CREATE TRIGGER revoke_member_role_access
AFTER UPDATE OF role ON members
FOR EACH ROW WHEN (OLD.role IS DISTINCT FROM NEW.role)
EXECUTE FUNCTION revoke_member_access();

CREATE TRIGGER revoke_removed_member_access
AFTER DELETE ON members
FOR EACH ROW EXECUTE FUNCTION revoke_member_access();
