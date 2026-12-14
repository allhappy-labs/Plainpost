# feature-availability-v1

Which features an account has, and where they run (`docs/plans/2026-11-19-core-account-registry-design.md`, §3 and
§3.1; issue #30). One feature for one account in, one answer out: the core decides it, so no shell branches on the
account's mode.

- `fixtures/availability-v1.json`: `feature` (`snooze`, `remind`, `sendLater`, `followUp`, `rules`, `templates`),
  the account's `source` (`direct`, `nodeBacked` with its `mode`, or `unknown` when it couldn't be read), the Node's
  `nodeCapabilities` (`null` while the lane hasn't read them), the platform's `deviceJobs` (`Config.deviceJobs`:
  macOS `["sendLater", "followUp"]`, iOS `[]`; an unknown kind is ignored) and the device's Node `membership`
  (`none`, `member`, `unknown`) → `available`, `availableOnDevice`, `unavailable` (`fallback`) or `hidden` with a
  reason (`direct`, `nodeLacksFeature`, `connecting`, `accountNotOnSync`, `needsSync`, `checkFailed`) and
  `definite`.
- The order: an unread source is `checkFailed`. A Direct account runs snooze and Remind Me on the device on every
  platform, and Send Later and follow-ups on the device only where the platform declares the job (Q4 b: the Mac);
  elsewhere a time feature offers Plainpost Sync (`needsSync`, or `accountNotOnSync` on a device with a membership,
  `checkFailed` when the memberships couldn't be read), and rules and templates are `direct`. A Node account is the
  same on every platform: unread capabilities are `connecting`, a missing capability `nodeLacksFeature` (checked
  before fallback), fallback `unavailable`, else `available`; it never falls back to the device.
- `definite` (hidden only) says the account certainly can't run the feature here: a known Direct source, or a Node
  whose list was read. `connecting` and an unread source are not definite. Only a definite hidden may move user data
  (a held scheduled message).

Readers: Go `Services/PlainpostGo/core/policy/features/vector_test.go` (`TestVectorFeatureAvailability`, every case;
`TestCaseExpectMatchesEveryFixture` holds `CaseExpect` to the fixture). Swift, since CR-8:
`Tests/PlainpostCoreBridgeTests/FeatureAvailabilityBridgeVectorTests.swift` sends every case through the core's
`DebugFeatureAvailabilityVector` (`features.CaseExpect`, the same `Resolve`) on macOS and the iOS simulator, and checks
that the answer reads as the apps' `SyncNodeFeatureAnswer`. The apps never resolve availability themselves: the gate
(`SyncNodeFeatureGate`) asks the core's `FeatureAvailability` (core-api-v1), which answers with `Resolve` over the
account's source, its Node's last read capabilities and `Config.deviceJobs`, and the scheduling router
(`core/nodeclient/router` `ScheduleRoute`) routes by the same answer. No case is pending. The expectations were written
from the design and the Swift truth table CR-8 deleted (`SyncNodeFeatureAvailability.resolve` and
`isDefinitelyHidden`, the routing half of `RemindMeRoute.resolve`), which they keep except for Q4 b's Mac cases.
