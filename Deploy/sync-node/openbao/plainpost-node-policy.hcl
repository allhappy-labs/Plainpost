# Least-privilege OpenBao ACL policy for the Plainpost Sync Node token
# (PLAINPOST_NODE_KEY_PROVIDER=openbao).
#
# The Node makes seven Transit calls on its per-tenant keys
# plainpost-tenant-<tenant ID>: create, read, configure and delete the key,
# datakey/wrapped, decrypt and encrypt. Nothing else is granted.
#
# These paths name the default "transit" mount. When
# PLAINPOST_NODE_OPENBAO_TRANSIT_MOUNT names another mount, rename the leading
# "transit/" of every path below to that mount.
#
# What this policy enforces:
# - OpenBao accepts the glob "*" only at the end of a path, where it matches
#   the rest of the path. The keys rule therefore covers the key itself and
#   its sub-paths, including .../config, which Destroy uses to set
#   deletion_allowed before it deletes the key.
# - allowed_parameters limits every write under the keys rule to the
#   parameters and values the Node sends: type aes256-gcm96, exportable false,
#   allow_plaintext_backup false and deletion_allowed true. A Node token
#   therefore cannot create an exportable key or one of another type, make a
#   key exportable or backup-able through config, import key material or trim
#   key versions; OpenBao answers 403.
# - Rotate takes no parameters and stays allowed. It releases no key
#   material. A deny rule for it would lose to the more specific keys glob.
# - datakey/wrapped returns the new data key only wrapped, never in
#   plaintext (a new tenant, or operations tenant-key rotate), decrypt
#   unwraps it when the Node activates the tenant, and encrypt wraps an
#   unwrapped data key again under the latest Transit key version
#   (operations tenant-key rewrap).

# Create (POST), read (GET), configure (POST .../config) and delete (DELETE).
# A hosted Node uses Deploy/sync-control/openbao/plainpost-node-hosted-policy.hcl
# instead, which has neither "delete" nor deletion_allowed: Sync Control
# destroys hosted tenant keys.
path "transit/keys/plainpost-tenant-*" {
  capabilities = ["create", "read", "update", "delete"]
  allowed_parameters = {
    "type"                   = ["aes256-gcm96"]
    "exportable"             = [false]
    "allow_plaintext_backup" = [false]
    "deletion_allowed"       = [true]
  }
}

# A new tenant data key, returned only wrapped.
path "transit/datakey/wrapped/plainpost-tenant-*" {
  capabilities = ["update"]
}

# Unwrap a tenant data key when the Node activates the tenant.
path "transit/decrypt/plainpost-tenant-*" {
  capabilities = ["update"]
}

# Wrap a tenant data key again under the key's latest version
# (operations tenant-key rewrap, after a Transit key rotation). Transit's own
# rewrap endpoint takes no associated data, which binds each wrapped key to
# its tenant and version, so the rewrap decrypts and encrypts. The token can
# already unwrap every tenant data key (decrypt), so encrypt reveals nothing
# more.
path "transit/encrypt/plainpost-tenant-*" {
  capabilities = ["update"]
}
