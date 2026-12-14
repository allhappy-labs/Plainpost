-- Review hardening keeps the accepted v1-v3 migration history immutable while
-- making singleton, deletion, delivery, and attachment invariants durable.
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM node_accounts WHERE singleton IS NOT TRUE) THEN
    RAISE EXCEPTION 'node account singleton sentinel contains a non-true value' USING ERRCODE = '23514';
  END IF;
END;
$$;
ALTER TABLE node_accounts
  ADD CONSTRAINT node_account_singleton_value CHECK (singleton);

ALTER TABLE node_tombstones
  ADD COLUMN confirmed_at TIMESTAMPTZ;
UPDATE node_tombstones
  SET confirmed_at=created_at
  WHERE provider_confirmed AND confirmed_at IS NULL;
ALTER TABLE node_tombstones
  DROP CONSTRAINT node_tombstone_confirmed_due,
  ADD CONSTRAINT node_tombstone_confirmation_state CHECK (
    (provider_confirmed AND confirmed_at IS NOT NULL AND purge_at <= confirmed_at + interval '24 hours')
    OR (NOT provider_confirmed AND confirmed_at IS NULL)
  );

-- v1/v2 watermarks lack mailbox and epoch coordinates. They cannot be safely
-- mapped to a committed delivery baseline, so they are discarded and each
-- current mailbox establishes a fresh silent baseline after upgrade.
DELETE FROM node_notification_watermarks;
ALTER TABLE node_notification_watermarks
  ADD COLUMN logical_mailbox BYTEA,
  ADD COLUMN provider_mailbox_id TEXT,
  ADD COLUMN epoch NUMERIC(20,0);
ALTER TABLE node_notification_watermarks
  ALTER COLUMN logical_mailbox SET NOT NULL,
  ALTER COLUMN provider_mailbox_id SET NOT NULL,
  ALTER COLUMN epoch SET NOT NULL,
  ADD CONSTRAINT node_watermark_logical_mailbox_bytes CHECK (octet_length(logical_mailbox)=32),
  ADD CONSTRAINT node_watermark_provider_mailbox_bytes CHECK (octet_length(provider_mailbox_id) BETWEEN 1 AND 512),
  ADD CONSTRAINT node_watermark_epoch_u64 CHECK (epoch BETWEEN 1 AND 18446744073709551615),
  DROP CONSTRAINT node_notification_watermarks_pkey,
  ADD PRIMARY KEY(account_id,client_id,logical_mailbox,provider_mailbox_id,epoch),
  ADD CONSTRAINT node_watermark_provider_fk FOREIGN KEY(account_id,logical_mailbox,provider_mailbox_id,epoch) REFERENCES node_provider_mailboxes(account_id,logical_mailbox,provider_mailbox_id,epoch) ON DELETE CASCADE;

ALTER TABLE node_attachments
  ADD COLUMN part_id TEXT;
UPDATE node_attachments
  SET part_id='legacy:' || md5(account_id::text || ':' || message_id || ':' || length(filename)::text || ':' || filename || ':' || length(mime)::text || ':' || mime || ':' || size::text);
ALTER TABLE node_attachments
  ALTER COLUMN part_id SET NOT NULL,
  ADD CONSTRAINT node_attachment_part_id_bytes CHECK (octet_length(part_id) BETWEEN 1 AND 512),
  ADD COLUMN hydrated BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN content_digest BYTEA,
  ADD CONSTRAINT node_attachment_hydration_state CHECK ((hydrated AND content_digest IS NOT NULL AND octet_length(content_digest)=32) OR (NOT hydrated AND content_digest IS NULL)),
  DROP CONSTRAINT node_attachments_pkey,
  ADD PRIMARY KEY(account_id,message_id,part_id);

CREATE FUNCTION node_enforce_attachment_limits() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  attachment_count INTEGER;
  metadata_bytes BIGINT;
BEGIN
  PERFORM 1 FROM node_messages WHERE account_id=NEW.account_id AND id=NEW.message_id FOR UPDATE;
  SELECT count(*), COALESCE(sum(octet_length(part_id) + octet_length(filename) + octet_length(mime) + COALESCE(octet_length(content_digest), 0)), 0)
    INTO attachment_count, metadata_bytes
    FROM node_attachments
    WHERE account_id=NEW.account_id AND message_id=NEW.message_id;
  IF attachment_count > 256 OR metadata_bytes > 65536 THEN
    RAISE EXCEPTION 'node attachment projection exceeds bounded metadata' USING ERRCODE = '23514';
  END IF;
  RETURN NULL;
END;
$$;
CREATE TRIGGER node_attachment_limits
  AFTER INSERT OR UPDATE OF part_id,filename,mime,content_digest ON node_attachments
  FOR EACH ROW EXECUTE FUNCTION node_enforce_attachment_limits();
