-- Tenancy: the tenant directory, the tenant setting helpers, and tenant_id on
-- every Node table. Existing rows are stamped in place with one installation
-- tenant: the column default is non-volatile, so PostgreSQL stores it once and
-- the tables are not rewritten.
CREATE TABLE node_tenants (
  tenant_id uuid PRIMARY KEY,
  origin text UNIQUE CHECK (origin IS NULL OR length(origin) BETWEEN 12 AND 300),
  lifecycle text NOT NULL DEFAULT 'active' CHECK (lifecycle IN ('active','paused','suspended','erasing')),
  installation boolean NOT NULL DEFAULT false,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  CHECK (installation OR origin IS NOT NULL));
CREATE UNIQUE INDEX node_tenants_one_installation ON node_tenants (installation) WHERE installation;

CREATE FUNCTION plainpost_current_tenant() RETURNS uuid LANGUAGE sql STABLE PARALLEL SAFE
  AS $$ SELECT NULLIF(current_setting('plainpost.tenant_id', true), '')::uuid $$;

-- SECURITY DEFINER so the runtime role needs no grant on node_tenants. The fallback
-- applies only to roles that bypass RLS (migrator, superuser tests): RLS WITH CHECK
-- still refuses a row without the setting for every other role.
CREATE FUNCTION plainpost_tenant_default() RETURNS uuid LANGUAGE sql STABLE SECURITY DEFINER
  AS $$ SELECT COALESCE(plainpost_current_tenant(), (SELECT tenant_id FROM node_tenants WHERE installation)) $$;

DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_tenant_default() SET search_path = %I, pg_temp', current_schema());
END
$$;

-- SECURITY INVOKER: needs INSERT on node_tenants, so only an owner (single mode) can call it.
CREATE FUNCTION plainpost_installation_tenant() RETURNS uuid LANGUAGE plpgsql AS $$
DECLARE
  installation_id uuid;
BEGIN
  IF EXISTS (SELECT 1 FROM node_tenants WHERE NOT installation) THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: database holds hosted tenants';
  END IF;
  INSERT INTO node_tenants (tenant_id, installation) VALUES (gen_random_uuid(), true) ON CONFLICT DO NOTHING;
  SELECT tenant_id INTO installation_id FROM node_tenants WHERE installation;
  RETURN installation_id;
END
$$;

DO $$
DECLARE
  tables text[];
  table_name text;
  has_rows boolean;
BEGIN
  SELECT coalesce(array_agg(c.relname::text ORDER BY c.relname), '{}') INTO tables
  FROM pg_class c
  WHERE c.relnamespace = current_schema()::regnamespace
    AND c.relkind = 'r'
    AND c.relname NOT IN ('node_schema_migrations', 'node_tenants');

  -- The installation tenant must exist before the first ADD COLUMN, so the
  -- stored default of existing rows is its ID.
  FOREACH table_name IN ARRAY tables LOOP
    EXECUTE format('SELECT EXISTS (SELECT 1 FROM %I)', table_name) INTO has_rows;
    IF has_rows THEN
      INSERT INTO node_tenants (tenant_id, installation)
      SELECT gen_random_uuid(), true
      WHERE NOT EXISTS (SELECT 1 FROM node_tenants WHERE installation);
      EXIT;
    END IF;
  END LOOP;

  FOREACH table_name IN ARRAY tables LOOP
    IF octet_length(table_name || '_tenant_fk') > 63 THEN
      RAISE EXCEPTION 'plainpost: tenant foreign key name for % exceeds 63 bytes', table_name;
    END IF;
    EXECUTE format('ALTER TABLE %I ADD COLUMN tenant_id uuid NOT NULL DEFAULT plainpost_tenant_default()', table_name);
    EXECUTE format('ALTER TABLE %I ADD CONSTRAINT %I FOREIGN KEY (tenant_id) REFERENCES node_tenants(tenant_id) ON DELETE CASCADE',
      table_name, table_name || '_tenant_fk');
  END LOOP;
END
$$;
