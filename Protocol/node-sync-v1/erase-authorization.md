# Erase authorization (`erase_authorization.v1`)

A Node that lists `erase_authorization.v1` in `/v1/capabilities` (every Node does, self-hosted
and hosted) signs, for an admin device of its account (trust v2), a short-lived document saying
that this admin device asked for an erase, and naming it. The device sends it with its erase
request. A verifier that pins the Node's ID and signing key (Sync Control, Central) then knows an
admin device asked, so a party that only relays the request cannot erase the account by itself.

The Go verifier is `protocol/eraseauth` (`Verify`); vectors are in
`fixtures/erase-authorization-v1.json` (`vectors` for the document, read by `protocol/eraseauth`;
`routeCases` for who may ask, read by `internal/node/eraseauth`). It is written by
`PLAINPOST_WRITE_ERASE_AUTHORIZATION_FIXTURE=1 go test ./protocol/eraseauth -run TestWriteEraseAuthorizationFixture`.

## Route

- `POST /v1/account/erase-authorization`, ordinary signed-session admission.
  `Content-Type: application/json`, no query, and the body is exactly
  `{"kind":"node-account.erase-authorization-request.v1"}` (no whitespace, no other member).
- Only an admin device may ask (team-foundations design §2.4): a member device gets `403
  unauthorized` (`member-request-refused`). The session middleware refuses removed and unknown
  devices before the route, as it does for every authenticated route (a removed device gets the
  trust problem `device-removed`); it gives the route the device's role from its trust record.
- `200 application/json` with `Cache-Control: no-store`. The body is the document below. Each
  answer is a fresh authorization with a fresh nonce.
- Problems are `node-sync.problem.v1`, with no `reason`:

| Status | Category | When |
| --- | --- | --- |
| 403 | `unauthorized` | No authenticated device (no session principal), or a member device. |
| 405 | `invalid_request` | Not `POST` (`Allow: POST`). |
| 400 | `invalid_request` | A query, or any body other than the exact request. |
| 415 | `invalid_request` | `Content-Type` is not exactly `application/json`. |
| 503 | `unavailable` | The Node can't sign. |

- In a multi-tenant cell each tenant's Node signs with its own Node identity, so one tenant's
  authorization never verifies as another's.

## Document

A Node-signed document (`{"kind","payload","signature"}`, the shape of the Node's other signed
documents): `kind` is `node-account.erase-authorization.v1`, `payload` and `signature` are
base64url without padding. The signature is a low-S P-256 signature, raw `r‖s` (64 bytes), by
the Node's signing key over the `Plainpost.NodeDocument.v1` transcript of kind and payload
(operation `node.document.verify`).

The payload is canonical JSON: keys in byte order, no whitespace, every member present and no
other, byte arrays base64url without padding, times `YYYY-MM-DDTHH:MM:SSZ`.

| Member | Content |
| --- | --- |
| `expiresAt` | `issuedAt` plus 10 minutes, exactly. |
| `issuedAt` | When the Node signed it, whole UTC seconds. |
| `nodeID` | The Node's device ID (lowercase UUID). |
| `nonce` | 32 random bytes. |
| `requesterDeviceID` | The admin device that asked (lowercase UUID), never the Node. |
| `signingKey` | The Node's signing key, uncompressed P-256 (65 bytes). |

## Verifying

A verifier holds the Node's ID and the SHA-256 of its uncompressed signing key (the digest the
join code pins, `signingKeyDigest`). It refuses the document unless every step passes, in order:

1. The document and its payload decode strictly and are canonical (re-encoding gives the
   same bytes), and `kind` is `node-account.erase-authorization.v1`; `requesterDeviceID` is a
   device ID other than `nodeID`.
2. SHA-256 of `signingKey` equals the pinned digest.
3. The signature verifies with `signingKey`.
4. `nodeID` equals the pinned Node ID.
5. `expiresAt` is `issuedAt` plus 10 minutes exactly.
6. `issuedAt` is no more than 30 seconds after the verifier's clock, and the verifier's clock
   is before `expiresAt`.

## Lifetime and reuse

An authorization is good for 10 minutes from `issuedAt`. Signature and time checks alone do not
stop a replay inside that window: a verifier should record each accepted `nonce` (with its
`nodeID`) until `expiresAt` and refuse it a second time. Recording nonces is the verifier's job
(P1-4 for Sync Control); the Node keeps none.
