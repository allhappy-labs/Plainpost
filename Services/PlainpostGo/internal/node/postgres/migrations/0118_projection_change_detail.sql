-- 0118: a published change says when it changed only flags (issue #55, NA-4, MR-P3).
--
-- A change of a message's flags or labels was published as a plain upsert, so every device fetched the whole
-- message again to learn that it had been read. flags_only marks such a change; a device then reads the message's
-- coordinates instead. A removal now also names the message that left the mailbox, in message_id, which the table
-- already allowed for every kind: a device re-coordinates that one message where it used to audit every message it
-- had linked. Rows written before this migration keep flags_only false and a removal without a message, and are
-- read as before.
ALTER TABLE node_projection_changes ADD COLUMN flags_only BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE node_projection_changes ADD CONSTRAINT node_projection_changes_flags_only_upsert CHECK (NOT flags_only OR change_kind='upsert');
