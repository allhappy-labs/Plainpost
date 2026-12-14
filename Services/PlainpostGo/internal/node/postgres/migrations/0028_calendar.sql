-- Calendar content follows the existing Node PostgreSQL content-at-rest policy.
-- Credentials are envelope encrypted in node_secrets, never in these rows.
CREATE TABLE node_calendar_connections (
 account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
 id UUID NOT NULL,
 generation NUMERIC(20,0) NOT NULL CHECK(generation BETWEEN 1 AND 18446744073709551615),
 enabled BOOLEAN NOT NULL,
 provider_kind TEXT NOT NULL CHECK(provider_kind IN ('google','caldav')),
 endpoint TEXT NOT NULL DEFAULT '', username TEXT NOT NULL DEFAULT '',
 sending_mailbox BYTEA, attendee_address TEXT NOT NULL DEFAULT '',
 delivery_owner TEXT NOT NULL CHECK(delivery_owner IN ('google','caldav_server','email')),
 PRIMARY KEY(account_id,id),
 FOREIGN KEY(account_id,sending_mailbox) REFERENCES node_logical_mailboxes(account_id,id)
);
CREATE TABLE node_calendar_collections (
 account_id UUID NOT NULL, connection_id UUID NOT NULL, id TEXT NOT NULL CHECK(length(id) BETWEEN 1 AND 512),
 resource_url TEXT NOT NULL, name TEXT NOT NULL, color TEXT NOT NULL, timezone TEXT NOT NULL,
 writable BOOLEAN NOT NULL, scheduling BOOLEAN NOT NULL, sync_collection BOOLEAN NOT NULL,
 visible BOOLEAN NOT NULL DEFAULT true,
 PRIMARY KEY(account_id,connection_id,id), UNIQUE(account_id,id),
 FOREIGN KEY(account_id,connection_id) REFERENCES node_calendar_connections(account_id,id) ON DELETE CASCADE
);
CREATE TABLE node_calendar_resources (
 account_id UUID NOT NULL, connection_id UUID NOT NULL, calendar_id TEXT NOT NULL,
 provider_id TEXT NOT NULL CHECK(length(provider_id) BETWEEN 1 AND 4096),
 provider_kind TEXT NOT NULL CHECK(provider_kind IN ('google','caldav')),
 original_bytes BYTEA NOT NULL, etag TEXT NOT NULL, schedule_tag TEXT NOT NULL,
 tombstone BOOLEAN NOT NULL,
 PRIMARY KEY(account_id,connection_id,calendar_id,provider_id),
 FOREIGN KEY(account_id,connection_id,calendar_id) REFERENCES node_calendar_collections(account_id,connection_id,id) ON DELETE CASCADE
);
-- Bounded projection windows will populate this mapping in Task 6; native
-- commands resolve only opaque event IDs, never provider resource coordinates.
CREATE TABLE node_calendar_events (
 account_id UUID NOT NULL, connection_id UUID NOT NULL, calendar_id TEXT NOT NULL,
 event_id TEXT NOT NULL, provider_id TEXT NOT NULL, recurrence_id TEXT NOT NULL,
 event BYTEA NOT NULL,
 PRIMARY KEY(account_id,event_id),
 FOREIGN KEY(account_id,connection_id,calendar_id,provider_id) REFERENCES node_calendar_resources(account_id,connection_id,calendar_id,provider_id) ON DELETE CASCADE
);
CREATE TABLE node_calendar_invitation_links (
 account_id UUID NOT NULL, connection_id UUID NOT NULL, calendar_id TEXT NOT NULL,
 invitation_id TEXT NOT NULL, message_id TEXT NOT NULL, event_id TEXT NOT NULL,
 invitation BYTEA NOT NULL,
 PRIMARY KEY(account_id,connection_id,invitation_id,message_id),
 FOREIGN KEY(account_id,connection_id,calendar_id) REFERENCES node_calendar_collections(account_id,connection_id,id) ON DELETE CASCADE,
 FOREIGN KEY(account_id,message_id) REFERENCES node_messages(account_id,id) ON DELETE CASCADE
);
-- Staging is deliberately separate from visible resources and complete cursors.
CREATE TABLE node_calendar_sync_staging (
 account_id UUID NOT NULL, connection_id UUID NOT NULL, calendar_id TEXT NOT NULL,
 generation NUMERIC(20,0) NOT NULL CHECK(generation BETWEEN 1 AND 18446744073709551615),
 provider_id TEXT NOT NULL, resource BYTEA NOT NULL,
 PRIMARY KEY(account_id,connection_id,calendar_id,generation,provider_id),
 FOREIGN KEY(account_id,connection_id,calendar_id) REFERENCES node_calendar_collections(account_id,connection_id,id) ON DELETE CASCADE
);
CREATE TABLE node_calendar_sync_generations (
 account_id UUID NOT NULL, connection_id UUID NOT NULL, calendar_id TEXT NOT NULL,
 connection_generation NUMERIC(20,0) NOT NULL CHECK(connection_generation BETWEEN 1 AND 18446744073709551615),
 revision NUMERIC(20,0) NOT NULL CHECK(revision BETWEEN 1 AND 18446744073709551615),
 checkpoint TEXT NOT NULL, completed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(account_id,connection_id,calendar_id),
 FOREIGN KEY(account_id,connection_id,calendar_id) REFERENCES node_calendar_collections(account_id,connection_id,id) ON DELETE CASCADE
);
CREATE TABLE node_calendar_operations (
 account_id UUID NOT NULL, operation_id TEXT NOT NULL CHECK(length(operation_id) BETWEEN 1 AND 128),
 connection_id UUID NOT NULL,
 connection_generation NUMERIC(20,0) NOT NULL CHECK(connection_generation BETWEEN 1 AND 18446744073709551615),
 request_digest BYTEA NOT NULL CHECK(octet_length(request_digest)=32), command BYTEA NOT NULL,
 request_body BYTEA NOT NULL,
 delivery_owner TEXT NOT NULL CHECK(delivery_owner IN ('google','caldav_server','email')),
 calendar_state TEXT NOT NULL CHECK(calendar_state IN ('not_needed','pending','in_flight','confirmed','failed','uncertain')),
 delivery_state TEXT NOT NULL CHECK(delivery_state IN ('not_needed','pending','in_flight','confirmed','failed','uncertain')),
 result_code TEXT NOT NULL DEFAULT '', event_id TEXT NOT NULL, revision TEXT NOT NULL DEFAULT '',
 lease_owner TEXT, lease_until TIMESTAMPTZ,
 provider_receipts BYTEA NOT NULL DEFAULT '',
 created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(account_id,operation_id),
 CHECK((lease_owner IS NULL)=(lease_until IS NULL)),
 FOREIGN KEY(account_id,connection_id) REFERENCES node_calendar_connections(account_id,id) ON DELETE CASCADE
);
CREATE FUNCTION node_calendar_operation_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF ROW(NEW.account_id,NEW.operation_id,NEW.connection_id,NEW.connection_generation,NEW.request_digest,NEW.command,NEW.request_body,NEW.delivery_owner,NEW.created_at)
 IS DISTINCT FROM ROW(OLD.account_id,OLD.operation_id,OLD.connection_id,OLD.connection_generation,OLD.request_digest,OLD.command,OLD.request_body,OLD.delivery_owner,OLD.created_at) THEN
  RAISE EXCEPTION 'immutable calendar operation' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER node_calendar_operation_immutable BEFORE UPDATE ON node_calendar_operations FOR EACH ROW EXECUTE FUNCTION node_calendar_operation_immutable();

