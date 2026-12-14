-- Memberships are looked up by message: mirror coordinates read every
-- membership of up to 200 message IDs, search probes for an active membership
-- of each candidate message, and deleting a node_messages row cascades through
-- the (account_id,message_id) foreign key. The primary key leads with the
-- logical/provider mailbox, so none of these lookups had a usable index.
CREATE INDEX node_memberships_message
  ON node_memberships(account_id,message_id);
