-- plainpost:expand
-- A notice about the account itself (a recovery key was used) belongs to no
-- mailbox, and must reach an account with none: its event is addressed to an ID
-- derived from the account, so the column no longer names a real mailbox. A
-- mail event still gets its mailbox from the code that writes it, and the
-- account's own foreign key still cascades.
ALTER TABLE node_notification_events DROP CONSTRAINT node_notification_events_account_id_logical_mailbox_fkey;

-- A recovery key's use has its own kind and words.
ALTER TABLE node_notification_events DROP CONSTRAINT node_notification_events_kind_check,
  ADD CONSTRAINT node_notification_events_kind_check CHECK (kind IN ('follow_up_due','snooze_returned','scheduled_send_sent','scheduled_send_failed','scheduled_send_late','service_notice','recovery_key_used'));
