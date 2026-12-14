-- The Send Later journal keeps when a send began and, for a refused send, why. A re-run of
-- the job (a lease that expired after the outcome was recorded) then reports the lateness of
-- the actual send and the specific refusal, instead of what the re-run itself sees.
ALTER TABLE node_scheduled_sends
    ADD COLUMN began_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    ADD COLUMN reason TEXT NOT NULL DEFAULT '' CHECK (octet_length(reason) <= 512);
