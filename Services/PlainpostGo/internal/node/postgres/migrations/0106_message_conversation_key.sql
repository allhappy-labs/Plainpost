-- plainpost:expand
-- A message's conversation key (conversation-key-v1; the conversation-state design, §2.2 and
-- §5.2; issue #23): cv1_, cv1s_ or cvl_ and 40 hex digits, a pure function of the message's
-- own stored headers (core/policy/convkey). The projection commit writes it; rows stored before
-- this migration are filled by the Node's conversation key backfill, which recomputes it from
-- rfc_message_id, in_reply_to, message_references, sent_at, from_addresses and subject. NULL
-- until then.
--
-- Expand: the previous binary never reads or writes the column; its projection upsert leaves it
-- as it is, and the backfill fills a row it inserted. NULLs are indexed too, so the backfill finds
-- a tenant's unfilled rows through the index. Built inside the migration transaction at startup,
-- as 0053's node_messages indexes, so the build time scales with node_messages: a concurrent
-- build waits on every other transaction in the database, and two such builds (two schemas
-- migrating at once) deadlock.
ALTER TABLE node_messages ADD COLUMN conversation_key text
  CONSTRAINT node_messages_conversation_key_form CHECK (conversation_key ~ '^(cv1_|cv1s_|cvl_)[0-9a-f]{40}$');
CREATE INDEX node_messages_conversation_key ON node_messages(tenant_id, account_id, conversation_key);
