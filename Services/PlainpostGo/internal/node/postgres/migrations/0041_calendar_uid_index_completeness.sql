-- A stored resource whose UID can be read but whose scheduling identities
-- cannot be fully indexed (RANGE recurrence identity, decode limits, malformed
-- or duplicate identities) is recorded as present but unidentifiable: resolving
-- that UID is a conflict, never "absent".
ALTER TABLE node_calendar_uid_index ADD COLUMN unidentifiable BOOLEAN NOT NULL DEFAULT false;

-- A collection's UID index is complete only after a full enumeration has been
-- committed with the index (checkpoint reset or first synchronization). Until
-- then no response may assume an invitation's event is absent from it.
ALTER TABLE node_calendar_sync_generations ADD COLUMN uid_indexed BOOLEAN NOT NULL DEFAULT false;

-- Calendars the account cannot read (Google free/busy-only shares, CalDAV
-- calendars without the read privilege) are never synchronized or indexed.
ALTER TABLE node_calendar_collections ADD COLUMN unreadable BOOLEAN NOT NULL DEFAULT false;
UPDATE node_calendar_collections col SET unreadable=true FROM node_calendar_connections c
 WHERE c.account_id=col.account_id AND c.id=col.connection_id AND c.provider_kind='google' AND NOT col.sync_collection;
-- A bounded code of the last permanent synchronization failure; such a calendar
-- no longer holds the connection's index pending until a later complete sync.
ALTER TABLE node_calendar_collections ADD COLUMN sync_blocked TEXT NOT NULL DEFAULT '' CHECK(octet_length(sync_blocked)<=64);

-- Rebuild every stored collection from a full enumeration so its index is
-- complete (and marked) after its next synchronization.
UPDATE node_calendar_sync_generations SET checkpoint='';
