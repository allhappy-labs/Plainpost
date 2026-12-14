-- plainpost:expand
-- Trust v2 (Protocol/account-v1/trust-transcript.md, "Trust v2"): a chain
-- holds up to 512 members (team-foundations design, Q2), so one commit's wire
-- can reach 512 KiB and a history entry carries its evidence beside it. The
-- commit and entry rows, and the sealed trust head that embeds the head
-- commit, grow to 1 MiB (account.schema.json TrustLimitsV2 commitRowMaxBytes).
-- Only the upper bounds widen: every row an older binary writes still passes,
-- and an older binary refuses a larger one itself.
ALTER TABLE node_trust_commits
  DROP CONSTRAINT node_trust_commits_commit_wire_check,
  DROP CONSTRAINT node_trust_commits_entry_wire_check,
  ADD CONSTRAINT node_trust_commits_commit_wire_check CHECK (octet_length(commit_wire) BETWEEN 1 AND 1048576),
  ADD CONSTRAINT node_trust_commits_entry_wire_check CHECK (entry_wire IS NULL OR octet_length(entry_wire) BETWEEN 1 AND 1048576);

ALTER TABLE node_trust_head
  DROP CONSTRAINT node_trust_head_payload_ciphertext_check,
  ADD CONSTRAINT node_trust_head_payload_ciphertext_check CHECK (octet_length(payload_ciphertext) BETWEEN 17 AND 1048592);
