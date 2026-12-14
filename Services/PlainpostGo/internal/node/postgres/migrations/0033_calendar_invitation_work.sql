-- Work is a semantic invitation revision, not a message. Copies across MIME
-- parts/messages share one effect; later revisions get distinct durable units.
ALTER TABLE node_calendar_invitation_jobs RENAME TO node_calendar_invitation_jobs_legacy;
CREATE TABLE node_calendar_invitation_jobs (
 account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
 invitation_id TEXT NOT NULL,
 message_id TEXT NOT NULL,
 state TEXT NOT NULL DEFAULT 'pending' CHECK(state IN ('pending','uncertain','done','review')),
 PRIMARY KEY(account_id,invitation_id),
 FOREIGN KEY(account_id,message_id,invitation_id) REFERENCES node_calendar_invitations(account_id,message_id,invitation_id) ON DELETE CASCADE
);
INSERT INTO node_calendar_invitation_jobs(account_id,invitation_id,message_id,state)
 SELECT DISTINCT ON(i.account_id,i.invitation_id) i.account_id,i.invitation_id,i.message_id,
 CASE WHEN j.state='pending' THEN 'pending' ELSE 'review' END
 FROM node_calendar_invitations i JOIN node_calendar_invitation_jobs_legacy j USING(account_id,message_id)
 ORDER BY i.account_id,i.invitation_id,(j.state<>'pending') DESC,i.message_id;
DROP TABLE node_calendar_invitation_jobs_legacy;
