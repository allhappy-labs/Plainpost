-- plainpost:expand
-- A sign-in with an authorization code (Google, Microsoft) redeems the code
-- at the provider and commits the import. The code is spent then. The Node
-- remembered the redeemed request only in memory, so a device whose answer
-- was lost and whose retry reached a restarted Node sent a spent code and was
-- told to sign in again, though the Node already held the account.
--
-- The import's commit now stores the request's keyed digest here, in its own
-- transaction, with the state it answered and the digest of the credential it
-- sealed. An exact repeat within the provider's code lifetime is answered
-- from this row. Neither the code nor the verifier is stored: the digest is
-- an HMAC under the account's import digest key. Rows are short-lived; each
-- commit deletes the account's old ones.
CREATE TABLE node_provider_authorization_replays (
  tenant_id uuid NOT NULL DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  account_id uuid NOT NULL,
  replay_digest bytea NOT NULL CHECK (octet_length(replay_digest) = 32),
  logical_mailbox bytea NOT NULL CHECK (octet_length(logical_mailbox) = 32),
  state text NOT NULL CHECK (state IN ('created', 'unchanged', 'replaced')),
  credential_digest bytea NOT NULL CHECK (octet_length(credential_digest) = 32),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (tenant_id, account_id, replay_digest),
  FOREIGN KEY (tenant_id, account_id, logical_mailbox) REFERENCES node_logical_mailboxes(tenant_id, account_id, id) ON DELETE CASCADE);

-- account_id determines tenant_id, as on every per-account table (0096).
CREATE STATISTICS node_provider_authorization_replays_tenant_account (dependencies) ON tenant_id, account_id FROM node_provider_authorization_replays;

ALTER TABLE node_provider_authorization_replays ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_provider_authorization_replays FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_provider_authorization_replays
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());
