CREATE TABLE node_mail_calendar_parts (
 account_id UUID NOT NULL, message_id TEXT NOT NULL, path TEXT NOT NULL CHECK(octet_length(path) BETWEEN 1 AND 512),
 method TEXT NOT NULL CHECK(octet_length(method)<=32), content_type TEXT NOT NULL CHECK(octet_length(content_type)<=4096),
 payload BYTEA CHECK(octet_length(payload)<=2097152),
 PRIMARY KEY(account_id,message_id,path),
 FOREIGN KEY(account_id,message_id) REFERENCES node_messages(account_id,id) ON DELETE CASCADE
);
CREATE TABLE node_calendar_invitations (
 account_id UUID NOT NULL, message_id TEXT NOT NULL, invitation_id TEXT NOT NULL,
 uid TEXT NOT NULL CHECK(octet_length(uid)<=512), invitation BYTEA NOT NULL CHECK(octet_length(invitation)<=3145728),
 PRIMARY KEY(account_id,message_id,invitation_id),
 FOREIGN KEY(account_id,message_id) REFERENCES node_messages(account_id,id) ON DELETE CASCADE
);
CREATE INDEX node_calendar_invitations_identity ON node_calendar_invitations(account_id,uid);
CREATE TABLE node_calendar_invitation_jobs (
 account_id UUID NOT NULL, message_id TEXT NOT NULL, state TEXT NOT NULL DEFAULT 'pending' CHECK(state IN ('pending','done','review')),
 PRIMARY KEY(account_id,message_id),
 FOREIGN KEY(account_id,message_id) REFERENCES node_messages(account_id,id) ON DELETE CASCADE
);
