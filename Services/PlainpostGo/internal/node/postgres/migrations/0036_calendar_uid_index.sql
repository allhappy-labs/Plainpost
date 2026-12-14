-- Invitation-to-event resolution uses a UID index built from the complete
-- stored resource set at batch publication, independent of browsed windows.
-- Rows are derived from node_calendar_resources and cascade with them.
CREATE TABLE node_calendar_uid_index (
 account_id UUID NOT NULL, connection_id UUID NOT NULL, calendar_id TEXT NOT NULL, provider_id TEXT NOT NULL,
 uid TEXT NOT NULL CHECK(octet_length(uid) BETWEEN 1 AND 512),
 organizer TEXT NOT NULL CHECK(octet_length(organizer)<=512),
 recurrence_key TEXT NOT NULL CHECK(octet_length(recurrence_key)<=128),
 native_recurrence_id TEXT NOT NULL CHECK(octet_length(native_recurrence_id)<=512),
 recurring BOOLEAN NOT NULL, cancelled BOOLEAN NOT NULL,
 PRIMARY KEY(account_id,connection_id,calendar_id,provider_id,uid,organizer,recurrence_key),
 FOREIGN KEY(account_id,connection_id,calendar_id,provider_id) REFERENCES node_calendar_resources(account_id,connection_id,calendar_id,provider_id) ON DELETE CASCADE
);
CREATE INDEX node_calendar_uid_index_lookup ON node_calendar_uid_index(account_id,connection_id,uid);

-- Durable invitation message -> resolved resource identity links. They grant
-- reconciliation targets and the event's related mail thread; message erasure
-- and resource removal cascade them.
CREATE TABLE node_calendar_invitation_events (
 account_id UUID NOT NULL, connection_id UUID NOT NULL, calendar_id TEXT NOT NULL, provider_id TEXT NOT NULL,
 message_id TEXT NOT NULL, invitation_id TEXT NOT NULL CHECK(octet_length(invitation_id) BETWEEN 1 AND 512),
 uid TEXT NOT NULL CHECK(octet_length(uid) BETWEEN 1 AND 512),
 organizer TEXT NOT NULL CHECK(octet_length(organizer)<=512),
 attendee_address TEXT NOT NULL CHECK(octet_length(attendee_address)<=512),
 recurrence_key TEXT NOT NULL CHECK(octet_length(recurrence_key)<=128),
 native_recurrence_id TEXT NOT NULL CHECK(octet_length(native_recurrence_id)<=512),
 sequence NUMERIC(20,0) NOT NULL CHECK(sequence BETWEEN 0 AND 9007199254740991),
 stamp TEXT NOT NULL CHECK(octet_length(stamp)<=128),
 PRIMARY KEY(account_id,connection_id,invitation_id,message_id),
 FOREIGN KEY(account_id,connection_id,calendar_id,provider_id) REFERENCES node_calendar_resources(account_id,connection_id,calendar_id,provider_id) ON DELETE CASCADE,
 FOREIGN KEY(account_id,message_id) REFERENCES node_messages(account_id,id) ON DELETE CASCADE
);
CREATE INDEX node_calendar_invitation_events_resource ON node_calendar_invitation_events(account_id,connection_id,calendar_id,provider_id);

-- Index every already stored resource: the next refresh enumerates each
-- collection completely and republishes all of its resources.
UPDATE node_calendar_sync_generations SET checkpoint='';
