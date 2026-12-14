# Account cryptographic transcripts v1

This document defines the byte-level account-v1 contract used by Swift and Go.
Central's account, session, bootstrap, lifecycle, record and Sync Node
enrollment routes are retired (the cleanup batch); what remains here is the
signed trust history the Node account still carries, the key manifest that
signs Central's documents, and the shared primitives. JSON parsing is only the first validation step: consumers
decode canonical base64url and UInt64 strings, enforce the semantic rules below,
rebuild the exact transcript, and verify the selected signer before accepting
authority.

## Canonical primitives

- `LP(value)` is `U32BE(value.count) || value`. Every field below, including a
  fixed-width integer or nested transcript, is length-prefixed.
- `U16BE`, `U32BE`, and `U64BE` are fixed-width unsigned big-endian integers.
- Every wire UInt64 is a JSON string matching `^[1-9][0-9]{0,19}$`. A semantic
  parser accumulates decimal digits with checked arithmetic and rejects zero,
  leading zeroes, signs, whitespace, fractions, and values above
  `18446744073709551615`. Only the parsed value enters transcripts as `U64BE`.
- A UUID is its 16 RFC 4122 network-order bytes. JSON UUID text is lowercase
  canonical form.
- Protocol strings are exact UTF-8 bytes. Enum values are not normalized.
- Binary JSON values are canonical unpadded base64url: decode strictly, reject
  whitespace or `=`, re-encode, and require byte-for-byte equality.
- A P-256 public key is exactly 65 bytes in SEC1/X9.63 uncompressed form,
  `0x04 || X || Y`. Reject any other prefix/length, coordinates outside the
  field, the point at infinity, and points not on P-256.
- `SHA256(value)` means the 32 raw digest bytes. `HMAC-SHA256` and
  `HKDF-SHA256` use RFC 2104 and RFC 5869 respectively.

### Canonical P-256 signatures

Every account-v1 signature is ECDSA-P256-SHA256 over the complete transcript
bytes. Its wire form is exactly 64 bytes, `I2OSP(r, 32) || I2OSP(s, 32)`; DER is
never accepted. For P-256 group order

```text
n = FFFFFFFF00000000FFFFFFFFFFFFFFFFBCE6FAADA7179E84F3B9CAC2FC632551
```

both `r` and `s` are in `[1, n - 1]`. Signers normalize `s` to
`min(s, n - s)`. Verifiers reject signatures whose `s` is greater than

```text
floor(n / 2) = 7FFFFFFF800000007FFFFFFFFFFFFFFFDE737D56D38BCF4279DCE5617E3192A8
```

## Central bootstrap key trust

Official clients ship an offline P-256 root public key and its `rootKeyID`.
Changing that root requires a signed official-app update. The root is never an
online service key. Online bootstrap-challenge, recovery-authorization, and
trust-pagination keys rotate through bounded, directly root-signed
`CentralBootstrapKeyManifestV1` values.

Manifest entries are strictly sorted by UTF-8 `keyID`, have unique IDs, and
number at most eight. Their validity interval is contained by the manifest
interval. The root-signature transcript is:

```text
LP(UTF8("Plainpost.CentralBootstrapKeyManifest.v1"))
LP(U16BE(1))
LP(UTF8(rootKeyID))
LP(U64BE(manifestVersion))
LP(UTF8(notBefore))
LP(UTF8(expiresAt))
LP(previousManifestDigest or empty)
LP(U16BE(keys.count))
for key in keys:
    LP(UTF8(key.keyID))
    LP(UTF8(key.purpose))
    LP(key.publicKey)
    LP(UTF8(key.notBefore))
    LP(UTF8(key.expiresAt))
    LP(UTF8(key.status))
```

`canonicalSignedBootstrapKeyManifestBytes` appends `LP(rootSignature)`, and
`manifestDigest = SHA256(canonicalSignedBootstrapKeyManifestBytes)`. A client
accepts a manifest only under its shipped root, within its half-open validity
interval `notBefore <= verificationTime < expiresAt`, and after validating
every entry. It persists the highest accepted `(manifestVersion,
manifestDigest)`. A lower version is rollback; the same version with another
digest is equivocation. Any strictly higher root-signed version is accepted
even when intermediate versions were never observed. `previousManifestDigest`
is optional audit metadata only: clients may report a mismatch but never make
it an acceptance dependency. An unknown root ID requires an app update. A
selected key must have the required purpose, status `active`, and a half-open
validity interval containing both current verification time and the signed
object's `issuedAt` or `createdAt`. Expired, future, or revoked keys fail closed.

