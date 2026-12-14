# Plainpost Node Backup Container v2

This document defines the one-account, one-node encrypted backup container.
The backup key is an externally mounted, exactly 32-byte root key, which the
format never persists.

- **v2** (the only version read or written): the container's AES-256-GCM key is
  `HKDF-SHA256(ikm = root, salt = none, info = "Plainpost.SyncNode.KeyPurpose.v1" || 0x00 || "backup-container" || 0x00 || u8(1))`,
  the purpose key of `internal/node/keyderivation` (`DerivePurposeKey(root, "backup-container")`),
  so the root is only ever an HKDF input, as for every other durable consumer.
- **v1** (removed): the root itself was the AES-256-GCM key. Reading v1 was
  removed with SEC-6's root-key cleanup (#11), after the owner cutover erased
  and re-set-up the self-hosted Node, so no v1 backup was left to restore. A
  reader refuses a v1 header with `ErrLegacyContainer` ("backup container v1 is
  no longer supported"), before any key is used; a restore of it fails at
  `reader-open` with the same reason.

Apart from the key, the version byte in the header and the AAD label below,
v1 was identical to v2. Fixtures: `fixtures/backup-v2.json` (written byte for
byte, and read) and `fixtures/backup-v1.json` (refused), both under the test
root key `0102…20`; `backup-v2.json` also records the derived
`containerKeyHex`. Reader: `TestVectorBackupContainer` in
`Services/PlainpostGo/internal/node/backup`.

## Security properties

- Algorithm: AES-256-GCM with its standard 16-byte tag; no compression.
- Every persisted manifest and payload byte is ciphertext. The only visible
  metadata is the fixed format header and random nonce namespace.
- Each writer samples one random 8-byte nonce namespace. GCM nonces are the
  namespace followed by a big-endian 32-bit counter. Counter zero is unused
  and reserved; chunk counters begin at one, the manifest consumes the
  next counter, and the final record consumes the one after that. A writer
  fails before it could reuse a counter.
- Plaintext payload records are at most 4,194,304 bytes.

## Byte framing

All integer fields are unsigned big-endian unless stated otherwise. A `LP(x)`
field is `u32(len(x)) || x`.

```
header := "PLAINPOST-NODE-BACKUP" || u8(version) || nonceNamespace[8]   ; version 2 (1 is refused)
record := u8(type) || u32(counter) || u32(ciphertextLength) || ciphertext
container := header || chunkRecord* || manifestRecord || finalRecord
```

`ciphertext` is a GCM ciphertext including its 16-byte tag. Types are `1` for
the manifest, `2` for a payload chunk, and `3` for the final record. The
manifest record follows all chunks; chunks begin at counter one, and manifest
and final consume the following counters. The reader scans and authenticates
the complete encrypted transcript before it returns a Reader. Reordering,
duplication, omission, truncation, or trailing data fails.

The encrypted canonical manifest is:

```
accountUUID[16] || nodeUUID[16] || trustEpoch u64 || trustCommitDigest[32]
|| nodeSchemaVersion u32 || postgreSQLMajor u16 || createdAtUnixSeconds i64
|| entryCount u32
|| (LP(entryName UTF-8) || entrySize u64 || entryMode u32 || entrySHA256[32]) * entryCount
```

Entries are non-empty UTF-8 names with no NUL, at most 1,024 bytes, sort
strictly by name, and have no duplicates. Entry mode is exactly regular-file
permission mode `0600` (no file-type, group/other, or execute bits). Each
entry SHA-256 digest is non-zero. A manifest has at most 131,072 entries and
its encoded form at most 33,554,432 bytes (32 MiB); a writer refuses a larger
one, since no reader opens it. Binaries before 2026-11 refused more than 4,096
entries or 8 MiB.
`createdAt` is UTC at whole-second precision. Account and node identities are
non-zero canonical UUID values; the trust epoch, schema version, and PostgreSQL
major version are non-zero.

## Authenticated data

Let:

```
baseAAD := LP("Plainpost.NodeBackup.AAD.v2") || LP(header)
manifestDigest := SHA-256(canonicalManifestPlaintext)
prefixDigest := SHA-256(header || chunkRecord* || manifestRecord)
```

The manifest record uses `baseAAD`. A chunk with counter `c` uses:

```
baseAAD || u8(2) || u32(c)
```

The final plaintext is `u32(chunkCount) || prefixDigest`. Its AAD is:

```
baseAAD || u8(3) || u32(finalCounter) || manifestDigest
|| u32(chunkCount) || LP(prefixDigest)
```

The digest deliberately covers every byte before the self-authenticating final
record; including a digest field inside the bytes it hashes is impossible
without a fixed-point construction. The final record is separately GCM
authenticated, and its AAD and plaintext both bind the computed digest and
count. Consequently header, manifest, ordered chunks, final count, and the
complete pre-final container byte stream are cryptographically bound.

## Publication and key custody

The writer creates a random, destination-local staging file with
`O_CREATE|O_EXCL` and mode `0600`. It writes ciphertext with partial-write
handling, fsyncs the file and its directory, then publishes with an atomic
native no-replace rename: `renameatx_np(RENAME_EXCL)` on Darwin and
`renameat2(RENAME_NOREPLACE)` on Linux. Unsupported platforms fail closed.
Any post-rename fsync/cleanup error reports publication uncertainty and never
deletes the visible destination.

An uncertain publication is also a durable, account-bound operator
reservation. Its receipt records the container and manifest digests while the
reservation remains blocking; a restart may clear that reservation only after
the recovery operation re-fsyncs the parent directory and authenticates the
same container, or after an exact operator deletion attestation bound to the
account, backup ID, and reservation revision. File authentication by itself
never upgrades an uncertain publication to verified.

The implementation clears owned key, canonical-manifest, plaintext-chunk, and
intermediate ciphertext buffers where Go permits. Go and its runtime/compiler
do not guarantee that all copies, registers, or garbage-collected allocations
are scrubbed; mounted-key custody and process memory protection remain outside
this format module.
