-- Device joins for accounts whose trust the Sync Node orders. Nothing here is
-- written while the Node follows Central; older binaries ignore all three
-- tables.
--
-- node_join_offers holds the join codes member devices (or the Node's setup
-- tool) registered. offer_wire is the creator-signed account.node-join-offer.v1;
-- mac_key is the key derived from the code's secret (never the secret); it is
-- zeroed when the offer is used and, by the Node's head watch, within seconds
-- of its expiry. Rows are deleted a day after expiry. used_commit_digest is
-- set, once, in the same transaction as the admission that consumed the offer.
CREATE TABLE node_join_offers (
  offer_id UUID PRIMARY KEY,
  account_id UUID NOT NULL,
  creator_device_id UUID NOT NULL,
  operator BOOLEAN NOT NULL,
  offer_wire BYTEA NOT NULL CHECK (octet_length(offer_wire) BETWEEN 1 AND 4096),
  mac_key BYTEA NOT NULL CHECK (octet_length(mac_key) = 32),
  expires_at TIMESTAMPTZ NOT NULL,
  used_commit_digest BYTEA CHECK (used_commit_digest IS NULL OR octet_length(used_commit_digest) = 32),
  created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);

CREATE INDEX node_join_offers_expires_at ON node_join_offers(expires_at);

-- One verified join request per offer: the device-signed request, its MAC and
-- the Node's account.pending-device.v1 record of it.
CREATE TABLE node_pending_devices (
  offer_id UUID PRIMARY KEY REFERENCES node_join_offers(offer_id) ON DELETE CASCADE,
  account_id UUID NOT NULL,
  device_id UUID NOT NULL,
  request_wire BYTEA NOT NULL CHECK (octet_length(request_wire) BETWEEN 1 AND 4096),
  request_mac BYTEA NOT NULL CHECK (octet_length(request_mac) = 32),
  pending_wire BYTEA NOT NULL CHECK (octet_length(pending_wire) BETWEEN 1 AND 8192),
  expires_at TIMESTAMPTZ NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);

-- Device labels the Node serves with the chain. They are not secret from the
-- Node and are not part of the signed chain.
CREATE TABLE node_device_labels (
  account_id UUID NOT NULL,
  device_id UUID NOT NULL,
  label TEXT NOT NULL CHECK (octet_length(label) BETWEEN 1 AND 128),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (account_id, device_id)
);
