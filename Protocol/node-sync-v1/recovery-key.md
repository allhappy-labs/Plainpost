# Recovery key (`recovery_key.v1`)

Someone who lost every device gets back in with a printed key. The private half
never leaves the page: the Node, Central and Sync Control hold only its public
half, in the chain, and none of them can sign what the routes below need. Trust
rules and transcripts: `Protocol/account-v1/trust-transcript.md`.

Both routes are unauthenticated and proof-signed, and bounded before
authentication as the join routes are. Paused and suspended tenants serve them:
reads and trust aren't gated. Every failure is a `node.trust-problem.v1`.

An ID that is not the head's recovery member, a wrong proof, a stale time and a
Node without a recovery member all answer the same `404 not-found`.

After a restore both routes also answer that `404`. A restored Node's head may hold a key used or
replaced since, and it can't know, so each restore raises a generation (`node_restore_generation`)
and the routes wait for a member device to confirm the head: `POST /v1/trust/recovery-confirm`
`{"head": <checkpoint>, "kind": "node.recovery-confirm-request.v1"}`, signed as any trust route, at
the head the Node holds. A chain page's `recoveryHold` says one is wanted. A device whose head is
ahead re-sends its commits first, as for any rollback, so the removal lands before it confirms.
There is no operator step: someone with no devices left to confirm starts over.

## `POST /v1/recovery/chain`

```json
{"after": <checkpoint>?, "deviceID": "…", "issuedAt": "RFC 3339, whole seconds",
 "kind": "node.recovery-chain-request.v1", "limit": 1-32?, "proof": "base64url"}
```

`proof` is the key's signature, under operation `recovery.chain.verify`, over
`LP("Plainpost.RecoveryChain.v1") || LP(u16(1)) || LP(deviceID) || LP(audience) || LP(issuedAt)`,
where `audience` is the Node's `host:port`, as a signed request binds it, within 5 minutes of the Node's clock. The answer is a Node-signed
`node.trust-chain-page.v1`, as `GET /v1/trust/chain`, whose `requestDigest` is the
SHA-256 of this request's exact body.

## `POST /v1/recovery/use`

```json
{"entry": <account.trust-history-entry.v1>, "kind": "node.recovery-use-request.v1",
 "label": "the new device's label", "parent": <checkpoint>}
```

`entry` carries `account.recovery-use-evidence.v1`. An entry not signed by the
head's recovery member answers `404 not-found`. The parent must be the head
(`409 stale-parent`). The answer is a Node-signed `node.recovery-receipt.v1`
`{accountID, deviceID, epoch, nodeID, trustHead}`. The same entry again answers the
receipt and changes nothing, because a device whose answer was lost has no more
words to rebuild it with: it keeps the entry until it gets an answer.

The commit, the new device's label and the service-notice push to the remaining
devices are one transaction. The use goes through the same ordering as every trust
change, so a Node holding its head holds this too.
