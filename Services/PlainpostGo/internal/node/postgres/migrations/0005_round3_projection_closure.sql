-- Keep confirmed deletion markers independent from their purged projection and
-- close attachment limits over both upgraded and directly mutated data.
ALTER TABLE node_tombstones
  DROP CONSTRAINT node_tombstones_account_id_message_id_fkey,
  ADD CONSTRAINT node_tombstones_account_fk FOREIGN KEY(account_id) REFERENCES node_accounts(id) ON DELETE CASCADE;

-- Existing confirmed markers must no longer expose their legacy active rows.
DELETE FROM node_messages AS message
  USING node_tombstones AS tombstone
  WHERE message.account_id=tombstone.account_id
    AND message.id=tombstone.message_id
    AND tombstone.provider_confirmed;

DO $$
BEGIN
  IF EXISTS (
    SELECT 1
      FROM node_attachments
      GROUP BY account_id,message_id
      HAVING count(*) > 256
          OR COALESCE(sum(octet_length(part_id) + octet_length(filename) + octet_length(mime) + COALESCE(octet_length(content_digest), 0)), 0) > 65536
  ) THEN
    RAISE EXCEPTION 'node attachment projection exceeds bounded metadata' USING ERRCODE = '23514';
  END IF;
END;
$$;

DROP TRIGGER node_attachment_limits ON node_attachments;
CREATE TRIGGER node_attachment_limits
  AFTER INSERT OR UPDATE OF account_id,message_id,part_id,filename,mime,content_digest ON node_attachments
  FOR EACH ROW EXECUTE FUNCTION node_enforce_attachment_limits();
