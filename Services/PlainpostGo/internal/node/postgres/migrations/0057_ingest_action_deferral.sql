-- A Node action whose mailbox lane is down (the runtime stopping or not yet ready, the
-- session owner replaced) waits without using an attempt, as a rule decision does. This is
-- when it first waited; a real provider try clears it, and it fails a day after it was set.
ALTER TABLE node_ingest_actions ADD COLUMN deferred_since TIMESTAMPTZ;
