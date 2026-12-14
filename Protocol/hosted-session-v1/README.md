# hosted-session-v1

Hosted email and passkey sign-in (`docs/plans/2026-11-22-email-passkey-signin-design.md`, §7 and §8): the documents
the apps exchange with Central's `/v1/hosted/sessions/{email,passkey}/…`, `/v1/hosted/passkeys/…`,
`/v1/hosted/identities/…` and `/v1/hosted/sign-in-methods` routes, and the behaviour both sides share around them.

- `fixtures/documents.json`: a document's exact bytes (`wire`) and whether its decoder accepts them. A `request` is
  what an app sends and Central decodes strictly (unknown or missing members, members out of byte order, padded or
  standard base64, a non-canonical UUID or time, an out-of-bounds field: all refused). An `answer` is what Central
  encodes; its refusals are malformed values only, since the apps read answers forward-compatibly (an unknown member
  is set aside). Byte fields are base64url without padding; times are RFC 3339 whole UTC seconds. The three new
  problem codes (`sign_in_refused` 401, `identity_in_use` 409, `last_sign_in_method` 409) are pinned as
  `hosted.problem.v1` documents.
- `fixtures/address.json`: an address → whether it is a sign-in address (`hostedemail.ValidateAddress`: one bare ASCII
  address with a dotted domain, punycode for an international one), the identity's key (`normalized`: lower case,
  nothing else folded, so Gmail dots and `+tags` stay distinct identities), and the masked `label` a sign-in method
  shows (`o•••@example.com`). The key's digest (`HMAC-SHA256(identity pepper, "email" 0x00 normalized)`) stays Central's.
- `fixtures/code-input.json`: what a person typed → the code the app sends: white space and dashes removed, then
  exactly 8 ASCII digits, or `null` (the app answers "That code doesn't work." without sending it).
- `fixtures/next-step.json`: the sign-in sheet's step and Central's answer (a document kind, a problem code, or
  `cancelled` for the system sheet) → the next step and its message; `{address}` is the masked address. Steps:
  `choose` (Apple, email, passkey), `code`, `no-account` (owner decision Q6: ask before creating), `offer-passkey`
  (Q4), `done`, `methods` (Settings › Sign-in methods) and `step-up` (a fresh strong sign-in for a gated change).

- `fixtures/client-headers.json` (#100): what an app tells Central of itself on every hosted request, the Node
  handshake's two headers (`Plainpost-Client: macos/2.0.1 protocol=1`, `Plainpost-Features: hosted_step_up.v1`).
  Central ignores the level; `hosted_step_up.v1` says the app answers `recent_sign_in_required` by stepping up.
- `fixtures/account-settings-gate.json` (#100, Central only): the gate on the warning address and the billing
  portal from those headers. A strong session always; within `SignInChangeWindow` (600 s) when the request
  declares step-up or the global switch (`everyClient`, `hosted.AccountSettingsNeedRecentSignIn`) is on. No
  readable declaration keeps the strong-session-of-any-age rule (an app from before the declaration can't step
  up); a malformed one is read as none, not refused.

Readers: Go `Services/PlainpostHosted/internal/hostedwire/vectors_test.go` (documents, code input, and for the
next-step table that every answer is one Central sends) and `internal/central/hostedemail/vectors_test.go`
(addresses), `internal/central/hosted/client_vectors_test.go` (client headers through `handshake.Client` and
`hosted.DeclaresStepUp`; the gate at a request's start and as the held session's recheck), run by the gate's "go
hosted TestVector*" step. Swift, in the gate's `VECTOR_TESTS` (macOS and
iOS): `Tests/PlainpostUITests/PlainpostSync/HostedSessionWireVectorTests.swift` (documents: Swift builds exactly
the accepted requests and can't build a refused one, and reads the answers as `HostedSyncWire` does; addresses and
code input through `HostedSignInText`; client headers through `NodeHandshake.centralClient`, which `NodeHandshake.central` is for this app) and `HostedSignInNextStepVectorTests.swift` (the next-step table through the
shared `HostedSignInFlow`, which `HostedSignInModel` and the Sign-in Methods model follow).
