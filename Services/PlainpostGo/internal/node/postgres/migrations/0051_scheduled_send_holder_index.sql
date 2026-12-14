-- Finding the scheduled_send job that holds a draft (ScheduledSendHolder) runs on every draft
-- state read and every Send Later schedule. It reads only active scheduled_send jobs of one
-- mailbox, in due order; this keeps that from scanning every job the account ever had.
CREATE INDEX node_scheduled_jobs_active_sends ON node_scheduled_jobs(account_id, logical_mailbox, due_at, id)
    WHERE kind = 'scheduled_send' AND state IN ('scheduled','running');
