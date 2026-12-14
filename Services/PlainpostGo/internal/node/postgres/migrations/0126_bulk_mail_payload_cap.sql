-- plainpost:expand
-- A core bulk intent (#46, bulk_mail_intents.v1): a Node account's large batch change goes to
-- the Node as one bulk_mail job naming up to 5000 message IDs, so a bulk_mail payload may hold
-- 163840 bytes (core/policy/schedule BulkMaxPayloadBytes: the signed schedule_job still fits
-- the mutation request's 262144 canonical bytes). Every other kind keeps 16384
-- (scheduler.MaxPayloadBytes), which the Node also checks before it writes.
-- Expand: only the bulk_mail bound widens. Every row an older binary writes still passes, and
-- an older binary refuses a larger payload itself (it checks 16384 for every kind).
ALTER TABLE node_scheduled_jobs
  DROP CONSTRAINT node_scheduled_jobs_payload_check,
  ADD CONSTRAINT node_scheduled_jobs_payload_check CHECK (
    octet_length(payload) >= 2
    AND octet_length(payload) <= CASE WHEN kind = 'bulk_mail' THEN 163840 ELSE 16384 END
  );
