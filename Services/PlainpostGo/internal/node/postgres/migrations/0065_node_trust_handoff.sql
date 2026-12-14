-- The trust handoff of a Central-rooted account (Node-is-the-account design
-- §7, Batch 6). A member device imports Central's signed handoff receipt;
-- from then on this Node orders the account's trust and no longer follows
-- Central. The row's presence is the ordering mode, so it survives restarts;
-- the v3 activation, node_trust_head and node_current_authority_state are
-- unchanged. receipt_wire is Central's account.trust-handoff-receipt.v1;
-- node_signature is this Node's signature over the record, so a row the Node
-- didn't write is never taken for a handoff.
--
-- Operator rollback (§7.3, only while the head still equals the handoff
-- head, and after Central is unfrozen): DELETE FROM node_trust_handoff; then
-- restart the Node, which follows Central again.
CREATE TABLE node_trust_handoff (
  singleton BOOLEAN PRIMARY KEY DEFAULT true CHECK (singleton),
  account_id UUID NOT NULL,
  node_id UUID NOT NULL,
  receipt_wire BYTEA NOT NULL CHECK (octet_length(receipt_wire) BETWEEN 1 AND 4096),
  imported_by UUID NOT NULL,
  imported_at TIMESTAMPTZ NOT NULL,
  node_signature BYTEA NOT NULL CHECK (octet_length(node_signature) = 64),
  created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
