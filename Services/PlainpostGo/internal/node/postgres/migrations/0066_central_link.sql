-- The Central link (Node-is-the-account design §5, Batch 7): the optional
-- add-on that lets the Node send push through Plainpost's relay. Nothing
-- existing changes.
--
-- node_central_link is the Node's link record (linkwire.StoredLinkKind):
-- link ID, Central origin, the credential, the pinned Central key and the
-- last verified entitlements, encrypted as the other bound singletons.
-- node_push_tokens holds each member iPhone's APNs route as the device sent
-- it (PUT /v1/devices/self/push-token) and the routing handle Central gave
-- it. node_central_link_sync counts recipient changes (generation) against
-- the last one Central acknowledged (synced_generation), the head's members
-- and when a head last removed a member (orders_not_before).
--
-- Rollback: only by going back to the previous image with its release's
-- pre-deploy pg_dump (the ledger refuses an older image on this schema).
-- Never drop these tables under this image: its secret store and readiness
-- need them, and without the ledger row it recreates them at start. To stop
-- using the link with this image, turn notifications off on the Sync Node
-- page (design §10, Batch 7 notes).
CREATE TABLE node_central_link (
  singleton BOOLEAN PRIMARY KEY DEFAULT true CHECK (singleton),
  account_id UUID NOT NULL,
  node_id UUID NOT NULL,
  state_revision BIGINT NOT NULL CHECK (state_revision > 0),
  algorithm TEXT NOT NULL CHECK (algorithm = 'aes-256-gcm+hkdf-sha256-central-link-envelope-v1'),
  payload_nonce BYTEA NOT NULL CHECK (octet_length(payload_nonce) = 12),
  payload_ciphertext BYTEA NOT NULL CHECK (octet_length(payload_ciphertext) BETWEEN 17 AND 131088),
  key_version NUMERIC(20,0) NOT NULL CHECK (key_version > 0 AND key_version <= 18446744073709551615),
  wrap_nonce BYTEA NOT NULL CHECK (octet_length(wrap_nonce) = 12),
  wrapped_data_key BYTEA NOT NULL CHECK (octet_length(wrapped_data_key) = 48),
  created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  UNIQUE (payload_nonce),
  UNIQUE (key_version, wrap_nonce)
);

CREATE TABLE node_push_tokens (
  account_id UUID NOT NULL,
  device_id UUID NOT NULL,
  apns_token BYTEA NOT NULL CHECK (octet_length(apns_token) BETWEEN 1 AND 128),
  apns_topic TEXT NOT NULL CHECK (octet_length(apns_topic) BETWEEN 1 AND 255),
  apns_environment TEXT NOT NULL CHECK (apns_environment IN ('production', 'sandbox')),
  agreement_public_key BYTEA NOT NULL CHECK (octet_length(agreement_public_key) = 65),
  trust_epoch BIGINT NOT NULL CHECK (trust_epoch > 0),
  trust_revision BIGINT NOT NULL CHECK (trust_revision > 0),
  trust_head BYTEA NOT NULL CHECK (octet_length(trust_head) = 32),
  routing_handle BYTEA CHECK (routing_handle IS NULL OR octet_length(routing_handle) = 32),
  active BOOLEAN NOT NULL DEFAULT TRUE,
  created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (account_id, device_id)
);

CREATE TABLE node_central_link_sync (
  account_id UUID PRIMARY KEY,
  generation BIGINT NOT NULL DEFAULT 0 CHECK (generation >= 0),
  synced_generation BIGINT NOT NULL DEFAULT 0 CHECK (synced_generation >= 0),
  -- The members of the last trust head written, and when a head last
  -- removed one of them: Central refuses a deletion order issued before it.
  members UUID[],
  orders_not_before TIMESTAMPTZ,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
