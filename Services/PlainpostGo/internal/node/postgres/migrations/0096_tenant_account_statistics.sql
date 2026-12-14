-- plainpost:expand
-- Planner statistics: account_id determines tenant_id. Every per-account
-- query filters on both (the row-level security predicate tenant_id =
-- plainpost_current_tenant() and account_id = $1), and without extended
-- statistics the planner multiplies their selectivities as if they were
-- independent: 1/tenants squared. A multi-tenant database with 500 tenants of
-- 500 messages each then estimates one row per account instead of 500 and
-- picks nested loops that rescan the account's memberships once per message
-- (the snapshot page query: 225 ms and 640k buffer hits instead of 1 ms), and
-- the estimate only gets worse as tenants are added. A functional dependency
-- statistic on (tenant_id, account_id) makes the pair as selective as
-- account_id alone. Statistics objects change no data and take no lock
-- beyond ANALYZE's share-update-exclusive one. A table that already holds
-- rows is analyzed now, so its statistic is built at once; an empty or
-- never-analyzed table (a new installation) is left to autoanalyze, which
-- builds the statistic with the table's first real statistics (analyzing it
-- empty would only teach the planner that it is empty).
DO $$
DECLARE
  name text;
  populated boolean;
BEGIN
  FOR name, populated IN
    SELECT c.relname, c.reltuples > 0 FROM pg_class AS c
    WHERE c.relnamespace = to_regnamespace(current_schema()) AND c.relkind = 'r' AND c.relname LIKE 'node\_%'
      AND EXISTS (SELECT 1 FROM pg_attribute AS a WHERE a.attrelid = c.oid AND a.attname = 'tenant_id' AND NOT a.attisdropped)
      AND EXISTS (SELECT 1 FROM pg_attribute AS a WHERE a.attrelid = c.oid AND a.attname = 'account_id' AND NOT a.attisdropped)
    ORDER BY c.relname
  LOOP
    EXECUTE format('CREATE STATISTICS %I (dependencies) ON tenant_id, account_id FROM %I', name || '_tenant_account', name);
    IF populated THEN
      EXECUTE format('ANALYZE %I', name);
    END IF;
  END LOOP;
END
$$;
