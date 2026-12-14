-- Tenant-leading keys: on every tenant table the primary key, every unique
-- constraint and index, every btree index and every foreign key between tenant
-- tables start with tenant_id. Constraint and index names stay unchanged; the
-- heaps are not rewritten. GIN indexes are unchanged (RLS filters them).
-- Indexes and foreign keys are rebuilt in their original creation (OID) order,
-- so planner tie-breaks between equal-cost indexes and the firing order of the
-- foreign keys' internal triggers stay as they were.
SET LOCAL maintenance_work_mem = '256MB';

DO $$
DECLARE
  foreign_key record;
  index_row record;
  rebuilt_definition text;
  temporary_name text;
  saved_foreign_keys text[] := '{}';
  saved_tables regclass[] := '{}';
  saved_names text[] := '{}';
  tenant_tables oid[];
  slot integer;
BEGIN
  SELECT coalesce(array_agg(c.oid), '{}') INTO tenant_tables
  FROM pg_class c
  WHERE c.relnamespace = current_schema()::regnamespace
    AND c.relkind = 'r'
    AND c.relname <> 'node_tenants'
    AND EXISTS (SELECT 1 FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attname = 'tenant_id' AND NOT a.attisdropped);

  -- 1. Record and drop every foreign key between tenant tables.
  FOR foreign_key IN
    SELECT con.conrelid::regclass AS table_name, con.conname, pg_get_constraintdef(con.oid) AS definition,
           con.confdeltype, con.confupdtype
    FROM pg_constraint con
    WHERE con.contype = 'f'
      AND con.conrelid = ANY (tenant_tables)
      AND con.confrelid = ANY (tenant_tables)
      AND con.conname <> (SELECT relname FROM pg_class WHERE oid = con.conrelid) || '_tenant_fk'
    ORDER BY con.oid
  LOOP
    IF foreign_key.confdeltype IN ('n', 'd') OR foreign_key.confupdtype IN ('n', 'd') THEN
      RAISE EXCEPTION 'plainpost: foreign key % uses SET NULL or SET DEFAULT; a tenant-leading key cannot', foreign_key.conname;
    END IF;
    IF foreign_key.definition NOT LIKE 'FOREIGN KEY (%) REFERENCES %(%' THEN
      RAISE EXCEPTION 'plainpost: unexpected foreign key definition for %: %', foreign_key.conname, foreign_key.definition;
    END IF;
    saved_tables := saved_tables || foreign_key.table_name;
    saved_names := saved_names || foreign_key.conname::text;
    saved_foreign_keys := saved_foreign_keys || foreign_key.definition;
    EXECUTE format('ALTER TABLE %s DROP CONSTRAINT %I', foreign_key.table_name, foreign_key.conname);
  END LOOP;

  -- 2. Rebuild every btree index whose first key column is not tenant_id.
  FOR index_row IN
    SELECT i.indexrelid, i.indrelid::regclass AS table_name, ic.relname AS index_name,
           pg_get_indexdef(i.indexrelid) AS definition,
           con.conname, con.contype, con.condeferrable, con.condeferred
    FROM pg_index i
    JOIN pg_class ic ON ic.oid = i.indexrelid
    JOIN pg_am am ON am.oid = ic.relam
    LEFT JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = i.indkey[0]
    LEFT JOIN pg_constraint con ON con.conindid = i.indexrelid AND con.conrelid = i.indrelid AND con.contype IN ('p', 'u', 'x')
    WHERE i.indrelid = ANY (tenant_tables)
      AND am.amname = 'btree'
      AND a.attname IS DISTINCT FROM 'tenant_id'
    ORDER BY i.indexrelid
  LOOP
    IF index_row.contype = 'x' THEN
      RAISE EXCEPTION 'plainpost: exclusion constraint % is not supported by the key rebuild', index_row.conname;
    END IF;
    IF position(' USING btree (' IN index_row.definition) = 0 THEN
      RAISE EXCEPTION 'plainpost: unexpected index definition for %: %', index_row.index_name, index_row.definition;
    END IF;
    temporary_name := 'plainpost_0071_' || index_row.indexrelid::text;
    rebuilt_definition := regexp_replace(index_row.definition, '^(CREATE (UNIQUE )?INDEX )\S+( ON )', '\1' || quote_ident(temporary_name) || '\3');
    rebuilt_definition := overlay(rebuilt_definition PLACING ' USING btree (tenant_id, '
      FROM position(' USING btree (' IN rebuilt_definition) FOR length(' USING btree ('));
    EXECUTE rebuilt_definition;
    IF index_row.contype IN ('p', 'u') THEN
      EXECUTE format('ALTER TABLE %s DROP CONSTRAINT %I', index_row.table_name, index_row.conname);
      EXECUTE format('ALTER TABLE %s ADD CONSTRAINT %I %s USING INDEX %I%s', index_row.table_name, index_row.conname,
        CASE index_row.contype WHEN 'p' THEN 'PRIMARY KEY' ELSE 'UNIQUE' END, temporary_name,
        CASE WHEN index_row.condeferrable THEN ' DEFERRABLE' || CASE WHEN index_row.condeferred THEN ' INITIALLY DEFERRED' ELSE '' END ELSE '' END);
    ELSE
      EXECUTE format('DROP INDEX %I', index_row.index_name);
      EXECUTE format('ALTER INDEX %I RENAME TO %I', temporary_name, index_row.index_name);
    END IF;
  END LOOP;

  -- 3. Re-create every recorded foreign key with tenant_id leading on both sides,
  -- keeping its actions and DEFERRABLE clause.
  FOR slot IN 1 .. coalesce(array_length(saved_foreign_keys, 1), 0) LOOP
    EXECUTE format('ALTER TABLE %s ADD CONSTRAINT %I %s', saved_tables[slot], saved_names[slot],
      regexp_replace(
        regexp_replace(saved_foreign_keys[slot], '^FOREIGN KEY \(', 'FOREIGN KEY (tenant_id, '),
        ' REFERENCES ([^(]+)\(', ' REFERENCES \1(tenant_id, '));
  END LOOP;
END
$$;
