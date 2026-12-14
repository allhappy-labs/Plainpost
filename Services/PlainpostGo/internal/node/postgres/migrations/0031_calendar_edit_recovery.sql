-- Resource identity for admitted edits must outlive bounded projection windows.
-- Contains only an internal Event identity/revision and refresh coordinates;
-- credentials, native request bodies, and provider representations are unchanged.
ALTER TABLE node_calendar_operations ADD COLUMN resolved_event BYTEA;
ALTER TABLE node_calendar_operations ADD CONSTRAINT node_calendar_operation_resolved_event_bound
 CHECK(resolved_event IS NULL OR octet_length(resolved_event) <= 65536);

-- Best-effort compatibility for existing journal rows. A vanished or stale-
-- generation mapping cannot safely be reconstructed. Those rows remain NULL,
-- readable but unavailable for replay; the application never redispatches them.
WITH candidates AS (
 SELECT o.account_id,o.operation_id,convert_to(jsonb_build_object(
  'id',e.event_json->'id','key',e.event_json->'key',
  'revision',convert_from(o.command,'UTF8')::jsonb->'revision',
  'start',e.event_json->'start','end',e.event_json->'end',
  'recurring',e.event_json->'recurring')::text,'UTF8') AS snapshot
 FROM node_calendar_operations o
 JOIN (SELECT account_id,connection_id,event_id,convert_from(event,'UTF8')::jsonb AS event_json FROM node_calendar_events) e
  ON e.account_id=o.account_id AND e.connection_id=o.connection_id AND e.event_id=o.event_id
 JOIN node_calendar_connections c ON c.account_id=o.account_id AND c.id=o.connection_id
 WHERE c.enabled AND c.generation=o.connection_generation
  AND convert_from(o.command,'UTF8')::jsonb->'edit' IS NOT NULL
)
UPDATE node_calendar_operations o SET resolved_event=c.snapshot FROM candidates c
WHERE c.account_id=o.account_id AND c.operation_id=o.operation_id AND octet_length(c.snapshot)<=65536;

CREATE OR REPLACE FUNCTION node_calendar_operation_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF ROW(NEW.account_id,NEW.operation_id,NEW.connection_id,NEW.connection_generation,NEW.request_digest,NEW.command,NEW.request_body,NEW.delivery_owner,NEW.created_at,NEW.resolved_event)
 IS DISTINCT FROM ROW(OLD.account_id,OLD.operation_id,OLD.connection_id,OLD.connection_generation,OLD.request_digest,OLD.command,OLD.request_body,OLD.delivery_owner,OLD.created_at,OLD.resolved_event) THEN
  RAISE EXCEPTION 'immutable calendar operation' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