ALTER TABLE node_secrets ADD COLUMN calendar_connection UUID;
ALTER TABLE node_secrets DROP CONSTRAINT node_secrets_scope_check;
ALTER TABLE node_secrets DROP CONSTRAINT IF EXISTS node_secrets_secret_kind;
ALTER TABLE node_secrets DROP CONSTRAINT IF EXISTS node_secrets_scope_kind;
ALTER TABLE node_secrets DROP CONSTRAINT IF EXISTS node_secrets_secret_kind_check;
ALTER TABLE node_secrets DROP CONSTRAINT IF EXISTS node_secrets_check;
ALTER TABLE node_secrets DROP CONSTRAINT node_secrets_account_id_logical_mailbox_secret_kind_key;
CREATE UNIQUE INDEX node_secrets_account_mailbox_kind ON node_secrets(account_id,logical_mailbox,secret_kind) NULLS NOT DISTINCT WHERE scope <> 'calendar';
CREATE UNIQUE INDEX node_secrets_calendar_kind ON node_secrets(account_id,calendar_connection,secret_kind) WHERE scope='calendar';
ALTER TABLE node_secrets
 ADD CONSTRAINT node_secrets_scope_check CHECK(scope IN ('account','mailbox','calendar')),
 ADD CONSTRAINT node_secrets_calendar_connection_fk FOREIGN KEY(account_id,calendar_connection) REFERENCES node_calendar_connections(account_id,id) ON DELETE CASCADE,
 ADD CONSTRAINT node_secrets_secret_kind CHECK(secret_kind IN (
 'provider_oauth_credential','provider_oauth_pending_credential','provider_password','node_signing_private_key','node_agreement_private_key',
 'draft_content_key','node_noise_static_private_key','account_matching_key','account_metadata_key','node_central_session_credentials',
 'search_cursor_authentication_key','attachment_blob_root_key','calendar_oauth_credential','calendar_password')),
 ADD CONSTRAINT node_secrets_scope_kind CHECK(
 (scope='account' AND logical_mailbox IS NULL AND calendar_connection IS NULL AND secret_kind IN (
 'provider_oauth_pending_credential','node_signing_private_key','node_agreement_private_key','node_noise_static_private_key',
 'account_matching_key','account_metadata_key','node_central_session_credentials','search_cursor_authentication_key','attachment_blob_root_key')) OR
 (scope='mailbox' AND logical_mailbox IS NOT NULL AND octet_length(logical_mailbox)=32 AND calendar_connection IS NULL AND secret_kind IN ('provider_oauth_credential','provider_password','draft_content_key')) OR
 (scope='calendar' AND logical_mailbox IS NULL AND calendar_connection IS NOT NULL AND calendar_connection <> '00000000-0000-0000-0000-000000000000' AND secret_kind IN ('calendar_oauth_credential','calendar_password')));
