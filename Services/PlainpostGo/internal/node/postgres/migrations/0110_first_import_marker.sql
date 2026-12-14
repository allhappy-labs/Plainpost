-- plainpost:expand
-- An account is "waiting" for devices while its first import is incomplete:
-- it is left out of the delta scope and its snapshot is refused. The Node
-- had no record that the first import ever finished, so it decided from the
-- account's folders: one folder with an incomplete baseline made the whole
-- account wait again. A folder the Node creates itself (Snoozed, Archive), a
-- folder whose UIDVALIDITY changed and any folder added later all start
-- incomplete, so a finished account dropped out of every device's deltas,
-- new Inbox mail included, until that one folder was imported.
--
-- first_import_completed_at records the first time all of the account's
-- synced folders were complete. From then on a folder that is not complete
-- is left out of the scope by itself and the account stays.
ALTER TABLE node_provider_session_configs ADD COLUMN first_import_completed_at timestamptz;

-- Accounts whose folders are all complete now have finished their first
-- import. One with an incomplete folder is left unset: it is either still on
-- its first import, or is set by the commit that completes that folder.
UPDATE node_provider_session_configs AS config
SET first_import_completed_at = clock_timestamp()
WHERE config.enabled
  AND EXISTS (
    SELECT 1 FROM node_provider_mailboxes AS box
    WHERE box.tenant_id = config.tenant_id AND box.account_id = config.account_id
      AND box.logical_mailbox = config.logical_mailbox AND box.active AND box.baseline_state = 'complete')
  AND NOT EXISTS (
    SELECT 1 FROM node_provider_mailboxes AS box
    WHERE box.tenant_id = config.tenant_id AND box.account_id = config.account_id
      AND box.logical_mailbox = config.logical_mailbox AND box.active AND box.baseline_state <> 'complete');
