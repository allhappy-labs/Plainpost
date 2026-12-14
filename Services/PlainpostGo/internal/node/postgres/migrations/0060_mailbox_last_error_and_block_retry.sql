-- last_error_tag names a mailbox's latest failure, for a retry schedule as
-- well as a block, so status and diagnosis can say why a mailbox is behind.
-- failure_count (reset by a successful page) says whether it is current.
ALTER TABLE node_provider_mailboxes
  ADD COLUMN last_error_tag TEXT,
  ADD CONSTRAINT node_provider_last_error_tag CHECK (last_error_tag IS NULL OR last_error_tag IN ('invalid','unsupported','authentication','permission','not_found','conflict','rate_limited','unavailable','protocol','tls','resource_limit','closed'));

-- Before this version every non-retryable provider failure blocked its
-- mailbox for good, and a blocked mailbox stopped the whole runtime. Now only
-- an authentication failure blocks (until the credential is replaced); the
-- rest retry slowly. Each mailbox blocked by anything else, such as the
-- resource_limit a big mailbox's UID SEARCH or one oversized message used to
-- raise, is retried once at this upgrade. The migration runs once; a failure
-- after it follows the new policy. failure_count is kept.
UPDATE node_provider_mailboxes
SET last_error_tag = blocked_error_tag, blocked_error_tag = NULL, next_attempt_at = NULL
WHERE blocked_error_tag IS NOT NULL AND blocked_error_tag <> 'authentication';
