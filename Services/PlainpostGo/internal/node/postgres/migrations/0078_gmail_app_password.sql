-- plainpost:expand
-- A Gmail account moved with a Google app password (gmail_app_password.v1,
-- POST /v1/mail/providers/gmail/password-import) stays provider kind 'gmail',
-- so every X-GM-EXT-1 behaviour applies; this column says how it signs in.
-- Every row stored before is 'oauth' (the default), and only a Gmail row may
-- say 'app_password'. Such a row keeps oauth_client 'web', which it never
-- uses: an app password needs no Google OAuth client.
--
-- Expand: the previous binary (0077) never reads the column. Rolled back, it
-- would open an app-password row as OAuth and fail to sign in for that one
-- account only, until the upgrade returns.
ALTER TABLE node_provider_session_configs
  ADD COLUMN gmail_authentication text NOT NULL DEFAULT 'oauth' CHECK (gmail_authentication IN ('oauth','app_password')),
  ADD CONSTRAINT node_provider_session_configs_gmail_authentication_kind CHECK (provider_kind = 'gmail' OR gmail_authentication = 'oauth'),
  ADD CONSTRAINT node_provider_session_configs_gmail_app_password_client CHECK (gmail_authentication = 'oauth' OR oauth_client = 'web');
