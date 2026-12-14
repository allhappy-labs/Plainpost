# account-v1

The account protocol shared by the Swift apps and the Go Sync Node: the signed trust chain a Node account carries,
the root-signed key manifests, and the primitives they share.

- `account.schema.json`: the JSON wire of every account-v1 document, and the source of the generated bounds
  (`Sources/PlainpostProtocolTypes/Generated/AccountV1.swift`, `Services/PlainpostGo/protocol/gen/accountv1`;
  regenerate with `python3 Scripts/protocol-codegen/codegen.py`).
- `trust-transcript.md`: the exact bytes every signature and digest covers, and the verification rules.
- `fixtures/`: conformance inputs (`fixtures/README.md` lists them).
- `vectors.schema.json`: the case shapes of the new-style vector files here (`fixtures/trust-v2.json`, `fixtures/root-set-v1.json`).

## Trust v2

Trust v2 (team-foundations design, `docs/plans/2026-11-19-team-foundations-design.md` §2.3, §2.4, §7) is the only
trust: a record names a person, a kind, an open platform and a role, admins hold authority inside the chain, a state
holds up to 512 members, devices resume from their own checkpoints, and there is no group key. `trust-transcript.md`
("Trust v2", "Trust v2 on the Sync Node") and `TrustStateV2`, `TrustCheckpointV2` and `TrustLimitsV2` in the schema
define it; `protocol/account/trust_v2.go`, `protocol/trust/v2_*.go` and `node_v2*.go`,
`Sources/PlainpostAccountProtocol/TrustV2*.swift` and `NodeAccountDocuments.swift` implement it. Trust v1 (its
records, states, group-key packages, history entries and Node documents) was deleted in TF-9 with no reader left: the
owner's data makes a clean break (design §4.6), and a device drops its v1 Keychain items on first launch.
`fixtures/node-account-v2.json` is read by `go test ./protocol/trust -run TestVectorNodeAccountV2` and by
`PlainpostAccountRuntimeTests/NodeAccountVectorTests` (macOS), and written by
`PLAINPOST_WRITE_NODE_ACCOUNT_V2_FIXTURE=1 go test ./protocol/trust -run TestWriteNodeAccountV2Fixture`.

`fixtures/trust-v2.json` is read by `go test ./protocol/trust -run TestVectorTrustV2` and by
`PlainpostAccountProtocolTests/TrustV2VectorTests` on macOS and iOS (`Scripts/test-contracts.sh`), except its
`node-append` cases (the Node-account rule on one entry), which `PlainpostAccountRuntimeTests/NodeAccountVectorTests`
reads on `AccountTrustCoordinator.append` (macOS). It is written by
`PLAINPOST_WRITE_TRUST_V2_FIXTURE=1 go test ./protocol/trust -run TestTrustV2FixtureIsCurrent`, which fails when the
file is stale; edit the expectations there, never the file.

## Offline root set

Central's key manifests are signed by one of two pinned offline roots with equal authority: the primary and a backup
on separate hardware (`docs/plans/2026-11-22-backup-root-design.md`). A manifest names its signer in `rootKeyID`,
which the transcript already binds, so the manifest wire is unchanged. `fixtures/production-root-set.json` is the set
the apps pin. `fixtures/root-set-v1.json` is written by
`PLAINPOST_WRITE_ROOT_SET_FIXTURE=1 go test ./protocol/account -run TestRootSetFixtureIsCurrent` and read by
`TestVectorRootSet`. Its Swift reader is pending.

`fixtures/manifest-refresh-v1.json` pins how a device holds the manifest at runtime (#87, design §6): the bundled one
or a newer one fetched from Central, verified under the pinned roots, versions only going up. Written by
`PLAINPOST_WRITE_MANIFEST_REFRESH_FIXTURE=1 go test ./protocol/account -run TestManifestRefreshFixtureIsCurrent`,
read by `TestVectorManifestRefresh`; the core (`core/bootstrapkeys`) runs these rules and the apps read its result,
so the Swift side is pending.
