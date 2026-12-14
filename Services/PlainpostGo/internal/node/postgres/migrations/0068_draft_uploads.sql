-- Drafts above the signed inline cap (clientapi maxRFC5322Bytes, 180 KiB: the iPhone send
-- of a 560 KB photo) reach the Node as a chunked draft upload. The signed save_draft then
-- names the bytes by SHA-256 and size only, so no large content travels inside a signed
-- operation (256 KiB) or one request (1 MiB).
--
-- An upload is account-scoped (any device of the account may finish or use it) and keyed
-- by the content it promises: (digest, total_bytes). It lives 24 hours. completed_at is set
-- only once every chunk is present and the assembled bytes hash to digest; a mismatch
-- deletes the upload. Chunks are separate rows, so storing one never rewrites the others.
CREATE TABLE node_draft_uploads (
  account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
  digest BYTEA NOT NULL CHECK (octet_length(digest) = 32),
  total_bytes BIGINT NOT NULL CHECK (total_bytes BETWEEN 1 AND 36700160),
  created_at TIMESTAMPTZ NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL,
  completed_at TIMESTAMPTZ,
  CONSTRAINT node_draft_uploads_lifetime CHECK (expires_at = created_at + interval '24 hours'),
  CONSTRAINT node_draft_uploads_completed CHECK (completed_at IS NULL OR completed_at >= created_at),
  PRIMARY KEY (account_id, digest, total_bytes)
);

CREATE INDEX node_draft_uploads_expiry ON node_draft_uploads(expires_at);

-- One 512 KiB chunk (clientapi draftUploadChunkBytes) at offset chunk_index * 524288; only
-- the content's last chunk is shorter.
CREATE TABLE node_draft_upload_chunks (
  account_id UUID NOT NULL,
  digest BYTEA NOT NULL,
  total_bytes BIGINT NOT NULL,
  chunk_index INTEGER NOT NULL CHECK (chunk_index >= 0 AND chunk_index::bigint * 524288 < total_bytes),
  content BYTEA NOT NULL,
  CONSTRAINT node_draft_upload_chunks_length CHECK (octet_length(content) = LEAST(524288::bigint, total_bytes - chunk_index::bigint * 524288)),
  PRIMARY KEY (account_id, digest, total_bytes, chunk_index),
  FOREIGN KEY (account_id, digest, total_bytes) REFERENCES node_draft_uploads(account_id, digest, total_bytes) ON DELETE CASCADE
);

-- A draft may now be up to 35 MiB (mail.MaxDraftRFC5322Bytes). The Markdown source keeps
-- its two save_draft forms: inline, source and bytes together within 180 KiB; referenced,
-- the source alone within 96 KiB (clientapi maxReferencedDraftMarkdownBytes). The body
-- column keeps its 1 MiB bound (0003): a larger draft stores a bounded text body.
ALTER TABLE node_drafts
  DROP CONSTRAINT node_drafts_rfc5322_bound,
  DROP CONSTRAINT node_drafts_markdown_within_draft_cap,
  ADD CONSTRAINT node_drafts_rfc5322_within_draft_cap CHECK (octet_length(rfc5322) <= 36700160),
  ADD CONSTRAINT node_drafts_markdown_within_draft_cap
    CHECK (markdown_body IS NULL OR octet_length(markdown_body) + octet_length(rfc5322) <= 184320 OR octet_length(markdown_body) <= 98304);
