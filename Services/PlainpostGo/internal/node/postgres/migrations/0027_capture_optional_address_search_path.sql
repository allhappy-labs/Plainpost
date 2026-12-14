-- pg_restore sets an empty search_path while replaying archive data. Capture
-- the migration schema at definition time so the existing unqualified nested
-- validator resolves both in public and in schema-isolated test databases.
CREATE OR REPLACE FUNCTION node_valid_optional_address(value JSONB) RETURNS BOOLEAN
IMMUTABLE
SET search_path FROM CURRENT
LANGUAGE sql AS $$
  SELECT value IS NULL OR node_valid_address_array(jsonb_build_array(value))
$$;
