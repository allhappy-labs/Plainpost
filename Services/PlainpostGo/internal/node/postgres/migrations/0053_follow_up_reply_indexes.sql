-- Follow-up reply lookups in the projection (scheduled-mail spec §4.3). When a reminder is
-- created or comes due, the Node looks for its Sent copy (by Message-ID) and for a reply
-- already ingested (In-Reply-To or References naming it, or the same thread), so a reply
-- that arrived before the reminder existed, or that a failed ingest hook missed, is never
-- reported as "No reply". Built inside the migration transaction at startup, before the
-- sync runtime writes, so the build time scales with node_messages.
CREATE INDEX node_messages_rfc_message_id ON node_messages(account_id, rfc_message_id) WHERE rfc_message_id IS NOT NULL;
CREATE INDEX node_messages_thread ON node_messages(account_id, thread_id);
CREATE INDEX node_messages_in_reply_to ON node_messages USING GIN (in_reply_to jsonb_path_ops);
CREATE INDEX node_messages_references ON node_messages USING GIN (message_references jsonb_path_ops);
