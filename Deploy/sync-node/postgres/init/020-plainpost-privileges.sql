\set ON_ERROR_STOP on

REVOKE ALL ON DATABASE postgres FROM PUBLIC;
REVOKE ALL ON DATABASE template1 FROM PUBLIC;
REVOKE ALL ON DATABASE plainpost_central FROM PUBLIC;
REVOKE ALL ON DATABASE plainpost_sync_node FROM PUBLIC;
-- The restore admin owns the fixed Node database so it can perform bounded
-- restore cleanup and migrations. The runtime Node role receives grants only.
ALTER DATABASE plainpost_sync_node OWNER TO plainpost_restore_admin;
GRANT CONNECT ON DATABASE postgres TO plainpost_restore_admin;
-- Membership lets the admin create an opaque database owned by the
-- non-privileged stage role; pg_restore connects to that database as stage.
GRANT plainpost_restore_stage TO plainpost_restore_admin WITH INHERIT TRUE, SET TRUE;
-- Activation assumes the runtime role to transfer restored schemas, objects,
-- and default ACLs to the role that will run Node migrations. The runtime role
-- is not a member of restore-admin and never owns a database.
GRANT plainpost_sync_node TO plainpost_restore_admin WITH INHERIT TRUE, SET TRUE;

GRANT CONNECT ON DATABASE plainpost_central TO plainpost_central;
GRANT CONNECT ON DATABASE plainpost_central TO plainpost_backup;
GRANT CONNECT ON DATABASE plainpost_sync_node TO plainpost_sync_node;
GRANT CONNECT ON DATABASE plainpost_sync_node TO plainpost_backup;
GRANT CONNECT ON DATABASE plainpost_sync_node TO plainpost_restore_admin;

\connect plainpost_central

REVOKE ALL ON SCHEMA public FROM PUBLIC;
CREATE SCHEMA account;
REVOKE ALL ON SCHEMA account FROM PUBLIC;
GRANT USAGE, CREATE ON SCHEMA account TO plainpost_central;
GRANT USAGE ON SCHEMA account TO plainpost_backup;
GRANT SELECT ON ALL TABLES IN SCHEMA account TO plainpost_backup;
GRANT SELECT ON ALL SEQUENCES IN SCHEMA account TO plainpost_backup;
REVOKE EXECUTE ON ALL FUNCTIONS IN SCHEMA account FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_central REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_central IN SCHEMA account REVOKE ALL ON TABLES FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_central IN SCHEMA account GRANT SELECT ON TABLES TO plainpost_backup;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_central IN SCHEMA account REVOKE ALL ON SEQUENCES FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_central IN SCHEMA account GRANT SELECT ON SEQUENCES TO plainpost_backup;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_central REVOKE ALL ON TABLES FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_central REVOKE ALL ON SEQUENCES FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_central REVOKE ALL ON FUNCTIONS FROM PUBLIC;
ALTER ROLE plainpost_central IN DATABASE plainpost_central SET search_path = account;

\connect plainpost_sync_node

REVOKE ALL ON SCHEMA public FROM PUBLIC;
GRANT USAGE, CREATE ON SCHEMA public TO plainpost_sync_node;
GRANT USAGE ON SCHEMA public TO plainpost_backup;
GRANT SELECT ON ALL TABLES IN SCHEMA public TO plainpost_backup;
GRANT SELECT ON ALL SEQUENCES IN SCHEMA public TO plainpost_backup;
REVOKE EXECUTE ON ALL FUNCTIONS IN SCHEMA public FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_sync_node REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_sync_node IN SCHEMA public REVOKE ALL ON TABLES FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_sync_node IN SCHEMA public GRANT SELECT ON TABLES TO plainpost_backup;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_sync_node IN SCHEMA public REVOKE ALL ON SEQUENCES FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_sync_node IN SCHEMA public GRANT SELECT ON SEQUENCES TO plainpost_backup;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_sync_node REVOKE ALL ON TABLES FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_sync_node REVOKE ALL ON SEQUENCES FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE plainpost_sync_node REVOKE ALL ON FUNCTIONS FROM PUBLIC;
ALTER ROLE plainpost_sync_node IN DATABASE plainpost_sync_node SET search_path = public;
-- Backstop session timeouts for the runtime role (PG-3). The Node sets its own on every
-- pooled connection (PLAINPOST_NODE_DATABASE_*_TIMEOUT), which take precedence; these
-- bound any other session as this role. Migrate, the tenant archive and the erase
-- paths lift the statement and idle timeouts for themselves.
ALTER ROLE plainpost_sync_node IN DATABASE plainpost_sync_node SET statement_timeout = '60s';
ALTER ROLE plainpost_sync_node IN DATABASE plainpost_sync_node SET lock_timeout = '10s';
ALTER ROLE plainpost_sync_node IN DATABASE plainpost_sync_node SET idle_in_transaction_session_timeout = '60s';
