# mail-rules-v1

Mail rules (`mail_rule.v1`): their records, their evaluation, and where they run.

- `fixtures/rules-v1.json` (grandfathered shape, no `cases`): records (valid or not, with their canonical form), stable
  account IDs, evaluations (a message and rules → the actions and matched rule IDs) and the Node-only tenant gates.
  Readers: Swift `Tests/PlainpostCoreTests/MailRuleConformanceTests.swift` and `Tests/PlainpostCoreBridgeTests/MailRuleBridgeVectorTests.swift`
  (evaluation through the core over the C ABI); Go `core/policy/rules/conformance_test.go` and
  `internal/node/rules/hook_thread_test.go` (tenant gates).
- `fixtures/routing-v1.json` (core-account-registry design §3, CR-9; spec D8): a pass (`newMail`, the core's sync pass;
  `existingMail`, Apply to Existing and Block's existing mail) and one account's source (`direct`, `nodeBacked` with its
  `mode` and the Node's `nodeCapabilities`, `null` while none were read, or `unknown`) → `device`, `node`, or `none`
  with a reason (`connecting`, `nodeLacksFeature`, `checkFailed`).
- `fixtures/new-mail-v1.json`: the sync pass's step for one new Inbox message: the account's source, its rules and the
  message → the route, the actions this device records, and whether the alert is silenced. Silencing follows the
  matching rules on every route; only a device-routed account records anything.

- `fixtures/location-v1.json` (#82): a pass and a scope's accounts (each as routing-v1's source) → where the scope's
  rules run as one answer (`device`, `node`, `nodeAndDevice`, or `none` with `nodeLacksFeature` before `checkFailed`
  before `connecting`): Rules & Labels' note. A Node not read yet is connecting, not "needs an update".
- `fixtures/apply-v1.json` (#82): Apply to Existing and Block's existing mail run by the core (`ApplyRuleToExisting`,
  `CancelRuleRun`): accounts, stored mail and the rule, then steps (apply, Undo, the Node taking the request, a crash
  and the writer's resume, a rule edit, an account moving to a Node) → each step's run items and state, the accounts
  skipped with their reason, Undo's counts and the core's `mail_rule_apply.v1` outbox (put or delete, held or not).

Readers of the new-style files: Go `core/policy/rules/route_vector_test.go` (`TestVectorRuleRouting`,
`TestVectorNewMailPass`, `TestVectorRuleLocation`) and `core/engine/device/rules_apply_vector_test.go`
(`TestVectorApplyRuleToExisting`, over a seeded core store), and Swift `PlainpostOperationsTests`
`MailRuleRoutingVectorTests` (all four; apply-v1's cases with engine-only steps, a crash part way and the Node taking
the request, are pending for Swift).
Swift has no routing of its own: its reader seeds each case's source (and Node capabilities) in a device store and asks
the core (`MailRuleRoutes`, core-api-v1 `calls-rules.json`); a new-mail case also checks the alert the Mac's
awaiting-rules pass silences (`MailRuleNotificationPolicy`) and the core's evaluation on a device route. An unreadable
source (`unknown`) is a source row whose generation isn't a number.
