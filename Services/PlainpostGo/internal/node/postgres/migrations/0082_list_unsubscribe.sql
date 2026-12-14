-- plainpost:expand
-- A message's List-Unsubscribe (RFC 2369) and List-Unsubscribe-Post
-- (RFC 8058) header values, unfolded, as the provider sent them, sealed under
-- the tenant's data key like the bodies (contentseal.ListUnsubscribe and
-- ListUnsubscribePost, row key account_id, message_id): NULL when the message
-- has none or a value is past 4096 bytes. The client message DTO
-- (listUnsubscribe, listUnsubscribePost) carries them to devices, opened on
-- read. The plaintext twins are never written; they exist so the content
-- backfill reseals the envelopes on a key rotation, as for every sealed
-- column. Rows stored before this migration stay NULL until the provider
-- sync writes them again; a copy without the headers keeps stored ones.
--
-- Expand: the previous binary (0081) never reads or writes the columns; its
-- projection upsert leaves them as they are.
ALTER TABLE node_message_bodies
  ADD COLUMN list_unsubscribe TEXT CHECK (list_unsubscribe IS NULL),
  ADD COLUMN list_unsubscribe_sealed bytea CHECK (list_unsubscribe_sealed IS NULL OR octet_length(list_unsubscribe_sealed) BETWEEN 1+49 AND 4096+49),
  ADD COLUMN list_unsubscribe_post TEXT CHECK (list_unsubscribe_post IS NULL),
  ADD COLUMN list_unsubscribe_post_sealed bytea CHECK (list_unsubscribe_post_sealed IS NULL OR octet_length(list_unsubscribe_post_sealed) BETWEEN 1+49 AND 4096+49);
