-- The finished-record cleanup (package retention) deletes, every hour and a batch at a
-- time, finished rows older than the retention window, oldest first. These partial
-- indexes hold only finished rows, by the time each table's cleanup orders on, so a pass
-- reads the expired rows instead of scanning tables that grow with mail and feature use.
-- Snoozes already have one (node_snoozes_finished, 0056); follow-ups, Send Later journals
-- and rule runs grow only with user actions and stay small.
CREATE INDEX node_scheduled_jobs_finished ON node_scheduled_jobs(updated_at)
    WHERE state IN ('done','failed','cancelled');
CREATE INDEX node_ingest_actions_finished ON node_ingest_actions(completed_at)
    WHERE state IN ('done','failed');
CREATE INDEX node_ingest_notification_suppressions_created ON node_ingest_notification_suppressions(created_at);
CREATE INDEX node_rule_message_actions_finished ON node_rule_message_actions(updated_at)
    WHERE state IN ('done','failed','skipped');
CREATE INDEX node_notification_events_published ON node_notification_events(published_at)
    WHERE published_at IS NOT NULL;
CREATE INDEX node_notification_publications_terminal ON node_notification_publications(created_at)
    WHERE terminal;
