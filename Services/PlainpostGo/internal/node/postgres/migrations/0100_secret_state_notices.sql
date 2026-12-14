-- plainpost:expand
-- Secret-state change notices. Every committed change to a tenant's secret
-- key state (node_secret_key_state: initialize, rotation, erasure recovery,
-- erase) and every update or delete of one of its secrets (node_secrets: a
-- Put over an existing secret, a rewrap, a Delete, an erase) sends a NOTIFY
-- on plainpost_secret_state with the tenant ID; a TRUNCATE sends "*". A
-- process that LISTENs (Repository.FollowSecretNotices) drops what the
-- tenant's secret stores keep at once, so a store can keep its validated key
-- state, and a write-once secret's sealed envelope, across reads instead of
-- reading both in every read's transaction. Inserting a new secret sends
-- nothing: nothing is kept for a secret that was missing.
-- The trigger function runs as the invoker and reads nothing.
CREATE FUNCTION plainpost_notify_secret_state() RETURNS trigger
  LANGUAGE plpgsql AS $$
BEGIN
  IF TG_LEVEL = 'STATEMENT' THEN
    PERFORM pg_notify('plainpost_secret_state', '*');
    RETURN NULL;
  END IF;
  IF TG_OP <> 'INSERT' THEN
    PERFORM pg_notify('plainpost_secret_state', OLD.tenant_id::text);
  END IF;
  IF TG_OP <> 'DELETE' THEN
    PERFORM pg_notify('plainpost_secret_state', NEW.tenant_id::text);
  END IF;
  RETURN NULL;
END $$;

DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_notify_secret_state() SET search_path = %I, pg_temp', current_schema());
END
$$;

CREATE TRIGGER node_secret_key_state_notice
  AFTER INSERT OR UPDATE OR DELETE ON node_secret_key_state FOR EACH ROW
  EXECUTE FUNCTION plainpost_notify_secret_state();

CREATE TRIGGER node_secret_key_state_truncate_notice
  AFTER TRUNCATE ON node_secret_key_state FOR EACH STATEMENT
  EXECUTE FUNCTION plainpost_notify_secret_state();

CREATE TRIGGER node_secrets_notice
  AFTER UPDATE OR DELETE ON node_secrets FOR EACH ROW
  EXECUTE FUNCTION plainpost_notify_secret_state();

CREATE TRIGGER node_secrets_truncate_notice
  AFTER TRUNCATE ON node_secrets FOR EACH STATEMENT
  EXECUTE FUNCTION plainpost_notify_secret_state();
