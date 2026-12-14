-- Reconciliation applies trusted organizer updates to a linked attendee copy.
-- It is independent of response eligibility: an invitation that cannot be
-- reconciled is never queued, and a claimed job that turns out ineligible
-- settles as 'skipped', which never changes the public invitation state.
DO $$
DECLARE constraint_name text;
BEGIN
 FOR constraint_name IN SELECT conname FROM pg_constraint
  WHERE conrelid='node_calendar_invitation_jobs'::regclass AND contype='c' AND pg_get_constraintdef(oid) LIKE '%state%'
 LOOP
  EXECUTE format('ALTER TABLE node_calendar_invitation_jobs DROP CONSTRAINT %I', constraint_name);
 END LOOP;
END $$;
ALTER TABLE node_calendar_invitation_jobs ADD CONSTRAINT node_calendar_invitation_jobs_state_valid
 CHECK(state IN ('pending','uncertain','done','review','skipped'));
-- Work admitted for untrusted invitations could never be reconciled.
UPDATE node_calendar_invitation_jobs j SET state='skipped'
 FROM node_calendar_invitations i
 WHERE i.account_id=j.account_id AND i.message_id=j.message_id AND i.invitation_id=j.invitation_id
 AND j.state IN ('pending','review')
 AND COALESCE(convert_from(i.invitation,'UTF8')::jsonb->>'Trusted','false')<>'true';
