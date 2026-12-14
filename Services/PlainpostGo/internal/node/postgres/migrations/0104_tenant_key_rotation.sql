-- plainpost:expand
-- SEC-5: a tenant's data key can be rotated (operations tenant-key rotate).
-- key_version is the current data key's version (1 for every key stored
-- before this migration). A rotation stores a new data key, wrapped by the
-- same Transit key, as version key_version + 1 and keeps the key it replaced
-- in previous_wrapped_key / previous_key_version, so content and secrets
-- sealed under it still open while they are resealed; the rotation drops the
-- previous key once nothing is sealed under it. rotated_at is when the
-- current key became current, so a resumed rotation knows how long running
-- processes have had to load it. A binary from before this migration reads
-- only wrapped_key: it must not run against a tenant that was rotated, which
-- the rotate command is documented to need (every process on this release).
ALTER TABLE node_tenant_keys
  ADD COLUMN key_version bigint NOT NULL DEFAULT 1,
  ADD COLUMN previous_wrapped_key text,
  ADD COLUMN previous_key_version bigint,
  ADD COLUMN rotated_at timestamptz,
  ADD CONSTRAINT node_tenant_keys_key_version CHECK (key_version >= 1),
  ADD CONSTRAINT node_tenant_keys_previous CHECK (
    (previous_wrapped_key IS NULL AND previous_key_version IS NULL)
    OR (previous_wrapped_key IS NOT NULL AND previous_key_version IS NOT NULL
        AND previous_key_version >= 1 AND previous_key_version < key_version
        AND octet_length(previous_wrapped_key) BETWEEN 12 AND 512 AND previous_wrapped_key LIKE 'vault:v%:%'));