Before authentication, clients may fetch `GET
/.well-known/plainpost/account-bootstrap-keys`. The closed response contains
one `current` manifest and at most four `overlap` manifests unique by
`(manifestVersion, manifestDigest)`. Each
manifest is independently verified under the shipped offline root; the HTTPS
response and server do not add trust. The service caps the response at 64 KiB,
rate-limits each source to 30 requests per minute with burst 5, and emits an
ETag plus a cache lifetime no later than the current manifest expiry. Clients
may use a cached still-valid manifest during network failure, but never extend
its expiry. The bundled initial manifest is
`fixtures/central-bootstrap-manifest-v1.json`.

## Trust v2

Trust v2 is the team-foundations record and state (`docs/plans/2026-11-19-team-foundations-design.md` §2.3,
§2.4, §7), and the only trust there is: the Sync Node and both apps run it, and trust v1 (its records, states,
group-key packages and history) was deleted with no reader left (the clean break, design §4.6). A record names a person, a kind, an open platform and a role. A state has no group key,
key generation, key commitment or packages (D3), so **a v2 commit is the signed state alone**. Primitives (`LP`,
`U16BE`, `U64BE`, UUID bytes, canonical P-256 signatures) are the ones above. `fixtures/trust-v2.json` pins
every rule below for Go (`protocol/trust/v2_vectors_test.go`) and Swift
(`Tests/PlainpostAccountProtocolTests/TrustV2VectorTests.swift`).

### Record, policy, transition, state

```text
recordTranscript =
LP(UTF8("Plainpost.DeviceTrustRecord.v2")) LP(U16BE(2))
LP(accountIDBytes) LP(U64BE(epoch)) LP(U64BE(revision)) LP(deviceIDBytes)
LP(personIDBytes)           // 16 bytes; the Node record uses the all-zero ID
LP(UTF8(kind))              // device | node | recovery; only node has the zero person
LP(UTF8(platform))          // kind=device: ^[a-z][a-z0-9_]{0,15}$; else ""
LP(UTF8(role))              // admin | member; "" for node
LP(UTF8(suite))             // ^[a-z][a-z0-9-]{0,15}$; "p256-v1" (Suites)
LP(signingKey) LP(agreementKey) LP(signerDeviceIDBytes)

signedRecord = recordTranscript || LP(signature)
recordDigest = SHA256(signedRecord)

policyBytes = LP(UTF8("Plainpost.TrustPolicy.v2")) || LP(UTF8(audience)) || LP(U16BE(noOperatorAdmission ? 1 : 0))

transitionBytes =
    LP(UTF8(kind))
 || LP(U16BE(targetDeviceIDs.count)) || each LP(targetDeviceIDBytes)
 || LP(U16BE(priorRecordDigests.count)) || each LP(deviceIDBytes) || LP(recordDigest)
 || LP(evidenceDigest or empty)

stateTranscript =
LP(UTF8("Plainpost.TrustState.v2")) LP(U16BE(2))
LP(accountIDBytes) LP(U64BE(epoch)) LP(U64BE(revision))
LP(previousCommitDigest or empty)
LP(transitionBytes)
LP(policyBytes)             // every state: the chain's policy, fixed at genesis
LP(U16BE(members.count)) each LP(signedRecord)
LP(signerDeviceIDBytes)

signedState  = stateTranscript || LP(signature)
commitDigest = SHA256(signedState)
```

Signatures use the device signing role: `trust.record.verify` over `recordTranscript`, `trust.state.verify` over
`stateTranscript`; the v2 domain strings keep a v1 signature from ever passing (`v1-transcript-signature-refused`).
`commitDigest` is the chain link (`previousCommitDigest`), the checkpoint and the compare-and-swap identity, with
`(accountID, epoch, revision)`. Every state carries and signs the chain's policy, so the commit digest covers it and
neither a successor nor a checkpoint can change it unsigned. `evidenceDigest` is SHA-256 of the transition's evidence document (a join, a Node's
genesis presentation), which the runtime defines and checks; the chain verifier carries it and does not read it.

### Wire

