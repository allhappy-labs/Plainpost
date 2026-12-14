-- Durable RSVP and organizer-update delivery. Frozen provider/MIME payloads are
-- written once at admission and are immutable; only step state, result code,
-- Sent-copy progress, attempts, and the lease change afterwards.
ALTER TABLE node_calendar_operations
 ADD COLUMN frozen_operation BYTEA,
 ADD COLUMN intent_digest BYTEA,
 ADD COLUMN hidden_provider_id TEXT,
 ADD COLUMN sent_copy TEXT NOT NULL DEFAULT '',
 ADD COLUMN attempts BIGINT NOT NULL DEFAULT 0,
 ADD CONSTRAINT node_calendar_operation_frozen_bound CHECK(frozen_operation IS NULL OR octet_length(frozen_operation)<=12582912),
 ADD CONSTRAINT node_calendar_operation_intent_valid CHECK((frozen_operation IS NULL AND intent_digest IS NULL) OR (frozen_operation IS NOT NULL AND octet_length(intent_digest)=32)),
 ADD CONSTRAINT node_calendar_operation_hidden_valid CHECK(hidden_provider_id IS NULL OR (frozen_operation IS NOT NULL AND octet_length(hidden_provider_id) BETWEEN 1 AND 4096)),
 ADD CONSTRAINT node_calendar_operation_attempts_valid CHECK(attempts>=0),
 ADD CONSTRAINT node_calendar_operation_sent_copy_valid CHECK(sent_copy IN ('','not_applicable','provider_managed','appended','observed','missing','unknown'));

CREATE INDEX node_calendar_operation_work ON node_calendar_operations(lease_until,created_at)
 WHERE frozen_operation IS NOT NULL AND (calendar_state IN ('pending','in_flight','uncertain') OR delivery_state IN ('pending','in_flight'));
CREATE INDEX node_calendar_operation_intent ON node_calendar_operations(account_id,intent_digest) WHERE intent_digest IS NOT NULL;
CREATE INDEX node_calendar_operation_hidden ON node_calendar_operations(account_id,connection_id,hidden_provider_id) WHERE hidden_provider_id IS NOT NULL;

CREATE OR REPLACE FUNCTION node_calendar_operation_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF ROW(NEW.account_id,NEW.operation_id,NEW.connection_id,NEW.connection_generation,NEW.request_digest,NEW.command,NEW.request_body,NEW.delivery_owner,NEW.created_at,NEW.resolved_event,NEW.frozen_operation,NEW.intent_digest,NEW.hidden_provider_id)
 IS DISTINCT FROM ROW(OLD.account_id,OLD.operation_id,OLD.connection_id,OLD.connection_generation,OLD.request_digest,OLD.command,OLD.request_body,OLD.delivery_owner,OLD.created_at,OLD.resolved_event,OLD.frozen_operation,OLD.intent_digest,OLD.hidden_provider_id) THEN
  RAISE EXCEPTION 'immutable calendar operation' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;

-- A repeated click under a new operation ID for the same current intent replays
-- the canonical operation. Each alias keeps its caller's exact request digest.
CREATE TABLE node_calendar_operation_aliases (
 account_id UUID NOT NULL, operation_id TEXT NOT NULL CHECK(length(operation_id) BETWEEN 1 AND 128),
 canonical_id TEXT NOT NULL, request_digest BYTEA NOT NULL CHECK(octet_length(request_digest)=32),
 PRIMARY KEY(account_id,operation_id),
 FOREIGN KEY(account_id,canonical_id) REFERENCES node_calendar_operations(account_id,operation_id) ON DELETE CASCADE
);
