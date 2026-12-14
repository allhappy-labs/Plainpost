-- The folder worker's rescue sweep reads the snoozes that ended in the last day, newest first
-- (RecentlyFinishedSnoozes). It replaces the failed-only index, which nothing reads any more.
DROP INDEX IF EXISTS node_snoozes_failed;
CREATE INDEX node_snoozes_finished ON node_snoozes(updated_at DESC, job_id) WHERE state IN ('returned','cancelled','failed');

-- One live snooze per conversation: until a snooze's moves land, the conversation still shows
-- in the Inbox, so a second device could snooze it again under another job.
CREATE UNIQUE INDEX node_snoozes_live_thread ON node_snoozes(account_id, logical_mailbox, thread_id)
    WHERE state IN ('awaiting_folder','active','returning');
