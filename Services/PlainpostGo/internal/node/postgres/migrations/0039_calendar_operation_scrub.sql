-- Possibly delivered responses survive a calendar disconnect as receipts and
-- dedupe identities. Their frozen provider payloads and MIME are scrubbed once;
-- every other admitted value stays immutable.
ALTER TABLE node_calendar_operations ADD COLUMN payload_scrubbed BOOLEAN NOT NULL DEFAULT false;

CREATE OR REPLACE FUNCTION node_calendar_operation_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF ROW(NEW.account_id,NEW.operation_id,NEW.connection_id,NEW.connection_generation,NEW.request_digest,NEW.command,NEW.request_body,NEW.delivery_owner,NEW.created_at,NEW.resolved_event,NEW.intent_digest,NEW.hidden_provider_id)
 IS DISTINCT FROM ROW(OLD.account_id,OLD.operation_id,OLD.connection_id,OLD.connection_generation,OLD.request_digest,OLD.command,OLD.request_body,OLD.delivery_owner,OLD.created_at,OLD.resolved_event,OLD.intent_digest,OLD.hidden_provider_id) THEN
  RAISE EXCEPTION 'immutable calendar operation' USING ERRCODE='23514';
 END IF;
 IF OLD.payload_scrubbed AND NOT NEW.payload_scrubbed THEN
  RAISE EXCEPTION 'immutable calendar operation' USING ERRCODE='23514';
 END IF;
 IF NEW.frozen_operation IS DISTINCT FROM OLD.frozen_operation AND (OLD.payload_scrubbed OR NOT NEW.payload_scrubbed OR NEW.frozen_operation IS NULL) THEN
  RAISE EXCEPTION 'immutable calendar operation' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
