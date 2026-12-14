-- The Node is the account and nothing else (cleanup batch, 2026-10-24).
-- Drops what only the deleted Central-era code used: the current-authority
-- exchange's state (0014) and the Batch 6 trust handoff (0065). A database a
-- Central-enrolled Node wrote is refused at start (its activation is not v4),
-- so no row here is ever needed again.
DROP TABLE IF EXISTS node_current_authority_state;
DROP TABLE IF EXISTS node_trust_handoff;
-- Push goes only through the Central link (node_central_link, 0066): the
-- Batch 1 Central notification session (0062) and the Central-registered
-- (PPR2) recipient rows are no longer read or written.
DROP TABLE IF EXISTS node_notification_session;
DROP TABLE IF EXISTS node_notification_recipients;
