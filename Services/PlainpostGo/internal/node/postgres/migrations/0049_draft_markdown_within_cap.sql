-- save_draft may now carry the draft's Markdown source (node_drafts.markdown_body,
-- added in 0009). Source and RFC 5322 bytes together stay within the signed draft
-- cap (clientapi maxRFC5322Bytes, 180 KiB), which keeps the signed operation within
-- maxCanonicalOperationBytes. Nothing wrote markdown_body before, so every row passes.
ALTER TABLE node_drafts
  ADD CONSTRAINT node_drafts_markdown_within_draft_cap
  CHECK (markdown_body IS NULL OR octet_length(markdown_body) + octet_length(rfc5322) <= 184320);
