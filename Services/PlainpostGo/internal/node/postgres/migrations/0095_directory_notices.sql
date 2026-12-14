-- plainpost:expand
-- Tenant directory change notices. Every committed change to what a
-- directory record carries (node_tenants' origin, lifecycle, installation,
-- dates; a tenant's erase schedule) sends a NOTIFY on
-- plainpost_tenant_directory with the tenant ID (and, for node_tenants, its
-- origin). A process that LISTENs (TenantDirectory.Follow) drops its cached
-- entry for that tenant at once, so it can cache a held tenant's record
-- for minutes instead of re-reading it on every request.
-- The trigger function runs as the invoker (the tenant catalog test
-- requires it) and reads nothing.
CREATE FUNCTION plainpost_notify_tenant_directory() RETURNS trigger
  LANGUAGE plpgsql AS $$
BEGIN
  IF TG_TABLE_NAME = 'node_tenants' THEN
    IF TG_OP <> 'INSERT' THEN
      PERFORM pg_notify('plainpost_tenant_directory', OLD.tenant_id::text || ' ' || coalesce(OLD.origin, ''));
    END IF;
    IF TG_OP <> 'DELETE' THEN
      PERFORM pg_notify('plainpost_tenant_directory', NEW.tenant_id::text || ' ' || coalesce(NEW.origin, ''));
    END IF;
  ELSE
    IF TG_OP = 'DELETE' THEN
      PERFORM pg_notify('plainpost_tenant_directory', OLD.tenant_id::text);
    ELSE
      PERFORM pg_notify('plainpost_tenant_directory', NEW.tenant_id::text);
    END IF;
  END IF;
  RETURN NULL;
END $$;

DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_notify_tenant_directory() SET search_path = %I, pg_temp', current_schema());
END
$$;

-- updated_at, restore_xact and paused_at are not in the record: a write
-- that changes only them sends nothing.
CREATE TRIGGER node_tenants_directory_notice
  AFTER UPDATE ON node_tenants FOR EACH ROW
  WHEN ((OLD.origin, OLD.lifecycle, OLD.installation, OLD.created_at, OLD.pauses_at, OLD.erases_at)
    IS DISTINCT FROM (NEW.origin, NEW.lifecycle, NEW.installation, NEW.created_at, NEW.pauses_at, NEW.erases_at))
  EXECUTE FUNCTION plainpost_notify_tenant_directory();

CREATE TRIGGER node_tenants_directory_notice_insert_delete
  AFTER INSERT OR DELETE ON node_tenants FOR EACH ROW
  EXECUTE FUNCTION plainpost_notify_tenant_directory();

CREATE TRIGGER node_tenant_erase_schedules_directory_notice
  AFTER INSERT OR UPDATE OR DELETE ON node_tenant_erase_schedules FOR EACH ROW
  EXECUTE FUNCTION plainpost_notify_tenant_directory();

