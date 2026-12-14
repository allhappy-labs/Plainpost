-- plainpost:expand
-- Mailbox credential metadata (team-foundations design §2.6;
-- Protocol/oauth-v1 README, "Credential subject and mailbox"): one non-secret
-- row per mailbox credential, beside the sealed secret it describes. It names
-- the provider (gmail, microsoft, imap), who signed in (the subject's address
-- and a digest of its issuer and ID; a password's subject is the mailbox), the
-- grant (delegated; admin_consented is reserved and no binary writes it yet;
-- password), and who imported it and when. imported_by_person is NULL until
-- the Node's trust chain names persons; imported_by_device is NULL only for an
-- import that ran without a device request (tests, operator tooling).
-- subject_left_at is set when the importing person leaves a team tenant: the
-- account then reads authentication_required with reason
-- credential_subject_left, and its mailboxes stop syncing. A new
-- credential for the mailbox replaces the row and clears it. The row goes with
-- its logical mailbox. Additive: no earlier binary reads or writes it.
CREATE TABLE node_mailbox_credential_meta (
  tenant_id uuid NOT NULL DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  account_id uuid NOT NULL,
  logical_mailbox bytea NOT NULL CHECK (octet_length(logical_mailbox) = 32),
  provider text NOT NULL CHECK (provider IN ('gmail', 'microsoft', 'imap')),
  subject_address text NOT NULL CHECK (octet_length(subject_address) BETWEEN 3 AND 320),
  subject_digest bytea NOT NULL CHECK (octet_length(subject_digest) = 32),
  grant_kind text NOT NULL CHECK (grant_kind IN ('delegated', 'admin_consented', 'password')),
  imported_by_person uuid NULL,
  imported_by_device uuid NULL,
  imported_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  subject_left_at timestamptz NULL,
  PRIMARY KEY (tenant_id, account_id, logical_mailbox),
  FOREIGN KEY (tenant_id, account_id, logical_mailbox) REFERENCES node_logical_mailboxes(tenant_id, account_id, id) ON DELETE CASCADE,
  CHECK (grant_kind <> 'password' OR provider IN ('gmail', 'imap')),
  CHECK (provider <> 'imap' OR grant_kind = 'password'));

-- The offboarding lookup: every credential one person imported.
CREATE INDEX node_mailbox_credential_meta_person ON node_mailbox_credential_meta (tenant_id, imported_by_person) WHERE imported_by_person IS NOT NULL;

-- account_id determines tenant_id, as on every per-account table (0096).
CREATE STATISTICS node_mailbox_credential_meta_tenant_account (dependencies) ON tenant_id, account_id FROM node_mailbox_credential_meta;

ALTER TABLE node_mailbox_credential_meta ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_mailbox_credential_meta FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_mailbox_credential_meta
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());
