# Protocol

Shared contracts between the Swift apps (`Sources/`) and the Go Sync Node (`Services/PlainpostGo`): wire schemas,
their fixtures, and behaviour vectors. Each family has its own folder (`node-sync-v1/`, `mail-rules-v1/`, …), and most
have a README of their own. `Scripts/test-contracts.sh` checks all of them in one run (see `docs/testing.md`,
"Contract vectors").

## Behaviour vectors (new families)

Behaviour that exists in both Swift and Go is pinned by vector files that **both** test suites read
([Spec E](../docs/plans/2026-11-07-shared-contracts-spec.md), E1). A new family looks like this:

```
Protocol/<family>/
  vectors.schema.json        JSON Schema for each case's input and expect
  fixtures/<name>.json       one or more vector files
```

A vector file:

```json
{
  "kind": "<family>.vectors",
  "schemaVersion": 1,
  "description": "What this pins and who reads it (Swift test path, Go test path).",
  "source": "go | swift | spec",
  "cases": [
    { "id": "stable-kebab-id", "doc": "one sentence", "input": { }, "expect": { } },
    { "id": "not-met-yet", "doc": "…", "input": { }, "expect": { }, "pending": "A-5" },
    { "id": "node-only-gap", "doc": "…", "input": { }, "expect": { }, "pending": { "go": "A-5" } }
  ]
}
```

- `id` is kebab-case, unique across the family, and never reused. A behaviour change edits `expect` in the same
  commit as the Swift and Go code.
