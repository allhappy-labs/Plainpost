-- Row-level security on every tenant table: the isolation boundary. FORCE
-- applies the policy to the table owner too, which is the Node role in the
-- self-host shape; only a role with BYPASSRLS (the multi-mode migrator) or a
-- superuser is exempt. A statement without the plainpost.tenant_id setting
-- sees no rows and can write none. The table set is the one 0070 stamped;
-- a later migration that creates a table writes these three statements itself.
DO $$
DECLARE
  table_name text;
BEGIN
  FOR table_name IN
    SELECT c.relname::text FROM pg_class c
    WHERE c.relnamespace = current_schema()::regnamespace
      AND c.relkind = 'r'
      AND c.relname NOT IN ('node_schema_migrations', 'node_tenants')
    ORDER BY c.relname
  LOOP
    EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', table_name);
    EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', table_name);
    EXECUTE format('CREATE POLICY tenant_isolation ON %I
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant())', table_name);
  END LOOP;
END
$$;

-- Every role that reads a tenant table evaluates the policy, so it needs
-- EXECUTE on plainpost_current_tenant(): the read-only backup role, and in
-- multi mode a runtime role that owns nothing. Deployments revoke EXECUTE on
-- new functions from PUBLIC; this function only reads the caller's own
-- setting, so it is granted back.
GRANT EXECUTE ON FUNCTION plainpost_current_tenant() TO PUBLIC;
