-- Durable per-message calendar discovery marker. 'described' messages had
-- their calendar leaves captured at sync; 'discovered' ones completed on-demand
-- BODYSTRUCTURE discovery (including an empty result). Neither is discovered
-- again; attempts bound provider work after failures. Message erasure cascades.
CREATE TABLE node_mail_calendar_discovery (
 account_id UUID NOT NULL, message_id TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('described','discovered','attempted')),
 attempts SMALLINT NOT NULL DEFAULT 0 CHECK(attempts BETWEEN 0 AND 32),
 attempted_at TIMESTAMPTZ,
 PRIMARY KEY(account_id,message_id),
 FOREIGN KEY(account_id,message_id) REFERENCES node_messages(account_id,id) ON DELETE CASCADE
);
-- Messages that already carry calendar descriptors never need discovery.
INSERT INTO node_mail_calendar_discovery(account_id,message_id,state)
 SELECT DISTINCT account_id,message_id,'discovered' FROM node_mail_calendar_parts ON CONFLICT DO NOTHING;
