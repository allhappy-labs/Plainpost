-- An unconfirmed anti-resurrection marker is caller-configured but must not
-- outlive its own creation window. Cap legacy rows before making the bound
-- fail-closed for direct SQL as well as repository writes.
UPDATE node_tombstones
  SET purge_at = LEAST(purge_at, created_at + interval '90 days'),
      retained_until = LEAST(retained_until, created_at + interval '90 days')
  WHERE NOT provider_confirmed
    AND (
      purge_at > created_at + interval '90 days'
      OR retained_until > created_at + interval '90 days'
    );

ALTER TABLE node_tombstones
  ADD CONSTRAINT node_tombstone_unconfirmed_created_bounds CHECK (
    provider_confirmed OR (
      purge_at <= created_at + interval '90 days'
      AND retained_until <= created_at + interval '90 days'
    )
  );
