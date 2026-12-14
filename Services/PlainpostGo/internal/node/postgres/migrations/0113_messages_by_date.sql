-- plainpost:expand
-- plainpost:no-transaction
-- A device's first sync reads the account's messages newest first, a page at
-- a time. No index gave that order: every page selected all of the account's
-- messages and sorted them to return fifty, so a first sync cost the square
-- of the mailbox, and a large account's pages each took seconds.
--
-- With this index a page walks the account's messages in order and stops at
-- its limit. Built CONCURRENTLY, so the Node keeps serving while a large
-- table is indexed. The DROP removes what an interrupted build left behind
-- (an invalid index that IF NOT EXISTS would keep); run again after a
-- complete build it only rebuilds the index.
--
-- The tenant leads, as on every tenant table's index: the tenant policy gives
-- every runtime read its tenant, and the walk is in order under it.
DROP INDEX CONCURRENTLY IF EXISTS node_messages_account_received;
CREATE INDEX CONCURRENTLY IF NOT EXISTS node_messages_account_received ON node_messages (tenant_id, account_id, received_at DESC, id);
