# node-session-v1 transcripts

`node-session-v1` is the closed private-session wire contract shared by the
Sync Node and native clients. JSON byte fields use unpadded base64url. Every
object rejects unknown or omitted fields. UUIDs use lowercase canonical RFC
4122 spelling. Integer wire values are decimal strings with no leading zero.

`issuedAt` is a real UTC RFC3339 calendar instant with exactly whole-second
precision. IDs are nonzero lowercase RFC4122 UUIDs (versions 1 through 5,
RFC4122 variant). Audiences are ASCII hostname-like values with an optional
nonzero decimal port; methods are one to sixteen ASCII `A`-`Z` bytes; paths are
ASCII origin-form bytes. These rules reject Unicode whitespace and control
bytes. A signed request may carry at most `1_048_576` UTF-8 body bytes and uses
a sequence in `1...UInt64.max`.

Base64url is unpadded and canonical: encoded lengths with a one-character tail
and encodings with nonzero unused trailing bits are rejected. JSON Schema
cannot measure a string's UTF-8 byte length, so the committed acceptance corpus
is checked by the Go and Swift `ValidateRequestBody` protocol helpers using
UTF-8 bytes; it includes an `é` boundary case.

## Framing

Every transcript is the concatenation of ordered fields. Each field is encoded
as a four-byte unsigned big-endian byte length followed by its bytes. The schema
version is the two-byte unsigned big-endian value `1`, then it is itself
length-prefixed like every other field. UUID fields are their 16 raw RFC4122
bytes; counter fields are eight-byte unsigned big-endian values. Times are the
ASCII bytes of their canonical timestamp. No byte field is converted to text
inside a transcript.

The endpoint envelope and the activation request (v2, v3) were the Central
enrollment's; a Node is now set up by the owner's genesis
(`POST /v1/bootstrap/genesis`), and `session-v1.json` keeps their old vectors
only for readers that still check them.

## Signed request

`SignedRequestV1` is `{ "kind": "node.signed-request.v1", "accountID":
"<uuid>", "clientID": "<uuid>", "nodeID": "<uuid>", "trustEpoch":
"<positive decimal>", "audience": "<audience>", "sequence": "<positive
decimal>", "method": "<uppercase method>", "path": "<absolute path>",
"bodySHA256": "<base64url 32-byte digest>", "issuedAt": "<timestamp>",
"signature": "<base64url 64-byte signature>" }`.

`RequestTranscript` fields:

1. `Plainpost.NodeRequest.v1`
2. schema version `1`
3. account ID
4. client ID
5. node ID
6. trust epoch
7. audience UTF-8 bytes
8. sequence
9. method UTF-8 bytes
10. path UTF-8 bytes
11. body SHA-256 bytes
12. issued-at timestamp UTF-8 bytes

The envelope `signature` is deliberately outside `RequestTranscript`; it is a
P-256 signature over those preceding transcript bytes and would be circular if
included.

`path` is the exact transcript-bound HTTP origin-form request target. It has an
optional closed query of `key=value` pairs separated by one `&`; keys start with
ASCII letters, values are ASCII letters/digits/underscore/hyphen. Fragments,
percent encoding, empty pairs, and duplicate separators are rejected.

The vector in `fixtures/session-v1.json` pins all three transcript byte strings
and the SHA-256 digest of the request transcript.

## Sequences

The Node keeps one record per account, client, Node and trust epoch: the last
accepted sequence and its request transcript digest. After the signature,
current authority and the five-minute `issuedAt` window are verified, a request
is accepted only if its sequence is above the record (any sequence starts a
stream with no record), so each value is accepted at most once. A gap is
accepted: clients sign only increasing values, and a Node that lost recent
writes must not wedge a client that already used them. The exact last request
answers `node-sequence-consumed`; any other sequence at or below the record
answers `node-sequence-rejected` (409) with the fixed two-field problem body
and a `Plainpost-Node-Last-Sequence` header naming the record. A client with
nothing pending moves its next sequence past that value, never backward.

Problems typed `about:blank` come from the Node's HTTP front before
authentication (not admitting requests, unknown route) and never consume a
sequence; clients keep the reservation and retry the same request.

## Version handshake

Every request names its client and protocol level (`Plainpost-Client`) and the
features it understands (`Plainpost-Features`); every answer names the Node's
level (`Plainpost-Node`). The headers are not signed. `../node-sync-v1/errors.md`,
"Version handshake", states the rules, and `fixtures/handshake-v1.json` pins
them for Go (`protocol/handshake`) and Swift (`NodeHandshake`).
