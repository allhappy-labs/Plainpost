-- One durable strict-order stream per authenticated client, Node, and trust
-- epoch. Numeric(20,0) preserves the full nonzero UInt64 contract without
-- retaining payload material.
CREATE TABLE node_client_sequences (
  account_id UUID NOT NULL,
  client_id UUID NOT NULL,
  node_id UUID NOT NULL,
  trust_epoch NUMERIC(20,0) NOT NULL CHECK (trust_epoch BETWEEN 1 AND 18446744073709551615),
  last_sequence NUMERIC(20,0) NOT NULL CHECK (last_sequence BETWEEN 1 AND 18446744073709551615),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (account_id, client_id, node_id, trust_epoch)
);