- `source` says where the expectations came from: `swift` means captured from the Swift code the Go core ported
  (Spec A phases 4 and 5). Every such family has its Go reader now; where the Swift implementation is gone
  (search-query-v1, reminder-date-v1, search-results-v1, smart-inbox-rules-v1's mute and block) a new case's
  `expect` is written by hand and must pass in Go and through the bridge.
  The `swift` families (search-query-v1, reminder-date-v1, smart-inbox-rules-v1, message-identity-v1, classifier-v1, draft-render-v1, search-results-v1,
  calendar-draft-v1, calendar-time-v1;
  not body-text-v1, whose fixtures are edited directly) are written by
  `Scripts/generate-swift-captured-vectors.py` from the case lists in `Scripts/contract-vectors/`; `docs/testing.md`
  ("Contract vectors") says how to capture a new case's `expect`.
- `pending` (optional) names what a case waits on. No fixture carries one at the end of Spec A phase 5 (the
  contract-harness self-test's cases aside). A string means neither side meets it yet:
  both readers skip it. `{"go": "A-5"}` or `{"swift": "A-5"}` (or both keys, each with its own reason) names the
  sides that don't: only those skip it, and the other side keeps checking it, so its regressions still fail. Mark
  only the side that misses the case. Readers report how many cases they skipped. An empty string, an empty object or
  an unknown side is refused.
- Keys are exact: an unknown envelope or case key fails both readers and the validator. Integers must fit Int64
  (anything larger is refused, not rounded), and one of 2^53 or more is written as a plain integer, not `1e19`.
- Inputs are plain data. Time is an explicit `now` (RFC 3339 UTC) plus an IANA `timeZone`, and the locale is explicit
  where it matters. No reader looks at the wall clock.
- `vectors.schema.json` puts the case shapes under `$defs.input` and `$defs.expect`; `$defs["<file stem>.input"]` /
  `$defs["<file stem>.expect"]` override them for one fixture file. `validate-vectors.mjs` documents the JSON Schema
  subset it supports, and rejects any other keyword.

Readers:

- Swift: `ProtocolVectors.forEachCase(family:file:)` in `Sources/PlainpostTestSupport/ProtocolVectors.swift`, in an
  iOS-buildable test target. Add the class to `VECTOR_TESTS` in `Scripts/test-contracts.sh`.
- Go: `contracttest.Run(t, family, file, fn)` in `Services/PlainpostGo/protocol/contracttest`, in a test named
  `TestVector…` beside the package under test (a subtest per case id).
- `node Protocol/validate-vectors.mjs` checks every vector file's envelope, ids and schema.

`contract-harness-v1/` is the harness's own self-test family: `self-test.json` runs the readers (including per-side
pending), `loader-v1.json` feeds both loaders whole documents they must accept or refuse. Every new-style family has a
`vectors.schema.json`. Older fixtures keep their own shapes: the validator recognises a new-style file by a `kind`
ending in `.vectors` **and** a `cases` array, and skips the `.vectors` files without `cases` that it lists as
grandfathered (`mail-rules-v1/fixtures/rules-v1.json`); any other such file fails, so a misspelled `cases` can't hide
a file. A `.json` file that isn't valid JSON fails too.

## Generated code

The schemas are the one IDL: `Scripts/protocol-codegen/codegen.py` generates Swift
(`Sources/PlainpostProtocolTypes/Generated/`) and Go (`Services/PlainpostGo/protocol/gen/<package>/`) from them
([Spec E](../docs/plans/2026-11-07-shared-contracts-spec.md), E3). `Scripts/protocol-codegen/families.json` lists
each family:

```json
{
  "name": "node-sync-v1",
  "mode": "constants",
  "schemas": [{ "path": "Protocol/node-sync-v1/node-sync.schema.json", "swift": "NodeSyncV1Schema", "goPrefix": "Sync" }],
  "swift": { "file": "Sources/PlainpostProtocolTypes/Generated/NodeSyncV1.swift" },
  "go": { "dir": "Services/PlainpostGo/protocol/gen/nodesyncv1", "package": "nodesyncv1" }
}
```

Two modes:

- **`constants`**, for the deployed wire families whose codecs stay hand-written (node-sync-v1, node-calendar-v1,
  node-session-v1, account-v1), and conversation-objects-v1 (Go only, not deployed yet: its envelope is checked by
  hand in `core/policy/convobjects`). node-notification-v1 has no JSON schema, so it gets no constants: its bounds stay in
  the hand codecs, pinned by its vectors, until a schema is written for it. It emits every bound (`minLength`,
  `maxLength`, `x-plainpost-maxUtf8Bytes`, `minItems`, `maxItems`, `minimum`, `maximum`, `multipleOf`, an integer
  `const`, the root's `x-plainpost-maxCanonicalBytes`) and every closed string enum's values. Names come from the
  JSON path: the `$def` name, then each property, `Item` for `items`, `Option<i>` for the i-th `oneOf`/`anyOf`/`allOf`
  branch (left out when the other branches are a lone `$ref` or `{"type": "null"}`), then the keyword:
  `#/$defs/address/properties/displayName maxLength` is `NodeSyncV1Schema.addressDisplayNameMaxLength` in Swift and
  `nodesyncv1.SyncAddressDisplayNameMaxLength` in Go; an enum is `…Values` (a `[String]` in Swift, a function
  returning a fresh `[]string` in Go). The codecs use these instead of literals; their canonical-byte and cross-field
  rules stay hand-written.
- **`types`**, for API schemas (Spec A's `core-api-v1`, generated into `Services/PlainpostGo/core/api` and
  `CoreAPIV1.swift`, the messages of the mail core's C ABI): the constants plus full types. Each `$def` becomes a type in
  the schema's Swift namespace enum (`CodegenSelftest.Envelope`) and the Go package (`codegenselftest.Envelope`):
  - an object → a Swift `Codable`/`Sendable`/`Equatable` struct (optional members for non-required properties) and a
    Go struct with json tags (`omitempty` on optional pointers, `omitzero` on optional slices, so `[]` survives). Both
    reject a missing required member, and an unknown one under `"additionalProperties": false`. A property
    `{"const": "<string>"}` is fixed: written on encode, checked on decode, not stored;
  - a string `enum` → a closed Swift `enum: String` / Go typed string with constants that reject an unknown value, or,
    with `"x-plainpost-forwardCompatible": true`, a Swift enum with `unknown(String)` and a Go type that keeps any value
    (`Known()` says whether it's listed);
  - a `oneOf` of `$ref`s whose objects each fix `kind` → a discriminated union (a Swift enum with associated values, a
    Go struct with one pointer per variant) that rejects an unknown kind, or, with
    `"x-plainpost-forwardCompatible": true` on the `oneOf`'s schema, keeps it: Swift `.unknown(kind: String, raw:
    JSONValue)`, Go `Unknown *UnknownVariant` (`Kind`, `Raw json.RawMessage`), re-encoded unchanged. A known kind is
    still decoded strictly. This is how an N-1 reader takes a newer writer's answers (team-foundations design, §3.2);
    signed or replayed bytes, and requests a server decodes, stay closed. The marker goes nowhere else;
  - a `$ref` is `#/$defs/<name>`, or `<path>.schema.json#/$defs/<name>` into another `types` family's schema, resolved
    against the referring file (and against its `$id`, which must then match the target's). The other family's type is
    used by name (`CodegenSelftestActions.Action`, `codegenselftestactions.Action`, its Go package imported); both must
    generate into one Swift module, union branches stay local, and families can't reference each other in a cycle;
  - `"x-plainpost-action"` on a top-level `$def` object whose `kind` const is the action ID (agent-actions design,
    §2.2) → an entry of the schema's catalogue table: Swift `<Namespace>.catalog: [ActionCatalogEntry]`, Go
    `Catalog() []ActionCatalogEntry` (a fresh slice). The annotation's fields are checked: `id` (dotted), `toolName`
    (`^[a-z_]{1,64}$`), `capability` (`read`, `draft`, `change`, `send`, `erase`), `qualifiers` (`body`,
    `attachments`; `read` only), `effect` (`core`, `shell`), `targets` (`kind`: `messages`, `draft`, `account`, or
    `none` without `max`; `max` ≥ 1 otherwise), `confirm` (`policy`, `always`), `undo` (`kind`: `inverse`, `cancel`,
    `none`; `windowSeconds` ≥ 1 except with `none`) and `readsUntrusted`;
  - `"x-plainpost-admission": {"app": "call" | "submit"}` on a top-level request `$def` (client-runtime O4, #38) →
    an entry of Swift `<Namespace>.appAdmission: [String: AdmissionMode]`, keyed by the request's `kind`: the requests
    the Mac app's service channel admits from the app's connection, and in which mode (`PlainpostCoreRequestPolicy`,
    which adds the payload checks a kind alone can't make). Adding `"cli"` with the same mode (`{"app": "call", "cli":
    "call"}`) also puts the kind in `<Namespace>.cliAdmission`: admitted from the CLI's connection too (security review
    S1: only what the CLI sends). A kind without `"cli"` is the app's alone, so a new request opts the CLI in rather
    than out. `"browser_host"`, in the app's mode too, puts it in `<Namespace>.browserHostAdmission`: admitted from the
    browser extension's native host (agent-actions design, section 16: only its signed PerformAction). Swift only:
    only the Swift service checks it;
  - inline objects and enums become `<Parent><Property>` types; a plain string/integer `$def` becomes an alias.
  Bounds aren't checked when decoding these types; the constants carry them. Any other schema construct is an error,
  so nothing is dropped silently. `codegen-selftest-v1/selftest.schema.json` and `actions.schema.json` (its own family,
  `codegen-selftest-actions-v1`, so the cross-family `$ref` is exercised) cover every construct;
  `codegen-selftest-v1/fixtures/roundtrip.json` (input JSON → re-encoded JSON, or `rejected`) and `catalog.json` (the
  generated catalogue) are read on both sides.

Object keys: the generated and hand-written Go decoders use `encoding/json`, which matches keys case-insensitively;
Swift's are exact. Writers always use the exact lower-camel keys and the vectors pin them (`docs/testing.md`,
"Contract vectors"). Strict Go key matching needs a custom decoder, which the `types` mode should emit for Spec A's
`core-api-v1`.

To add a schema: add it to `families.json` (an existing family's `schemas`, or a new family with its own Swift file and
Go package), run `python3 Scripts/protocol-codegen/codegen.py`, and commit the schema, config and generated files
together. After any schema edit, regenerate; `codegen.py --check` (the first step of `Scripts/test-contracts.sh`)
fails on stale output and names the files.