`account.trust-state.v2` and `account.trust-checkpoint.v2` (`account.schema.json`, `TrustStateV2`,
`TrustCheckpointV2`) are canonical JSON: every object's keys sorted, no whitespace, `null` for an absent digest. A decoder rebuilds the
canonical bytes and compares, so an unknown, duplicate or differently cased key, a non-canonical number, UUID or
base64url, or whitespace is refused. A decoder refuses, in this order, with the first that applies:

1. more than `stateWireMaxBytes` (512 KiB): `cap`;
2. not one strict JSON object: invalid UTF-8, a value outside RFC 8259's grammar (among others a raw control
   character in a string, an escape RFC 8259 does not define, a number with no digit after its `.` or in its
   exponent, anything after the object), nesting 64 deep or more (the top-level object's values are depth 1), a
   duplicate key in any object, or a `\u` escape of an unpaired surrogate (a low half alone, or a high half not
   followed by a low half's escape): `malformed`;
3. a top-level `kind` (matched exactly, case included) that is a v1 kind (`account.trust-state-commit.v1`,
   `account.trust-history-entry.v1`): `version`;
4. any other `kind`, or none: `malformed`;
5. a top-level `members` that is not an array: `malformed`; more than 512 elements, counted before any member or the
   field set is read: `cap`;
6. everything else: `malformed`.

Steps 2-5 read the document's own bytes, not a re-serialisation; the vectors whose state is a JSON string
(`decode-*`) carry those exact bytes, one per grammar rule. **Two keys are the same key when their Unicode scalar
sequences are equal after unescaping** (equal UTF-8 bytes): `"é"` and `"\u00e9"` are one key
(`decode-escaped-duplicate-key-malformed`); canonically equivalent sequences are two, so U+00E9 beside `e` U+0301, or
`K` beside the Kelvin sign U+212A, is no duplicate (`decode-equivalent-keys-version`,
`decode-equivalent-nested-keys-version`, `decode-equivalent-keys-member-count-cap`). No reader normalises a key. Shape rules (`malformed`): exactly the state's fields; non-zero account,
device and signer IDs; members strictly sorted by raw device ID, each with the state's account and epoch and a
revision no later than the state's; targets non-empty, strictly sorted; prior digests strictly sorted by device ID;
`previousCommitDigest` null exactly for `genesis`; `policy` present in every state; kind, platform and role match
their patterns; suite matches `^[a-z][a-z0-9-]{0,15}$` (`suite-pattern-malformed`). A `p256-v1` record's keys are
valid uncompressed P-256 points and differ (`p256-key-not-a-point-malformed`); a record of a suite the decoder does not
know carries each key as 1 to `suiteKeyMaxBytes` (4096) bytes of canonical base64url, which nothing parses
(`unknown-suite-key-too-long-malformed`, `unknown-suite-empty-key-malformed`). Only `node` has the
zero person ID: every other kind, known or not, has a non-zero person. A known kind fixes its fields: `device` has a
platform and a role; `node` has neither; `recovery` has a role and no platform. A kind the decoder does not know is
otherwise only pattern-checked. A verifier given a state built in memory, not decoded, runs these shape checks
first (Go's `ChainV2.Append` decodes the state's canonical encoding; Swift's state types have no public
initialiser, so its states come only from the decoder).

### Authority

| Authority | Who | May sign |
|---|---|---|
| admin | `kind=device`, `role=admin` | admission, revocation, suspension, role-change |
| member | `kind=device`, `role=member` | admission and removal for their own person, with their role |
| recovery | `kind=recovery`, role `admin` or `member` | its own use (`recovery`) |
| node | `kind=node` | admission of a `device` and removal, only where the chain's policy has `noOperatorAdmission: false` |
| none | any other kind or role, or a suite this verifier does not know | nothing |

Every authority but `none` needs a suite the verifier knows (Suites). A platform the verifier does not know is a
device like any other (shown as "Other device"). A record of an unknown kind, role or suite is kept, counted against
the caps (an unknown kind as one of its person's devices; an unknown suite by its kind) and has no authority: it
cannot sign, so a transition it signs is refused (`unknown-kind-signer-rejected`, `unknown-role-signer-rejected`,
`unknown-suite-signer-rejected`), and the chain still verifies (`unknown-suite-member-has-no-authority`). Adding a
signing kind or role therefore raises the protocol level. A new suite does not: a newer client may admit a record of
it while older verifiers go on verifying the chain, and that member signs only where its suite is known.

### Suites

| Suite | Signing key | Agreement key | Signatures |
|---|---|---|---|
| `p256-v1` | 65-byte uncompressed P-256 point | 65-byte uncompressed P-256 point, not the signing key | canonical P-256, low-S |

A suite not in this table is unknown to this verifier (owner decision O2 A, #41): its records are kept and counted,
their keys are opaque bytes that are never parsed or compared with another record's (`unknown-suite-keys-never-compared`),
and they have no authority. Signature fields stay 64 bytes in this version: a state an unknown suite's member signs
is refused (`unauthorized` once it decodes, before any signature is read). An older verifier gives that verdict to
a state a newer member signs as it would to a forgery; the runtime (TF-9) presents it as "update required", not as
tampering.

**A suite added after trust v2 ships never makes a state refused because of its keys.** An older verifier accepts
any state whose unknown-suite keys are 1 to `suiteKeyMaxBytes` bytes of canonical base64url, and a member may admit
such a record for their own person; a newer verifier that refused some of those states would split the chain between
old and new clients. So every later suite's keys fit that frame, and a verifier that knows the suite reads them only
to decide the record's authority: a record whose keys fail the suite's own checks (length, encoding, point or key
validity) or equal any key of another record, of any suite, is kept and counted with no authority, never `malformed`
or `transition-mismatch` (`unknown-suite-other-record-keys-kept`, `unknown-suite-equal-keys-kept`). Only `p256-v1`
refuses a state over its keys (`p256-key-not-a-point-malformed`, `genesis-shared-key-rejected`,
`admit-shared-key-rejected`), because every v2 verifier knows it.

**On a chain whose policy allows operator admission, the operator is effectively an admin.** The Node may admit a
device for an existing person with that person's role, so it can admit a device of its own for an admin person and
then sign as an admin. This is the owner's decision: such chains (self-hosted onboarding, `noOperatorAdmission:
false`) trust their operator as they trust an admin; every operator admission and removal is shown to admins (Admin
notices), who can undo it. A chain that must not trust its operator sets `noOperatorAdmission: true` at genesis.

### Verification

A chain starts at a genesis or at a checkpoint (below). Each state is checked in this order and refused with the
first failing reason:

1. **Decode** (`cap`, `version`, `malformed`), as above.
2. **Link** (`link`). From genesis, the first state is a `genesis` at epoch 1, revision 1. A successor has the head's
   account, epoch and policy, the head's revision plus one, and `previousCommitDigest` equal to the head's
   `commitDigest` (`successor-policy-changed-rejected`; `policy-amendment` is reserved).
3. **Transition** (`refused-transition`). A successor is `admission`, `revocation`, `suspension`, `recovery` or
   `role-change`. `rekey`, `policy-amendment`, `node-move` (reserved) and any other kind are refused.
4. **Signer** (`policy`, `unauthorized`). Genesis: the signer is the state's `device` member with role `admin` and a
   suite the verifier knows (`genesis-unknown-suite-admin-rejected`: the first admin must be able to sign). A
   successor: the signer is a member of the head (it need not survive the state it signs), with the authority above
   for this kind; a Node signer on a chain whose policy has `noOperatorAdmission` is `policy`.
5. **State signature** (`signature`), by the signer's record signing key, low-S.
6. **Member changes** (`transition-mismatch`). Compare the head's members with the state's by device ID: removed,
   added, and changed (same ID, any byte different). Genesis: exactly the admin device and one `node`, both targets,
   no priors. Admission: one added, nothing else. Revocation: one or more removed, nothing else; suspension exactly
   one. Recovery: one added and one or more removed. Role-change: one or more changed, nothing else. Targets are the
   added (admission), removed (removal, recovery) or changed (role-change) IDs, sorted; prior digests are the head
   records of the removed or changed members. Every other member is byte-identical to the head. Genesis: the admin
   device and the Node share no key (`genesis-shared-key-rejected`). Keys are compared between `p256-v1` records
   only, here and in 7, by every verifier of trust v2, whatever suites it knows (Suites).
7. **New and re-signed records** (`transition-mismatch`, then `signature`). Each has the state's revision and the
   state's signer as its signer. An added record is not a `node` (the Node is fixed for the chain's life;
   `node-move` is reserved) and shares no key with a head member. A role-change record keeps every field but its
   role, which differs. Then each signature, by the state's signer.
8. **Act** (`unauthorized`, `transition-mismatch`).
   - Admission. A member admits only for their own person with their role. The Node admits only a `device`
     (`operator-admission-recovery-rejected`, `operator-admission-unknown-kind-rejected`): for an existing person (with
     that person's role, checked in 10) or a new person as `member`. An admin admits anyone.
   - Removal. Never the Node record. A member removes only their own person's records (a device may remove
     itself). An admin or the Node removes any.
   - Recovery. The key is among the removed and the added record is a `device` (`transition-mismatch`). The added
     record is for the key's own person, with the key's role (`recovery-use-role-above-key-rejected`: a member's key
     never adds an admin device); beside the key at most one record is removed, and only a device of the key's
     person while that person has 10 devices (`unauthorized`). The key is used up: it leaves the state. The state
     keeps no list of used keys, so a used key's public bundle could be admitted again as a new recovery record by
     someone with authority to admit for that person; clients generate a fresh key pair for every recovery key, and
     a used key's secret grants nothing until such an admission.
   - Role-change. Signed by an admin (`unauthorized`); the changed records are every record of one non-zero person
     (`transition-mismatch`).
9. **Caps** (`cap`), on the resulting members: exactly one `node`; per person, at most 10 records whose kind is
   neither `node` nor `recovery`, and at most one `recovery`; at most 512 members (the decoder's count). Every record
   but the Node's has a non-zero person (the decoder's rule), so none escapes the per-person caps. A record counts by
   its kind whatever its suite (`unknown-suite-counts-against-person-cap`).
10. **Consistency** (`consistency`), on the resulting members: every record of a non-zero person carries the same
    role; at least one `device` or `recovery` record has role `admin` (no state but an erase leaves zero admins; an
    admin's recovery key alone keeps the team recoverable); a `personal` chain has exactly one person. These rules read
    kind and role only, whatever the suite, so every verifier reaches the same verdict on them.

An accepted state is classified as one act: `genesis`, `admission-own-person`, `admission-new-person`,
`admission-other-person`, `operator-admission`, `removal-own-person`, `removal-other-person`, `operator-removal`,
`recovery`, `role-change`.

### Admin notices (Q1 c)

Members admit and remove their own devices; admins are shown every change no admin signed, and can undo an
admission. The protocol gives that notice as a list per accepted state, each entry `{act, revision, commitDigest,
signerDeviceID, deviceID, personID, kind, platform}`: for an admission signed by a member or the Node, and for a
recovery use by a member's key, one entry for the added record (the undo is an ordinary admin revocation of
`deviceID`); for a removal signed by the Node, one entry per removed record, in device-ID order
(`operator-admission-new-person-as-member`). The activity entry that carries the notice to admins is the Node's
(`activity.v1`, TF-13); an admin's own admission or removal, and a member's removal of their own devices, yield none.

### Checkpoints

A device that verified a chain keeps a checkpoint instead of re-verifying from genesis:

```json
{"accountID":"…","commitDigest":"…","epoch":"1","kind":"account.trust-checkpoint.v2","policy":{"audience":"team","noOperatorAdmission":true},"revision":"…"}
```

A checkpoint is device-local: the device writes it from a chain it verified itself and keeps it in its own store. A
verifier never accepts a checkpoint from a peer, the Node or any other party; a device with no checkpoint of its own
verifies from genesis. It names the chain's policy, which the head signs (every state transcript carries
`policyBytes`). Resuming takes the checkpoint and the head state it names: the head is trusted (it was verified when
the checkpoint was made) once it passes the decoder's shape checks, `SHA256(signedState(head))` equals
`commitDigest`, and its account, epoch, revision and policy match; otherwise the checkpoint is refused (`checkpoint`,
index -1 in the vectors; `checkpoint-policy-mismatch-rejected`). Successors then verify exactly as from genesis, so a
chain verified from genesis and the same chain resumed from any of its checkpoints reach the same head
(`chain-from-genesis`, `checkpoint-resume-same-head`). With no group key, a verifier checks per state the state signature and the
signatures of the added or re-signed records only, plus one byte comparison per surviving member, so a 512-member
state costs a few signature checks, not 512.

### Sizes

The longest canonical `p256-v1` state, 512 members with every kind, platform and role at 16 bytes and a transition
naming all of them, is 428,131 bytes (`TestTrustStateV2LongestFitsWireCap`); `stateWireMaxBytes` is 512 KiB. Records
of a suite with longer keys fit only as far as that allows. The Node's `node_trust_commits.commit_wire` and `entry_wire`, and the trust head's
sealed payload, hold up to 1 MiB from migration `0107_trust_v2_commit_rows.sql` (`commitRowMaxBytes`).

## Trust v2 on the Sync Node

The Node is the account (TF-9): it orders the account's v2 states on its own head, authorizes signed requests
against that head, and serves the chain. `fixtures/node-account-v2.json` pins every document below with a whole
chain (genesis, a device-approved join, the Node's operator admission, a member's own-device join, refused changes,
a recovery key added and used, removals), read by Go's `TestVectorNodeAccountV2` (`protocol/trust`) and Swift's
`PlainpostAccountRuntimeTests/NodeAccountVectorTests`. Every document is canonical JSON (keys in byte order, no whitespace,
base64url without padding, times `YYYY-MM-DDTHH:MM:SSZ`); a decoder re-encodes and compares, and a document of
another kind is refused.

### History entry

```json
{"evidence":<evidence document or null>,"kind":"account.trust-history-entry.v2","state":<account.trust-state.v2>}
```

`state` is the state's canonical wire and `evidence` the evidence document's exact bytes, embedded. `evidence` is
present exactly when the transition names an `evidenceDigest`, which is SHA-256 of those bytes; evidence of a kind
below is the only kind an entry carries. An entry is at most 512 KiB plus 16 KiB. The Node stores the state's wire
as the commit row and the entry beside it (`node_trust_commits`), and seals the head state in `node_trust_head`
(`node.trust-head.v3`, up to 1 MiB).

### Evidence the Node requires

| Transition | Signed by | Evidence | The Node checks |
|---|---|---|---|
| genesis | the admin device | `account.node-genesis-evidence.v2` (required) | the Node record is this Node with the presented keys; the presentation verifies; the setup capability and origin are this Node's; a hosted Node takes only `noOperatorAdmission: true` |
| admission of a device | the offer's creator: a device that authenticates, or the Node for its operator offer | `account.node-join-evidence.v2` (required) | offer and pending record are the Node's own, unused, in time; the added record is the requesting device (`device`, its platform, `p256-v1`, its keys) |
| admission of a recovery key | a device | `account.recovery-member-evidence.v2` (required) | the key signed its binding to this account, this Node, its person and role; the added record is that key |
| revocation, suspension | a device | none | |
| revocation | the Node (setup tool) | `account.node-operator-removal-evidence.v2` (required) | one target, a `device` |
| role-change | an admin | none | |
| recovery | the recovery key, only on `POST /v1/recovery/use` | `account.recovery-use-evidence.v2` (required) | names the key that signed and the device it adds; `issuedAt` within the last hour on a first apply |

Any other admission, or evidence where the table has none, is refused (`refused`). A change that targets the Node is
`node-target`; a recovery on `/v1/trust/commits` is `recovery-refused`. A state signed by a member of a key suite the
Node does not know is `update-required` (422): a newer client signed it, and the Node is the one to update. Only a
state that links to the head (account, epoch, revision head+1, previous commit digest, policy) gets that answer: the
link is checked first, so an unlinked state naming such a signer is the chain's `link` rejection, never
`update-required` (`trust-v2.json`, the `node-append-*` cases); a device applies the same order to the entries it
accepts. Clients treat the same verdict from their own verifier (`unauthorized` on a signer of an unknown suite) as "Update
Plainpost", never as tampering.

Evidence documents (members in byte order):

```text
account.node-genesis-evidence.v2      {accountID, agreementKey, canonicalOrigin, capabilityID, kind, nodeID,
                                       noiseStaticPublicKey, presentationSignature, signingKey}
account.node-join-evidence.v2         {kind, offer, pending, request}
account.node-join-offer.v1            {accountID, createdAt, creatorDeviceID, expiresAt, kind, macKeyDigest, nodeID,
                                       offerID, signature}
account.node-join-request.v2          {accountID, deviceID, issuedAt, kind, label, nodeID, offerID, platform,
                                       publicBundle {agreementKey, signingKey}, signature}
account.node-join-pending.v2          {accountID, deviceID, expiresAt, kind, offerID, receivedAt, requestDigest}
account.node-operator-removal-evidence.v2 {accountID, issuedAt, kind, nodeID, targetDeviceID}
account.recovery-member-evidence.v2   {accountID, deviceID, issuedAt, kind, nodeID, nodeSigningKeyDigest, personID,
                                       publicBundle {agreementKey, signingKey}, role, selfSignature}
account.recovery-use-evidence.v2      {accountID, issuedAt, kind, newDeviceID, recoveryDeviceID}
```

`presentationSignature` is the Node's signature over `Plainpost.SyncNodePresentation.v1` (purpose `genesis`, as
before). The join request carries any v2 device platform (`^[a-z][a-z0-9_]{0,15}$`) and `p256-v1` keys, and is
signed by the joining device (operation `node-join.request.verify`):

```text
LP("Plainpost.NodeJoinRequest.v2") || LP(U16BE(2)) || LP(offerID) || LP(accountID) || LP(nodeID) || LP(deviceID)
|| LP(platform) || LP(signingKey) || LP(agreementKey) || LP(label) || LP(issuedAt)
requestDigest = SHA256(transcript || LP(signature));  requestMAC = HMAC-SHA256(macKey, transcript)
```

The pending record is the Node's: `receivedAt` is its clock when it took the request, `expiresAt` five minutes
later. The offer, the MAC key, the join code and the status proof are unchanged (`Plainpost.NodeJoinOffer.v1`,
`Plainpost.NodeJoinStatus.v1`). A recovery key signs, under `recovery.member.verify`:

```text
LP("Plainpost.RecoveryMember.v2") || LP(U16BE(2)) || LP(accountID) || LP(deviceID) || LP(personID) || LP(role)
|| LP(nodeID) || LP(nodeSigningKeyDigest) || LP(signingKey) || LP(agreementKey) || LP(issuedAt)
```

A recovery use needs no signature beyond the state's: the key signs the state (the use's evidence digest included),
which removes it and adds one `device` for its person with its role (trust v2, Verification 8).

### Who the Node authenticates, and who may ask what

A signed request authenticates when its client is a `device` record of the head with role `admin` or `member` and
suite `p256-v1`; a recovery key, the Node and any record of a kind, role or suite the Node does not know never
authenticate. The request's principal carries the record's person and role; a role change reaches the next request.
A device a stored state removed (a revocation, a suspension or a recovery use) gets `403 device-removed` with a
signed chain page. Who may sign which change is the chain's rule (trust v2, Authority): members admit and remove
their own person's devices; admins anything; the Node admits a device for an existing person with that person's
role (an admin's too, where the policy allows operator admission) or a new person as member, and removes devices.
Erase authorization is admin only (`Protocol/node-sync-v1/erase-authorization.md`).

### Routes

| Route | Body or answer | Kind |
|---|---|---|
| `POST /v1/bootstrap/genesis` | `{entry, kind, label}` | `node.genesis-request.v2` |
| `POST /v1/trust/commits` | `{entry, kind, parent}` | `node.trust-commit-request.v2` |
| `POST /v1/recovery/use` | `{entry, kind, label, parent}` | `node.recovery-use-request.v2` |
| `GET /v1/trust/join-offers/{offerID}` | `{kind, offerID, pending?, request?, requestMAC?, state}` | `node.join-offer-state.v2` |
| `POST /v1/join/requests` | signed receipt `{accountID, deviceID, existingMember, expiresAt, nodeID, offerID, pendingDigest}` (`pendingDigest` = SHA-256 of the pending record's wire) | `node.join-receipt.v2` |
| `GET /v1/trust/chain`, `POST /v1/recovery/chain`, a removed device's 403 | signed page `{accountID, entries, head, labels, more, nodeID, recoveryHold, requestDigest}` of v2 entries | `node.trust-chain-page.v2` |

The other trust documents keep their v1 kinds (join offer registration, join request submission, join status,
descriptor, recovery chain request, recovery confirm, recovery receipt, trust problem). A chain page holds at most 32
entries and at most 4 MiB of them (always at least one), so a page of 512-member states stays within a client's
8 MiB large-response bound; the page a removed device gets on any other route holds at most 640 KiB of entries, one
512-member entry included. A commit or recovery request is at most 1 MiB, the signed session's own body bound.

