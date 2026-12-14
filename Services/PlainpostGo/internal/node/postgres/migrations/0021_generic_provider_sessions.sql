-- Generic provider sessions are durable non-secret transport configuration.
-- Credentials remain mailbox-scoped in node_secrets; this profile is only the
-- endpoint/authentication/policy description consumed by the production
-- provider opener.
ALTER TABLE node_provider_session_configs
  DROP CONSTRAINT node_provider_session_configs_provider_kind_check;

ALTER TABLE node_provider_session_configs
  ADD CONSTRAINT node_provider_session_configs_provider_kind_check
    CHECK(provider_kind IN ('gmail','generic')),
  ADD COLUMN generic_profile JSONB,
  ADD CONSTRAINT node_provider_session_configs_generic_profile_check
    CHECK ((provider_kind = 'generic') = (generic_profile IS NOT NULL));
