# The Go mail core (Build/PlainpostCore.xcframework)

The apps, the service and every Swift test bundle that evaluates mail rules link the Go mail core's C archive (Spec A,
A8: `docs/plans/2026-11-07-shared-mail-core-spec.md`). `Scripts/build-core.sh` builds it into the git-ignored
`Build/PlainpostCore.xcframework`:

```sh
Scripts/build-core.sh            # build if stale; a no-op (well under a second) when current
Scripts/build-core.sh --force    # rebuild
Scripts/build-core.sh --check    # exit 1 if missing or stale, without building
Scripts/build-core.sh --xcode-phase  # the Xcode phase: silent when current, rebuilds and fails the build when stale
```

- It builds `Services/PlainpostGo/core/cmd/libplainpostcore` as an **unstripped** `-buildmode=c-archive -trimpath`
  archive with the tags `libsqlite3 sqlite_omit_load_extension`, for ios-arm64, ios-arm64-simulator and macos-arm64,
  with Xcode's clang (`-isysroot`, 26.0 minimum), then runs `xcodebuild -create-xcframework`. A full build takes a few
  seconds from Go's build cache. Each slice is about 7 MB.
- It compiles cgo's export header against `pp_core.h` (the A2 ABI), so a prototype that drifts from the header fails
  the build.
- Staleness is a SHA-256 stamp (`Build/PlainpostCore.stamp`) over the non-test sources of every module package the
  archive builds from, `go.mod`/`go.sum`, the script and the Go and SDK versions. It hashes contents and module-relative
  paths only, so every path that runs the script (`Scripts/build-core.sh`, the iOS project's
  `$SRCROOT/../../Scripts/build-core.sh`, a symlinked checkout such as `~/.t3/worktrees/Plainpost/<id>`) agrees;
  `Scripts/test-build-core.sh` (in the contract gate's `core-api-v1` step) checks each, and the lock.
- One build runs at a time per checkout: the lock `Build/.build-core.lock` is a directory holding its owner's pid. A
  lock whose owner isn't running is taken over; a live owner's is waited for (15 minutes) and then given up on. Only
  the owner removes it.
- `Scripts/swift-test-isolated.sh`, `Scripts/test-shared-ios.sh` (which also copies the xcframework into its stage),
  `Scripts/package-app-bundle.sh`, `Scripts/run-mac-seeded-store.sh` and the iOS build scripts call it first. In Xcode,
  both app schemes run it as a build pre-action, before Xcode copies the archive; the targets' "Build the Go core" phase
  (`--xcode-phase`) then fails the build if it still finds the core stale ("build again"), so a stale core is never
  linked silently. The core ships arm64 slices only: the Mac project builds `ARCHS = arm64`, and iOS simulator builds
  exclude x86_64.
- Without the xcframework, `Package.swift` stops with `Fatal error: Run Scripts/build-core.sh: …`, so a fresh checkout
  or worktree (and Xcode's package resolution in it) fails loudly and never builds without the core. SwiftPM caches a
  manifest's evaluation by its text and environment, not by the files it looked at, but it never caches a failed
  evaluation, so the first `swift build` after the script has run evaluates afresh, and every cached evaluation declares
  the same binary target. An xcframework deleted after a build fails with SwiftPM's error about the missing binary
  target `Build/PlainpostCore.xcframework`: run the script.
- The core's SQLite store (`core/store/sqlite`, `core-mail.sqlite`) is tested against the platform SQLite, so its
  tests need the archive's tags: `go test -race -tags "libsqlite3 sqlite_omit_load_extension" ./core/...`, or
  `Scripts/test-go-core.sh`, which first fails on any file `gofmt -l` lists, then runs that with
  `./internal/boundary/...`, on a Mac runs `core/ffi` again against Apple's SQLite (the SDK's `libsqlite3`, which the
  apps link; mattn's darwin flags otherwise pick Homebrew's when it is installed, and Apple's fails I/O on a renamed
  file with `SQLITE_IOERR_VNODE` once the process has used the Security framework), and then the Node's cgo-free
  build and vet.
  The Go steps pass `-timeout` (go test's own limit is 10 minutes a package, which `core/store/sqlite` once neared): the
  `GO_TEST_TIMEOUT` environment variable, else the `-timeout` of `GOFLAGS`, else 30 minutes, in `Scripts/test-go-core.sh`
  and `Scripts/test-contracts.sh` alike. The store's slow tests share what they can: `freshStoreFile` (a fresh store's
  file, copied instead of its schema created again), `storeTemplate` (a big fixture built once, a copy to each test) and
  parallel subtests that each read a copy; its timing tests stay serial, and run before the parallel ones.
  Without the tags `core/store/sqlite` fails one test saying so and `core/ffi` fails to open its store (the bundled
  SQLite has no FTS5); without cgo they skip. Its DDL is compared with
  `core/store/sqlite/testdata/app-schema.sql`, a dump of a freshly migrated Swift app DB; after a Swift schema change
  regenerate it with `PLAINPOST_CORE_SCHEMA_FIXTURE="$PWD/Services/PlainpostGo/core/store/sqlite/testdata/app-schema.sql"
  Scripts/swift-test-isolated.sh --filter CoreStoreSchemaFixtureTests`.
- Every core schema version is frozen in `core/store/sqlite/testdata/core-schema-v<N>.sql`, with a seed holding a row
  in every carry-over table (`core-schema-v<N>-seed.sql`); `TestCarryOverFromEveryFrozenSchema` carries each older one
  into the current schema (the carry-over is the mail store's only migration, and it fails closed).
  `TestSchemaVersionHasItsFrozenFixture` fails on a schema change without a `SchemaVersion` bump, and on a bump
  without its fixture: after bumping (and regenerating the Swift copy), freeze it with
  `PLAINPOST_FREEZE_CORE_SCHEMA=1 go test -tags "libsqlite3 sqlite_omit_load_extension" -run
  TestSchemaVersionHasItsFrozenFixture ./core/store/sqlite` (it never overwrites a frozen file), then copy the previous
  seed and give any new carry-over table a row. The calendar store's durable migrations are frozen the same way
  (`core/store/calendarsqlite/testdata/calendar-ops-v<N>.sql`, `PLAINPOST_FREEZE_CALENDAR_OPS=1`,
  `TestDurableMigrationsAreFrozen`): a shipped migration never changes.
- Rules are evaluated only by the core (`MailRuleEvaluating`, installed at composition through `PlainpostCoreRuntime`). A
  test that evaluates rules calls `PlainpostCoreRuntime.startForTesting()`, which opens a core in a temporary directory.
  Without it, the installed evaluator (`MailRuleEvaluation.installed`, degrading) answers "no rule matched": no rule
  applies, nothing is muted or silenced (new-mail alerts and reminder alerts are delivered), and Settings › Rules &
  Labels says rules are paused (`MailRuleAvailability`, shown through `MailRulesStatus`). So every rule test class
  starts the core in `setUp`, or a test that a rule doesn't match would pass without evaluating; contract vectors use
  `MailRuleEvaluation.undegraded`, which throws. A DEBUG build with `PLAINPOST_DEBUG_CORE_OPEN_FAILURE=1` fails the
  core's open, for checking the paused state in the seeded app.
- SMTP, Graph sendMail and the OAuth token, profile and verify calls run in the core too (Spec A phase 3,
  `ProviderTransport`). The writer core is the process's provider transport (`ProviderTransportRuntime`, installed by
  `PlainpostCoreRuntime.start`: the Mac service, the iPhone app); the Mac app's reader core serves only Gmail setup's
  code exchange and profile (`ProviderTransportRuntime.setup`). Without a core every such call fails before any I/O as
  `unavailable` (`UnavailableProviderTransport`): a send is "nothing was sent" (`SMTPClientError.unreachableBeforeData`,
  held and retried), a token call "Google/Microsoft unreachable". A test that sends to a `LocalSMTPServer` calls
  `PlainpostCoreRuntime.startForTesting()` (it allows test anchors, for a local TLS fixture's certificate); OAuth and
  Graph answers are scripted through `ScriptedProviderTransport` (PlainpostTestSupport), since the core's endpoints
  are fixed.
- Crashes: a fatal Go error writes its traceback to `<core dir>/core-crash.txt` (`core-crash-reader.txt` for the Mac
  app's reader core, `core-crash-cli.txt` for the `plainpost` CLI's, which opens with `Config.crashFileTag` "cli" so it
  never collects or truncates the app's). The next open logs it and moves it to `core-crash-previous.txt`, keeping the
  four before it as `core-crash-previous-2.txt` … `-5.txt` (`CoreDiagnosticFiles`). Recovered panics (`CoreFault`)
  go to the unified log (subsystem `com.marynavdovenko.Plainpost`, category `core`) and to the opener's fault log
  (`core-faults.log`, `core-faults-reader.log` for the Mac app's reader, `core-faults-cli.log`; each process appends to
  and rotates only its own), as does a core that fails to open. Settings › Advanced › Mail Engine, on both apps, says
  when the engine crashed and shares a zip of every kept report and fault log on the user's tap. The core
  directory is `Core/` beside the app database. The archive is unstripped, so the dSYM of an app linked with it
  symbolicates Go frames.

- Phase 7's G5 per-call gate (`core/ffi/calendar_call_timing_test.go`, `TestCalendarCallTiming`) is opt-in and runs on
  Linux and the Mac: `PLAINPOST_CALENDAR_CALL_TIMING=1 go test -tags 'libsqlite3 sqlite_omit_load_extension' -run
  TestCalendarCallTiming -count 1 -v ./core/ffi/` from `Services/PlainpostGo` (`Scripts/test-perf-budgets.sh
  --go-only` runs it with the other Go budgets). It seeds Direct accounts' calendars through the ABI from CalDAV
  fixture servers (1,840 resources: 500 occurrences in the week, 2,000 in the month; one account, and the same split
  over three), 200 invitation mails and 200 receipts, then times `Call` (request JSON in, response JSON out): 5
  warm-up calls, then `PLAINPOST_CALENDAR_CALL_TIMING_ROUNDS` (default 51), one `CALENDAR_CALL_TIMING` line each with
  the median, p95 and max. It fails when a median is over the plan's limit: window week ≤ 2 ms (≤ 3 ms merged),
  month ≤ 8 ms, invitations and receipts (200 IDs) ≤ 2 ms, `ValidateCalendarDraft` ≤ 0.3 ms; the windows are timed on
  the writer core and on a reader core over the same files (the Mac app's). A gated window repeats one request, so
  after warm-up the read cache answers it: the limits are ABI + JSON on a warm window. Every gated window has a
  "first read" twin (each call a new window, so no read cache answers), reported, not asserted, and run last. `..._WORKLOADS=window,receipts`
  picks workloads (and skips the others' seeding: the 200 creates take about two minutes);
  `..._PROFILE=<dir>` writes each workload's CPU profile. It skips under `-race`. What it guards without the clock runs
  in every run: `TestQueryPlansUseIndexes` (no read scans a table) and the windowed read's equivalence test
  (`core/store/calendarsqlite/span_test.go`).
  A message whose calendar leaf can never be fetched stays unsettled and costs two extra reads per invitation read
  (bounded; no ingest loop); the seeded mails all have their leaves stored.

# Core cross-build (Android, Windows)

`Scripts/test-core-cross-build.sh` (issue #33) builds the Go core with cgo for the targets a non-Apple shell would link,
with a pinned zig as the C compiler: no NDK, no MinGW, no sudo.

```sh
Scripts/test-core-cross-build.sh                  # android/arm64 and windows/amd64
Scripts/test-core-cross-build.sh windows/amd64    # one target
Scripts/test-core-cross-build.sh --toolchain-only # fetch and verify zig, build nothing
```

- Toolchain: zig 0.16.0, downloaded once from ziglang.org into
  `${PLAINPOST_TOOLCHAIN_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/plainpost/toolchains}`, checked against the SHA-256
  pinned in the script for the host (Linux or macOS, x86_64 or arm64) before it is unpacked, and reused afterwards.
- Per target it builds `core/cmd/libplainpostcore` (a `-buildmode=c-archive` for windows/amd64 with zig's
  `x86_64-windows-gnu`; a `-buildmode=c-shared` `.so` for android/arm64), compiles cgo's export header against
  `pp_core.h`, and builds `./core/...`. A failure prints `FAILED: <target>: <step>` and the script exits 1 after trying
  every target.
- Tags are `sqlite_fts5 sqlite_omit_load_extension`, not the Apple build's `libsqlite3 …`: there is no platform SQLite
  to link, so the mattn amalgamation is built, and the core's search needs FTS5, which it only has with `sqlite_fts5`.
- Android is the NDK-free approximation: Go has no c-archive mode for android, and zig has no bionic sysroot, so the
  library is compiled for `aarch64-linux-musl` with `GOOS=android`, the `netgo` tag (package net's cgo resolver is typed
  for bionic) and stand-ins for `<android/log.h>` and `-llog`. It proves the Go sources, tags and cgo build; it does not
  link against bionic. The Android shell's own pipeline builds the shipped library with the NDK.
- It builds, it does not run: nothing here executes the Android or Windows library. The single-writer lock has a Windows
  implementation (`LockFileEx`, `core/store/sqlite/writer_lock_windows.go` and the calendar store's twin); it is
  compiled and vetted here, and only a Windows host's `go test ./core/store/...` exercises it (the `ErrWriterLocked`
  cases in `core/store/sqlite`). Time-zone lookup needs no per-platform path: `core/ffi`'s `loadZone` reads the
  platform's zoneinfo where it exists and falls back to `time.LoadLocation`, which on Android reads Android's own
  zoneinfo and on Windows (which has none) the tzdata the archive embeds.
- The contract gate runs it as its last step, `core cross-build` (`--skip-cross-build` leaves it out, for an offline host
  whose cache has no zig). A Linux build machine runs it on demand.

# Local Swift tests

Run SwiftPM tests through `Scripts/swift-test-isolated.sh`:

```sh
Scripts/swift-test-isolated.sh --filter SQLiteMailStoreTests
Scripts/swift-test-isolated.sh
```

Each invocation first checks the Go core (`Scripts/build-core.sh`, ~2 s when current) and lets `swift test` build
(~10 s when nothing changed): about 12 s before the first test, per invocation. A driver that runs many filters one
after another (per-target timings, a class at a time) builds once and passes `--skip-build`, which skips both:

```sh
Scripts/build-core.sh && swift build --build-tests
for target in PlainpostAgentTests PlainpostCLITests; do
    Scripts/swift-test-isolated.sh --skip-build --filter "^$target\."
done
```

`--skip-build` tests what was last built: a source edited since is not in the run, and with no built core the runner
stops. Without it (the default) every run builds first, so it always tests the current sources.

The runner gives each invocation a short, private `TMPDIR` under `/private/tmp` and removes that directory when `swift test` exits, including on test failure. That contains what honours `TMPDIR`: the shell scripts and Go programs tests start, and SQLite's own temporary files. Foundation on macOS ignores `TMPDIR` (`FileManager.default.temporaryDirectory` stays the per-user `/var/folders/…/T`), so the Swift tests' stores never went there; they look after themselves (below), under plain `swift test` too.

Every test store goes in a fresh directory of its own: `SQLiteTestFiles.databaseURL("name")` (`Sources/PlainpostTestSupport`) returns `<temp>/ppt/<pid>-<id>/<n>/name.sqlite` (short, as a runtime's Local API socket sits beside its database), and `SQLiteTestFiles.directory("name")` a fresh directory there. A store keeps its sidecars beside it: `-wal`/`-shm`, its test core directory `<db>.core/` and its audit log `Audit/` (`RotatingAuditLog` puts it in the database's directory). `FileManager.removeSQLiteDatabase(at:)` empties a helper-made directory; the process's folder goes when the test process exits, and a crashed process's with the next test process's first call. A store made straight in the temp directory shared `<temp>/Audit` with every other run: it grew to 177,909 files that each store's audit recovery listed (half a DB test's time), and concurrent runs deleted each other's files there. `TestStorePathSourceTests` (DB target) fails on a test source that makes a `.sqlite` file straight under the temp root.

## Hangs

The runner is a watchdog too: when a run prints nothing for `PLAINPOST_TEST_STALL_SECONDS` (default 600; `0` turns it
off), it names the last test line, samples every `xctest` process under it for 3 s (`sample`), prints their stacks,
keeps the samples and the output in `ppst-hang-<time>-<pid>/` under `/private/tmp` (or `PLAINPOST_TEST_HANG_DIR`),
stops the run and exits 124. It sets `NSUnbufferedIO=YES`: without it `swift test` passes on xctest's output only when
the run ends, so a log of a stopped run names a test that had long finished. `Scripts/test-swift-test-isolated.sh`
covers the watchdog with a fake run that stops.

A test never waits on a child process with `Process.waitUntilExit()`. That call waits by running the thread's run loop,
and in async tests (Swift concurrency threads) it twice never returned after the child had exited and been reaped
(issue #115): `PlainpostIntegrationTests` sat at 0% CPU until the run's outer limit. Use `waitForExit(within:)`
(`Sources/PlainpostTestSupport/BoundedProcessExit.swift`): it polls `isRunning`, and at its deadline (default 120 s)
kills the child and throws `ProcessExitTimeout`, which names it; `exited(within:)` only reports. A fixture server that
blocks in `accept` or `read` runs on a thread of its own (`LocalOllamaServer`), not in a task.

If a test needs to use a Unix domain socket, keep its path short enough for macOS (103 bytes). Avoid hardcoded `/tmp` test databases.

A test process's other files go in the same folder (`TestProcessFolder`, `Sources/PlainpostCore`): the test stores' core-schema template (`core-template-<id>.sqlite`) and `PlainpostCoreRuntime.startForTesting()`'s writer core (`core/`).

Wall-clock budgets (`InboxSplitStoreTests.testSplitCountsStayFastOnALargeInbox`'s 1 s) are checked only by `Scripts/test-perf-budgets.sh` (`PLAINPOST_PERF_BUDGETS=1`), on a quiet machine: load on a shared one failed them. The rest of such a test runs everywhere.

# Seeded-store Mac app (Debug)

To see and drive the store-backed mailbox (split tabs, the split library, Settings › Inbox, Get Me To Zero, sender overrides, ⌘K split commands) without a real account, launch the Debug Mac app over a seeded temporary store:

```sh
Scripts/run-mac-seeded-store.sh            # build into .build/compatible/mac-app-seeded, then launch
Scripts/run-mac-seeded-store.sh --no-build # launch the last build
```

The app runs with `PLAINPOST_SEEDED_STORE=1` (DEBUG builds only; Release has no such mode). It seeds a fresh SQLite store in `$TMPDIR/Plainpost-SeededStore-<pid>/` (`DebugSeededMailFixture` in `Sources/PlainpostApp/DebugSeededStore.swift`): a Direct "Personal" account and a Sync Node "Work" account with people, an invitation, newsletters with List-Unsubscribe, no-reply notifications, receipts and updates, a thread in each account the user wrote in, unread and starred mail, mail older than a month, two Smart Inbox labels, and one rule ("The Morning Brief": Personal mail from news.example skips the Inbox and is marked read; Settings › Rules & Labels › Apply to Existing previews it through the Go core). PlainpostService is an in-process stand-in: Done, Delete, Move, read, unread and star change the seeded store as a confirmed server change would; other service calls (sync, AI, Sync Node status) are unavailable. There is no network, keychain or XPC, and store-change signals stay in-process.

The script renames the bundle "Plainpost Seeded" with the identifier `com.marynavdovenko.Plainpost.debug-seeded`, so its settings are its own `UserDefaults` domain; the mode refuses to start under the installed app's identifier, and the renamed bundle always runs seeded (reopened from Finder or after a crash too). At launch the app re-executes itself once with `CFFIXED_USER_HOME` set to `$TMPDIR/Plainpost-SeededHome-<pid>`, so Application Support (Ask Mail chats, caches) is that run's own, never the installed app's. It never activates, stops or signals the installed Plainpost or its service. For light mode, launch the built binary directly: `PLAINPOST_SEEDED_STORE=1 .build/compatible/mac-app-seeded/Build/Products/Debug/Plainpost.app/Contents/MacOS/Plainpost -NSRequiresAquaSystemAppearance YES` (after the script has renamed the bundle once). When driving it with synthetic events, target its PID, never the bundle identifier or the name "Plainpost".

To review the UI kit, add `PLAINPOST_SEEDED_DESIGN_KIT=1`: the main window shows `DesignKitGallery` (every primitive in `Sources/PlainpostUI/Design/` in every role, size and state; hover and pressed drawn from the look models) instead of the mail; its Forms page (the form kit, `docs/design/form-kit.md`) opens straight away with `PLAINPOST_DESIGN_KIT_PAGE=forms`. The iPhone app shows the same gallery over everything with `PLAINPOST_DESIGN_KIT_PREVIEW=1` (DEBUG only); `ParityCaptureUITests.testCaptureDesignKit` launches it that way and writes `design-kit-1…6.png` to `$PLAINPOST_CAPTURE_DIR` (`TEST_RUNNER_PLAINPOST_CAPTURE_DIR` for xcodebuild).

To send for real from the seeded app, run it on the mail fixture (next paragraph): the Fixture account's mail runs on
the Go core. (The Personal-account SMTP fixture mode went with the Swift send path in P4-g.)

To run the seeded app's mail on the Go core as PlainpostService runs the Mac's (P4-f2), against that fixture's IMAP and
SMTP:

```sh
Scripts/run-mac-seeded-mail-fixture.sh             # build the app and the fixture, start both in a temp work dir
Scripts/run-mac-seeded-mail-fixture.sh --no-build  # start the last app build
Scripts/run-mac-seeded-mail-fixture.sh --stop <work dir>
```

The app runs with `PLAINPOST_SEEDED_MAIL_FIXTURE=1` and the fixture's ports and certificates (`DebugSeededCoreMail`):
its core opens as the writer (test anchors, Debug hooks, IDLE on) with a `CoreMailEngine` (`.tls` endpoints, the
service's change-log consumer) and the core's writer installed, so the seed and every later write of a moved table go
through the core. A third, Direct account "Fixture" (`reader@example.test`) is set up through `cacheAccountSetup`
(`CacheAccountSetup` in the core), its password in an in-memory vault the core reads, and two agent send requests wait
in Agent Approvals. The stand-in service hands the Fixture account's sync, inbox actions, sends, draft server copies and
approval decisions to the engine through `CoreForegroundMail` (PlainpostCoreNodeStore), the service's own mapping;
Personal and Work keep the stand-in's paths. The work dir's `fixture.env` has the PIDs, the control port and the store
and core paths; `/deliver?subject=…` on the control port delivers new mail, which IDLE picks up. Without the flag the
seeded store still seeds through a writer core of its own (closed before the app opens its reader).

`PLAINPOST_SEEDED_STORE_DIR=<dir>` (a short path: the Local API's socket goes beside the store, and a Unix socket
path is limited to 104 bytes) keeps the seeded store in `<dir>` past the run: the first launch seeds it, a later
one reopens it as it was (with the mail fixture, its writer core resumes the journal's pending changes). That is the
relaunch check for store-first actions (client-runtime A5): Done on a Fixture message, quit inside its undo window,
start the app again with the same `<dir>` and fixture env, and the message is still out of the Inbox with its
`mail_intent_journal` row pending, then confirmed once it leaves. Inbox actions reach the stand-in as core requests
over its core channel (`DebugSeededServiceClient.performCoreRequest`): the Fixture account's go to the writer core,
Personal's and Work's are applied at once and journaled in the stand-in, so Undo and cancel work there too.

`PLAINPOST_SEEDED_HAND_CHECKS=1` adds the hand-check corpus (`DebugHandCheckCorpus`, PlainpostNodeSeeding, DEBUG
only) to the seeded Mac's Personal account, and to the iPhone's realistic fixture (`PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE`)
when set on that launch: 220 rows each in Sent, Starred, the "Hand Check" label and Done, a 14-message conversation
whose older messages start folded, and a second Sync Node (`…0002`) with two accounts of its own (Studio, Studio
Billing). The "Hand Check" label is an Auto Label (Smart Inbox, with a description): the drawer, ⌘K's Go to label and G L open
lists for those only, on both apps, so it is the label a hand check can reach. On the Mac the key takes effect on any
launch, once: a kept `PLAINPOST_SEEDED_STORE_DIR` an earlier launch seeded without it takes the corpus on the next launch
that sets it. The iPhone's fixture directory doesn't outlive a launch: every DEBUG launch first removes each UI
fixture's directory (`Plainpost-realistic-acceptance-<uuid>` among them, `DebugUIAcceptanceFixtures.removeStale`) and
seeds afresh, so a relaunch, with the same UUID or not, starts from the seed again, without the reads, moves and drafts
of the last run. No switch keeps it; to check state across a relaunch, use the seeded Mac's kept
`PLAINPOST_SEEDED_STORE_DIR`. `agent-device open` doesn't pass environment variables to the app (nor `SIMCTL_CHILD_*`):
set them on the simulator with `xcrun simctl spawn <udid> launchctl setenv NAME value` before the launch, and
`launchctl unsetenv` them after. Only their mail is seeded: the Node memberships themselves live in the Keychain, and nothing seeds one,
so a change to a Studio message (opening it marks it read) shows at once and waits in the core's journal ("Waiting to sync")
for a Node this device can't reach, as any Node change waits while its Node is away; it never alerts. The second Node's
capabilities are never read either, so Rules & Labels says it is connecting (#82); add
`PLAINPOST_SEEDED_HAND_CHECK_NODE_RULES=1` with the corpus and that Node reads as one that runs rules (`mail.v1`,
`rules.v1`), so Block moves its accounts' existing mail through the core's held `mail_rule_apply.v1` request. No
item by a departed member is seeded either: `PrincipalAttributionPresenter` (H9) has no view that shows a writer yet.

`Scripts/measure-inbox-interactions.sh <seeded Plainpost.app> [output root] [runs]` times the list (process start to
the first row), opening and leaving five conversations, and 40 scroll steps through Accessibility, on a seeded bundle
with `PLAINPOST_SEEDED_BULK` (600) more messages; it sits beside `Scripts/measure-inbox-performance.sh`, whose outputs
are unchanged.

`Scripts/measure-interaction-budgets.sh [mac|ios|both] [runs]` measures the client-runtime design's §7.1 interaction
budgets (#36) on Release builds (with the DEBUG fixtures compiled in) and prints each against the owner's numbers:
archive and undo feedback ≤ 100 ms, typing to search results ≤ 150 ms, conversation open ≤ 150 ms, scroll step p95
≤ 8.3 ms, load more per page reported. The apps drive themselves (`PLAINPOST_PERF_INTERACTIONS=1`,
`InteractionBudgetProbe`, shared) and log each `InteractionSignposts` interval's end; the Mac half runs through
`measure-inbox-interactions.sh --budgets`, the iPhone half through `measure-ios-open.sh interactions` on the shared
simulator (run it under `sim-lock`), which seeds a fresh fixture database each run (`KEEP_DB=1` keeps the last one). Report only; the gates aren't in the release gate yet. Baselines:
`docs/performance/2026-11-20-interaction-budgets-baseline.md` (quiet Mac; the first, noisy one is
`2026-11-19-interaction-budgets-baseline.md`).

Dictation in the seeded app is a stand-in (`DebugSeededTranscriber`): a made-up waveform and a fixed sentence, never the microphone or a permission prompt. `PLAINPOST_SEEDED_VOICE=download`, `denied` or `device-change` shows the speech model's download, the denied-microphone message, or the microphone changing mid-recording.

To see onboarding, add `PLAINPOST_SEEDED_ONBOARDING=1` (`PLAINPOST_SEEDED_ONBOARDING=1 Scripts/run-mac-seeded-store.sh`): the window opens on Welcome, as a fresh install does. The seeded accounts stay, so Add your email offers Continue and every page can be walked; Add your email can't connect a real account in this mode. `PLAINPOST_SEEDED_ONBOARDING=<step>` (`devices`, `tutorial`, …) opens on that step instead. In this mode Make Default (the default mail app) changes nothing outside the app; don't press Turn On Notifications, which asks macOS for the seeded bundle. Add `PLAINPOST_SEEDED_KEEP_ONBOARDING=1` to check a relaunch: a saved step is left alone, and with none saved the launch starts as asked (a launch without this flag clears it). Without the flag the seeded app always opens on the mail (its defaults domain outlives a run, so each launch resets the onboarding keys). Add `PLAINPOST_HOSTED_SYNC_BETA=1` to see the Sync step's Turn on Plainpost Sync: it opens the flow over the fake server (invite code "BETA-1"), with no network or real sign-up.

# Contract vectors

Shared Swift ↔ Go behaviour is pinned by vector files under `Protocol/` (convention: `Protocol/README.md`,
"Behaviour vectors"; design: `docs/plans/2026-11-07-shared-contracts-spec.md`). One command checks all of them:

```sh
Scripts/test-contracts.sh                 # every step, iOS on Plainpost Sim 2 (AE6A6C2C-…)
Scripts/test-contracts.sh --skip-ios      # without the simulator (and the iPhone app's test-target build)
Scripts/test-contracts.sh --require-live  # a missing TEST_POSTGRES_URL fails instead of skipping
Scripts/test-contracts.sh --skip-ajv      # without the npx-based AJV validators (offline)
Scripts/test-contracts.sh --skip-cross-build # without the Android/Windows cross-build (zig is downloaded once)
Scripts/test-contracts.sh --require-swift # a host without xcrun/swift fails instead of skipping the Swift steps
```

The gate also runs on Linux (the Go workers): with no `xcrun`/`swift` the Swift macOS and iOS steps and the Xcode-only
`core-api-v1 archive` half (`build-core.sh`, `test-build-core.sh`) print `SKIPPED (needs macOS): …` in the summary, and
the rest (including `core-api-v1 go tests`) runs. **The Mac gate must pass `--require-swift`**, so a Mac without Swift
can't silently skip. Temp dirs are `/private/tmp` on macOS and `${TMPDIR:-/tmp}` elsewhere.

Steps: `codegen.py --check`, `node Protocol/validate-vectors.mjs` and the existing AJV validators, the Python vector
generators with `--check`, the mode-branch ratchet (below), Go `go test ./... -run '^TestVector'` plus the conformance packages
(`GO_CONFORMANCE_PACKAGES`: the core's `core/policy/...` and `core/provider/...`, the Node's rules, clientapi,
accounttrust, protocol/account, sessionauth, protocol/nodesession, httpserver, notification, protocol/notification, protocol/linkwire,
protocol/trust, protocol/eraseauth, core/calendar/..., enrollment, scheduledmail; not internal/node/postgres, whose
readers are the live step's), then `Services/PlainpostHosted`'s `TestVector…` readers (Central's model gateway; same ran check), the live-Postgres `TestVectorLive…` readers when `TEST_POSTGRES_URL` is set, the Swift vector
classes on macOS (`swift-test-isolated.sh --filter`), the same classes on the iOS simulator except the macOS-only
targets (`test-shared-ios.sh`, which takes `sim-lock` itself), then `iphone app tests build` (`Scripts/test-ios-app.sh build`: the iPhone app's own `PlainpostTests` target compiles; `Scripts/test-ios-app.sh test` runs it on a simulator under `sim-lock`, which the gate doesn't), and Spec A's `core-api-v1` checks (`build-core.sh` current
with its header check, `test-build-core.sh`, then every test of `core/api`, `core/ffi` and `internal/boundary` with `-race`). A step whose inputs
don't exist yet prints `SKIPPED: <reason>`; the summary table lists every step with its time, so a skip is never
silent. The Swift classes are the `VECTOR_TESTS` list at the top of the script: add a new reader there (a Go reader
is either named `TestVector…` or its package goes in `GO_CONFORMANCE_PACKAGES`). Both Swift steps fail when a listed
class ran no test case, so a typo'd or renamed class turns the gate red instead of filtering itself out. The Go steps
check the same way: a package with a `TestVector…` reader that ran none fails, and so does a `GO_CONFORMANCE_PACKAGES`
entry that matches no package (a moved package).
`PLAINPOST_VECTOR_CAPTURE` is unset for the run. The Go steps run with `-count=1`: Go's test cache doesn't notice an edited fixture under
`Protocol/`, so a cached pass could hide a changed vector.

**Mode-branch ratchet.** `Scripts/check-mode-branches.sh` counts the non-test Swift lines under `Sources/` and `Apps/`
that branch on the account's mode (`nodeBacked`, `isNodeAccount`, `case .node`; generated, seeding and test code left
out) and fails when the count grows past `Scripts/check-mode-branches.baseline` (166 lines in 57 files when it was
pinned, 2026-11-19). Which mode handles a feature is the core's decision (core-account-registry design, §3; CLAUDE.md,
"One implementation, two shells"). A change that removes branches lowers the baseline in the same commit
(`--lower`, which never raises it); `--list` prints every counted line.

Behaviour in both languages changes in one commit: the vector `expect`, the Swift code and the Go code (CLAUDE.md,
"Behaviour shared with the Sync Node"). The families, their readers, and who reads them:

| Family | Pins | Swift reader | Go reader | Status |
|---|---|---|---|---|
| `contract-harness-v1` | the harness itself | `ContractHarnessVectorTests` (Core) | `protocol/contracttest` | both |
| `snooze-v1` | snooze payload, return record; wake/return decisions; the local variant's ends (`local-end`, P6-d1g); ScheduleMail's snooze and Remind Me targets → the Node payload and the device job kind (`target-v1.json`, CR-7) | `SnoozeVectorTests` (Core): payload, return record | `core/policy/snooze` (every case; payload encode byte for byte); `core/engine/jobs` (the schedule cases, P6-j; the local-end cases through the runner on a real store, P6-d1g); `core/nodeclient/router` (`target-v1`, `TestVectorScheduleTargets`, CR-7) | payload both; targets Go only (the apps ask the core); decisions Go only (the Node and the core's job runner decide) |
| `scheduled-mail-v1` | job payloads; due/late, edit/cancel, follow-up, bulk decisions; Direct Send Later and follow-ups on a device that declares `deviceJobs` (`device-v1.json`: needsSync or device, the 24-hour missed rule, what completes a follow-up, a follow-up at its time; CR-11; a send waiting for credentials the host can't read, a Send Later the Node took over, #85; Change Time on a held Send Later, one waiting to retry too, #110); ScheduleMail's Send Later and follow-up targets → the Node payload and the device job kind (`target-v1.json`, CR-7) | `ScheduledMailVectorTests` (Core): payloads (the sweep the app writes and each kind's cap; a bulk_mail payload naming messages, and its split, are the core's since #46); `ScheduledJobListingVectorTests` (NodeTransport): `listing-v1`'s read cases through `NodeSyncPlatformCodec.decodeScheduledJobs`, #46 | `core/policy/schedule` (`device-v1` in `TestVectorDeviceJobDecisions`); `core/engine/jobs` (schedule-time, sent-push, P6-j; every `device-v1` case through the runner on a real store, `TestVectorDeviceJobsOnTheRunner`); `core/nodeclient/wire` (`payload-v1`'s scheduled_send and follow_up encode cases through the core's builders, `TestVectorScheduledMailPayloadEncode`, CR-7); `core/nodeclient/router` (`target-v1`, `TestVectorScheduleTargets`); `internal/node/clientapi` (`listing-v1`: the scheduled-jobs listing's bulk_mail summaries for a client naming `bulk_mail_listing_summary.v1` and the old shape for one that doesn't, #46, `TestVectorScheduledJobListing`); `core/nodeclient/wire` (`listing-v1`'s read cases, `TestVectorScheduledJobListingRead`) | payload both; listing-v1's read cases both; decisions and targets Go only |
| `unread-v1` | which rows count toward unread, an Inbox's unread conversations, the push badge | `UnreadVectorTests` (DB): predicate, SQL and the core's Inbox conversation count | `core/policy/unread`; `postgres` live SQL check (counts and `NotificationBadge`) | both |
| `oauth-v1` | scope sets, redirect URIs, token errors, granted scopes (mail and Google calendar), the Gmail credential document (`credential-v1`, Go only), the Microsoft credential document v2 and the credential subject policy (`credential-v2`, `credential-subject-v1`, Go only) | `OAuthVectorTests` (Accounts), `OAuthNodeVectorTests` (NodeTransport) | `core/provider`; `core/engine/accounts` (the apps' `appClass` and `appAccepted`, decided in the core since P4-b) | both |
| `autoconfig-v1` | provider detection: autoconfig file parsing; catalog, MX, ISPDB, `autoconfig.<domain>`, `.well-known`, SRV, budgets (abstract seconds) against a scripted DNS/HTTP world; a server's TLS mode from host and port (`transport-security.json`) | `AutoconfigVectorTests` (CoreBridge): detection.json only, through the C archive (`DebugDetectProviderScripted` runs the case's scripted world in the core; the answer is checked as it crossed and as `CoreProviderDetector`'s `MailSetupRoute`); xml-parse.json is Go-only, the apps no longer parse autoconfig files; `ConsumerDomainVectorTests` (Accounts): consumer-domains.json, the provider picker's Google/Microsoft consumer domains (`MailProviderCatalog`); `TransportSecurityVectorTests` (CoreNodeStore): transport-security.json, the TLS mode from host and port on `CoreMailEngine.Endpoints.standard` (until CR-6) | `core/provider/autoconfig`; `core/policy/transport` (transport-security.json, CR-3) | Go (the apps call it as `DetectProvider` since Spec A phase 3, P3-f); the transport rule both until CR-6 |
| `mail-rules-v1` | rule records and evaluation (`rules-v1.json`, grandfathered shape; `stableAccountIDs` pin the v1 account ID, now only the account ID v2 rescope's matcher); where an account's rules run (`routing-v1`) and the core's new-mail rule pass (`new-mail-v1`: recorded actions, silenced alert; CR-9); a scope's rules as one answer (`location-v1`, #82) and Apply to Existing in the core (`apply-v1`, #82: runs, Undo, resume, the Node request's hold) | `MailRuleConformanceTests` (Core): records, v1 account IDs; `MailRuleBridgeVectorTests` (CoreBridge): evaluation through the Go core over the C ABI; `MailRuleRoutingVectorTests` (Operations): `routing-v1` and `new-mail-v1` over a seeded device store through the core's `MailRuleRoutes` (core-api-v1 `calls-rules.json`) and `MailRuleNotificationPolicy` ; `location-v1` through the core's `MailRuleRoutes` location, `apply-v1` through the store's `ApplyRuleToExisting` and `CancelRuleRun` (its crash and Node-acknowledgement cases pending for Swift: engine-only steps) | `core/policy/rules` (`TestVectorRuleRouting`, `TestVectorNewMailPass`, `TestVectorRuleLocation`), `core/engine/device` (`TestVectorApplyRuleToExisting`); the Node-only tenant gates `internal/node/rules` | both |
| `core-api-v1` | the core's C ABI messages (Spec A, A2): config, request/response, events, host requests, EvaluateRules, the provider requests (Spec A phase 3), the role allow-list, and the mutation actor and activity log (`calls-activity.json`, TF-14); a signed local agent request's canonical body, transcript and signatures (`agent-requests.json`, agent-actions slice 7) | `CoreAPIV1VectorTests` (ProtocolTypes): message round trips; `CoreAPICallVectorTests` (CoreBridge): calls and opens through the C archive; `CoreAgentRequestVectorTests` (CLI, macOS only): `agent-requests.json` through the CLI's signer (`AgentRequestSigning`), and the grant ID `calls-agent-grants.json`'s issues derive | `core/api` (messages), `core/ffi` (calls, opens), `core/agentgrants` (`TestVectorCoreAgentRequests`) | both |
| `node-notification-v1` | the NSE's mail filter, push envelopes, typed content | `NotificationMailFilterConformanceTests`, `RichNotificationEnvelopeTests`, `TypedNotificationTests` (AccountProtocol) | `core/policy/notifyfilter`, `internal/node/notification`, `protocol/notification` | both (the NSE's Swift filter is a permanent twin) |
| `threading-v1` | thread grouping target rule (provider thread ID, else References/In-Reply-To/Message-ID) | — (the Swift reader went with `MailThreading.threadID` in P5-h2) | `core/provider` (the header normaliser + `core/policy/threading.ThreadIDs`, the core's rule over the case as one stored set: the header rule with Gmail's X-GM-THRID threads on top); `TestThreadingVectorsInEveryArrivalOrder` (`core/engine/device`) checks the store keeps exactly those IDs, and the header IDs, in every arrival order; `TestVectorMirroredMailIsThreadedByTheAccountRuleInEveryArrivalOrder` (`core/engine/device`) checks the Node mirror's commits, over `grouping-v1.json` and `fixtures/node-mirror-v1.json`, keep the account rule's (raw Gmail thread IDs group Sync Node mail as in Direct Gmail; namespaced `gm2.` IDs keep the header rule; phase 6, decision 12; an In-Reply-To-only chain committed as one page, decision 20); `TestThreadingNodeGmailThreadIDs` checks the Node's X-GM-THRID rule (`syncMessageIdentities`) on the Gmail cases | Go only (phase 5: the header rule in P5-h1a, Gmail's threads in P5-h1b, the mirror in P5-h2); no case is pending |
| `folders-v1` | Sent/Trash/Junk/Archive detection | `FoldersVectorTests` (Core): all roles | `core/provider` over `core/policy/folders`: Gmail all roles, else Junk | both (the app sends non-Junk roles at import for non-Gmail) |
| `provider-fixtures` | MIME corpus (the decoded view: headers, display bodies, attachments with bytes, calendar leaves), IMAP/SMTP transcripts | `ProviderFixtureConformanceTests` (Core, on `MIMEMessageDecoder.providerProjection` and `decodedAttachments`, which the held-draft decoder and the views keep; Integration, macOS only: the SMTP `submitCases` only, the Swift IMAP replay went with the Swift client in P4-g) | `core/provider` (`TestMIMECorpusSchemaAndConformance`: `NormalizeMIMEMessage`, `DecodeMIMEAttachments`, `DecodeCalendarParts`; the live Synchronize/FetchPart runner) | both; a MIME case a side doesn't meet yet is pending for it (`{"go": "P3-a-1"}`); the SMTP `submitCases` (stateless `SubmitSMTP` transcripts with failure facts) are Go `TestVectorSMTPSubmitTranscripts` and the Integration replay through `CoreSMTPClient` and the real core (TLS fixtures trusted by a test anchor) |
| `provider-fixtures` (calendar transcripts, `fixtures/caldav-transcripts-v1.json`, `fixtures/google-calendar-transcripts-v1.json`) | the calendar provider clients' HTTP: CalDAV discovery, sync-collection and ETag sync, multiget, writes, create-if-absent, scheduling; Google calendarList, events sync, refresh/consent/scope failures, edits, RSVPs, inserts, code exchange, revoke. Each case is steps on one client plus the recorded exchanges a replay serves strictly in order; tokens, credentials and the test host are `{{placeholders}}` | — | `core/calendar/caldav` (`TestVectorCalDAVTranscripts`), `core/calendar/google` (`TestVectorGoogleCalendarTranscripts`); recorded from the fakes in each package's `transcript_scenarios_test.go` with `PLAINPOST_VECTOR_CAPTURE=1 go test ./core/calendar/caldav ./core/calendar/google -run TestCapture` (P7-v4) | Go only |
| `provider-fixtures` (device Google path, `fixtures/google-calendar-device-transcripts-v1.json`) | a Direct Gmail account's calendar on its own Google Calendar grant (SPEC-H §8.1), whatever the mail signs in with: setup on the grant held, a new grant's install (the calendar-only consent's code; partial grants keep nothing), the one-time migration from the mail grant (a connection set up before; never a new setup), mail and calendar refreshing apart, a 403 insufficient scope (needsCalendarAccess), `invalid_grant` on either side reaching only its own (the calendar's signInAgain; the mail's needsSignIn), a rotation kept as the calendar grant, a transient refresh failure. Same envelope and strict replay as the transcripts above | — | `core/engine/calendar` (`TestVectorGoogleCalendarDeviceTranscripts`); recorded from `core/engine/calendar/transcript_scenarios_test.go` with `PLAINPOST_VECTOR_CAPTURE=1 go test ./core/engine/calendar -run TestCapture` (P7-g1) | Go only |
| `graph-send-v1` | Graph `/me/sendMail` answers → `SendGraph` facts (status, written, Retry-After), the Node's reading and the apps' decision | — (the Swift Graph sender went in P4-g) | `core/provider` (`TestVectorGraphSend`); `core/engine/accounts` (`TestVectorAppGraphDecision`: the apps' decision, in the core since P4-b) | Go only |
| `provider-failure-v1` | provider outcome (SMTP transcript or condition, Graph, OAuth) → `ProviderFailure` kind and facts → the Swift error the apps' adapter produces | `ProviderFailureVectorTests` (Accounts): `ProviderFailure` → `ProviderFailureAdapter` (Core's SMTP/Graph half, Accounts' OAuth half) | `core/provider` (`TestVectorProviderFailure`) | both; `imap-xoauth2-refusals.json` (a refused IMAP XOAUTH2 sign-in: Gmail's web-login alerts are credential refusals, other alerts temporary) is read by `core/provider/imap/wire` (`TestVectorIMAPXOAUTH2Refusals`); `imap-login-refusals.json` (a refused password LOGIN: a NO blames the credential unless its RFC 5530 code is LIMIT, INUSE, UNAVAILABLE, SERVERBUG or OVERQUOTA) by `TestVectorIMAPLoginRefusals`; their Swift readers went with the Swift IMAP client (P4-g), Go only |
| `node-sync-v1` | the deployed sync wire, erase authorisation; a mail delta page's unknown change kinds left out (`mail-mode-v1.json` `mailDeltaPage.reader*`), a message's conversation key (`protocol-v1.json` `messageResult.*`), the capability list's `protocol` (`platform-v1.json`); the signed operation v2 and its actor (`mutation-v2.json`); activity log entries (`activity-v1.json`); the mailbox-page request's codec (`mailbox-page-request-v1.json`, generated with `mail-mode-v1.json`; Go only: only the core sends it) and the route's paging (`mailbox-page-v1.json`: order, edge, continuation, cursor binding, epoch change; Go only, `clientapi` `TestVectorLiveMailboxPage` against live Postgres); the view-page request's codec (`view-page-request-v1.json`, generated likewise; Go only) and the route's paging (`view-page-v1.json`: flagged, unseen in INBOX in any case, thread roots normalized, cursor bound to the filter and the account's scope; Go only, `clientapi` `TestVectorLiveViewPage` against live Postgres) | `NodeSyncVectorTests` and `NodeSyncMutationV2VectorTests` (mutation-v2: the transcript, the actor, the refusals), `NodeSyncReaderToleranceTests`, `NodeSyncMailModeCodecTests`, `NodeSyncPlatformCodecTests`, `GeneratedSchemaConstantsTests` (its node-sync constants) (NodeTransport) | `clientapi`, `protocol/eraseauth`, `internal/node/eraseauth` (erase-authorization-v1 `routeCases`: admin only), `core/nodeclient/wire/mailmode`, `core/nodeclient/wire` (status, capabilities, search v2, user records, draft uploads: `TestVectorPlatform*`; `TestVectorMutationV2`), `clientapi` `TestVectorMutationV2` (the policy point's actor check too), `protocol/activity` (`TestVectorActivity`) and `core/ffi` (`TestVectorActivityThroughTheCoreAPI`: the core's log reads the same entries; Go only, the apps read the log through core-api) | both |
| `node-calendar-v1` | the deployed calendar wire (`Scripts/test-calendar-contract.sh` owns the gate: Go/bridge parity over every case) | `CoreNodeCalendarWireVectorTests` (CoreBridge: every case through the core's codec, `DebugCalendarWireCheck`, phase 7 P7-b1; the Swift codec and its readers `NodeCalendarVectorTests`, `NodeCalendarContractVectorTests`, `NodeCalendarClientTests` were deleted in P7-d, and `GeneratedSchemaConstantsTests` now checks the calendar UI's enums against core-api-v1) | `core/calendar/wire` (the codec, contract and embedded schema, moved from `clientapi` in phase 7, P7-w1); `clientapi` (the route bodies over the HTTP handler); the calendar engine `core/calendar` (moved from `internal/node/calendar` in phase 7, P7-x1) | both |
| `node-session-v1` | session acceptance and codecs, middleware dispositions, a refused signature read against the device clock (`clock-skew-v1`, ENG-4), the version handshake (`handshake-v1`, issue #22: the request and answer headers, admission by client class, the client's window; Swift `NodeHandshakeVectorTests`, Go `protocol/handshake` `TestVectorHandshake`) | `NodeSessionVectorTests`, `NodeSessionClockSkewVectorTests` (clock-skew-v1: `NodeSessionClockReading`) (NodeTransport); `NodeSessionTransportTests` (AccountRuntime, macOS only) | `protocol/nodesession` (the transcript), `sessionauth`, `httpserver`; `core/nodeclient/session` (`TestVectorNodeSessionThroughTheLane`, P6-t: acceptance-v1's method, path and body cases and middleware-disposition-v1 through the core's lane against nodetest's verifying Node; `TestVectorNodeSessionClockSkew`: clock-skew-v1) | both; AccountRuntime's reader macOS only |
| `account-v1` | account, trust v2 (`trust-v2.json`; v1 is deleted), the pinned offline root set (`root-set-v1.json`), the device's manifest refresh (`manifest-refresh-v1.json`; Swift reads the held response the core reports, #87), recovery key, Central link and the Sync Node's trust v2 documents (`node-account-v2.json`) | `TrustV2VectorTests`, `RootSetVectorTests`, `ManifestRefreshVectorTests`, `AccountCodecTests`, `SessionManifestCodecTests`, `GeneratedAccountSchemaConstantsTests`, `CentralLinkTransportVectorTests` (central-link-v1's push transport cases) (AccountProtocol); `NodeAccountVectorTests` (also `trust-v2.json`'s `node-append` cases), `CentralLinkVectorTests` (AccountRuntime, macOS only) | `accounttrust`, `protocol/account`, `protocol/trust` (`TestVectorNodeAccountV2`), `protocol/linkwire` | both; AccountRuntime's readers macOS only |
| `codegen-selftest-v1` | the codegen full-type emitter | `CodegenSelftestVectorTests` (ProtocolTypes) | `protocol/gen/codegenselftest` | both |
| `node-backup-v1` | the Node's backup format | — | `internal/node/backup` | Go only (the apps don't read backups) |
| `search-query-v1` | the search grammar (`ParseSearchQuery`): normalisation, dates, errors, limits | `CoreSearchQueryVectorTests` (DB: the core's `ParseSearchQuery` through the bridge, as the apps' search field asks it, P5-S2a; the Swift parser and its Core reader went in P5-f) | `core/policy/searchquery` (the core's port, P5-v1; the suggestion context is tested there from Swift's unit cases) | Swift capture; both |
| `reminder-date-v1` | `ReminderDateParser` per time zone and locale, DST edges | `CoreReminderDateVectorTests` (DB: the core's `ParseReminderDate` through the bridge, as Remind Me asks it; the Swift parser and its Core reader went in P5-S2b) | `core/policy/reminderdate` (the core's port, P5-v1; the reader maps each locale to Foundation's month-first and 24-hour facts) | Swift capture; both |
| `smart-inbox-rules-v1` | deterministic triage: category rules, split validation and assignment, Mute, Block, the notification extension's record from the splits (`notification-record-v1`); a split this build can't read is absent (P5-T2a) | `SmartInboxRulesVectorTests` (Core: category); `CoreSmartInboxRulesVectorTests` (CoreBridge, through the C archive: split-validation, notification-record (P5-T2a), mute and block (`MakeMuteRule`, `MakeBlockRules`, `RuleIndex`, P5-T2b)) and `CoreSplitAssignmentVectorTests` (DB: split-assignment, stored and read through a reader core), P5-T2a | `category-v1`: `core/policy/notifyfilter` (`Classify`, its twin); the rest `core/policy/triage` (`TestVectorSmartInbox…`, P5-v2) and the split SQL (`core/store/sqlite`) | Swift capture; both |
| `message-identity-v1` | message IDs (`msg_rfc_…`, `msg_<stableID>…` with Unicode paths, sent copies), mailbox IDs, exact thread IDs (with the `gm:` ID of a Gmail thread that doesn't keep its header ID) and normalised subjects, the Node mirror's message ID and row mailbox; mail account IDs v2 (`account-ids-v2.json`: `acc2_` hash of scope and address, written from the design) | `MessageIdentityVectorTests` (DB; sent IDs through a real store); `MailAccountIDVectorTests` (Core: account-ids-v2); the Node mirror's `NodeMirrorIdentityVectorTests` went with the Swift mirror (P6-f), so `node-mirror-v1` is Go only | `core/mail/identity`, `core/policy/threading`, `core/policy/rules` (`TestVectorAccountIDsV2`) | Swift capture (account-ids-v2: spec); both, except thread-ids, Go only since P5-h2 (Swift no longer computes thread IDs; its three `thread-gmail-split` cases are the core's rule, P5-h1b) |
| `conversation-key-v1` | the conversation key of one message (`cv1_` from its References/In-Reply-To/Message-ID root, `cv1s_` synthetic from Date, From and subject, `cvl_` local) and a Gmail thread's `gmt1_` alias (`message-key-v1.json`); a mailbox's conversations with their anchor and key set, the same in every arrival order (`key-set-v1.json`). Design: `docs/plans/2026-11-19-conversation-state-design.md` §2.2-§2.3 | — (pending on Swift: the apps read the key through core-api-v1's `messageSummary.conversationKey` and `ConversationOpenResult.anchor`/`keySet`) | `core/policy/convkey` (`TestVectorConversationKey`, `TestVectorConversationKeySets`); `core/provider` (`TestVectorConversationKeyMinimalFetch`: the `minimalFetch` case, synced as a minimal message) | Spec; Go only |
| `draft-sync-v1` | a Direct draft save's compare-and-set: the draft's server copies in Drafts with their `X-Plainpost-Draft-Revision`, the save's base revision and the draft's own revision, to `replace`, `keep-both` (a lost race's copies stay) or `conflict` (`decision-v1.json`); a Node draft save's expected revision: the stored base, else what the Node holds (404: create from 0; held: `conflict`, never its current revision; a redone lost create at the revision it left: that revision) (`node-base-v1.json`). Design: `docs/plans/2026-11-19-conversation-state-design.md` §3.5 | — (pending on Swift: the apps read the outcome through core-api-v1's `draft_conflict` / `draftConflict` and `DraftServerSynced`) | `core/policy/draftsync` (`TestVectorDraftSync`, `TestVectorNodeSaveBase`); the IMAP fake tests in `core/engine/device` (`drafts_revision_test.go`) and the fake-Node tests in `core/nodeclient/router` (`draft_revision_test.go`) drive the same rules end to end | Spec; Go only |
| `classifier-v1` | the category import gives a message (header values, preview, `SmartCategoryClassifier`), account verification mail detection | — (the Swift importer it was captured from went in P4-g) | `core/mail/classify` (over `notifyfilter.Classify` and `core/mail/bodytext`) | Swift capture; Go only |
| `body-text-v1` | the preview import stores (`MailPreviewNormalizer`), HTML and plain body text (`EmailBodyRenderer`), search body text (`searchableBodyText`); MIME decoding is provider-fixtures' | `BodyTextVectorTests` (Core) | `core/mail/bodytext` | Swift capture; both |
| `draft-render-v1` | the outgoing message: `DraftRenderer.render` (headers, body and envelope byte for byte: header order, RFC 2047 subjects and names without SMTPUTF8, To/Cc/References folding, multipart/alternative and mixed, base64 attachments, the Node save_draft's stable Date, validation errors), `MarkdownEmailRenderer` (canonical, plain text, HTML) and `MailboxHeaderFormat` (mailbox forms, `parts(of:)`, address lists) | `DraftRenderVectorTests` (Core) | `core/mail/compose` | Swift capture; both |
| `send-request-v1` | `SendRequestPolicy.requestSend`: who may ask, the risk flags in order and the score, `srq_<draft>`, the draft hash it pins, the 24 h expiry and the members of `send_requests.payload_json` | `SendRequestVectorTests` (Core) | `core/policy/sendrequest` (policy), `core/store/sqlite` (payload) | Swift capture; both |
| `search-results-v1` | search over a stored corpus (`search-v1.json`: `SQLiteMailSearchService`'s messages and conversations, tiers and ranking order, fields, phrases, prefixes, negation and dates, scopes and Trash, the Inbox chip over rule-held and snoozed mail (`holdFromInbox` steps), snippets and highlights in UTF-16 units, subject snippets, marker collisions, conversation aggregates, paging through the cursor and its refusals, suggestions, index states and errors) and Ask Mail's lexical retrieval (`knowledge-v1.json`: `rankedMailSearch` and `searchMessages`); each case stores its corpus through the store and the Swift projection writer; order and content are pinned, not raw bm25 scores, the index revision or cursor bytes | `CoreSearchResultsVectorTests` (DB: the apps' `CoreMailSearchService` and Ask Mail's `KnowledgeSearch` through the bridge, P5-S2a; the Swift capture reader went with the Swift service in P5-S2b) | `core/store/sqlite` (`TestVectorSearchResults`: the core's search engine, P5-S1) | Swift capture; both |
| `calendar-recurrence-v1` | recurrence expansion: `ical.Project` over an iCalendar resource, a window and its view zone (`project-v1.json`: FREQ/INTERVAL/COUNT/UNTIL, BYxxx with ordinals and BYSETPOS, WKST, EXDATE/RDATE, RECURRENCE-ID overrides, DST gaps and folds, all-day and floating series, VTIMEZONE and unresolved TZIDs, the 31-day window, the 10,000-event cap and step budget) and `ical.ExpandRecurrence`, Google's recurrence lines (`expand-v1.json`) | — (Swift expands no recurrence) | `core/calendar/ical` (`TestVectorCalendarRecurrenceProject`, `TestVectorCalendarRecurrenceExpand`); captured with `PLAINPOST_VECTOR_CAPTURE=1 go test ./core/calendar/ical -run TestCaptureCalendarRecurrence` (P7-v1) | Go only; 1 case pending on Go, for p6/followups (canonical emitted zones); the 5 `A-7` skipped-wall-time cases un-pended at P7-dst |
| `calendar-ical-v1` | the iCalendar and iTIP identity and edit paths: `Decode` limits and refusals and the preserving encoder (`decode-v1.json`), `ParseInvitations` and `InvitationDetails` (`invitations-v1.json`), `ReconcileInvitation` for REQUEST/CANCEL/REPLY/REFRESH (`reconcile-v1.json`), identity derivation: `ResourceIdentities`, `OccurrenceRecurrenceID`, `RecurrenceKey`, the create identity, `SameWrittenIntent` (`identity-v1.json`), the REPLY, attendee-copy, edit and create documents and `RepeatRule` (`documents-v1.json`), and calendar mail: `PrepareInvite`/`PrepareReply`/`PrepareUpdate`/`InspectResponse` through `calendarMIME` (`delivery-v1.json`) | — (Swift parses and writes no iCalendar) | `core/calendar/ical` (`TestVectorCalendarICalDecode`, `…Invitations`, `…Reconcile`, `…Identity`, `…Documents`) and `core/calendar/delivery` (`TestVectorCalendarICalDelivery`); captured with `PLAINPOST_VECTOR_CAPTURE=1 go test ./core/calendar/ical ./core/calendar/delivery -run TestCaptureCalendarICal` (P7-v2) | Go only; none pending |
| `calendar-draft-v1` | the event editor's draft → the wire create or its first problem (core-api-v1 `ValidateCalendarDraft` without `kind`): title, location and notes bounds and control characters (Cc only, as Go's `unicode.IsControl`; notes keep line breaks and tabs), the calendar, exact IANA zones, the interval in whole wire seconds, an all-day draft's whole days, 1970–2100 and at most a calendar year (Go's `AddDate(1, 0, 0)`), guests (normalised, unique, ≤ 320 UTF-8 bytes, ≤ 50), repeat presets, Meet and Zoom | `CalendarDraftVectorTests` (PlainpostCoreBridgeTests, since P7-t1: each input through the core's `ValidateCalendarDraft`, and the editor's `CalendarEventDraft.wireCreate` over `CoreCalendarRules` must agree) | `core/calendar/admission` (`TestVectorCalendarDraft`: `ValidateDraft`, and every expected create through `core/calendar.ValidateCreate`) | Swift capture; Swift (through the core) and Go readers, none pending |
| `calendar-time-v1` | an event's start and end CalendarTimes in a view zone → `startInstant`/`endInstant` (Unix ms) and, for an all-day event, `startDay`/`endDay` (decision 11): offsets that must agree with the zone, wall times (a fold's first occurrence, a gap refused), floating times in the view zone, dates as the view zone's days (a skipped midnight starts the day at 01:00), refused zones (`Local`, `UTC+1`, wrong case); and (`producer-v1.json`) the zone the Node's producers label a time with | `CalendarTimeVectorTests` (PlainpostCoreBridgeTests, since P7-t1: each case through the core's `ResolveCalendarTimes`, and the apps' `CoreCalendarRules` must agree; the Swift display reader is gone) | `core/calendar` (`TestVectorCalendarTime`: `ResolveTimes`, which the merged window applies too; `TestVectorCalendarTimeProducer` reads `producer-v1.json`) | Swift capture; Swift (through the core) and Go readers, none pending; `producer-v1.json` (hand-written, `source: go`, Go only): the zone the Node's iCalendar and Google producers emit is canonical (first canonical candidate, else UTC) |
| `direct-sync-holds-v1` | a Direct IMAP pass's listing × a held change (shown, confirmed or withdrawn) → the stored copies, the coordinates still held and the held star (client-runtime design §2.2 item 5, slice A3) | — (the Swift sync is gone) | `core/store/sqlite` (`TestVectorDirectSyncHolds`; the rule is `direct_holds.go`); `core/engine/device`'s `TestOffline…` run it against the IMAP fixture | Go only |
| `node-client-v1` | the device side of the Sync Node (Spec A phase 6): `router-v1` (route rule, Node dispatch and settle, Direct dispatch, ordering, recovery), `reachability-v1` (hysteresis traces, the supervisor's sequence under both policies, source-flip refusals; the 2026-10-23 cases are named `cc2b0097c-…`), `backoff-v1` (Direct deferral and mirror back-off, the unreachable streak; `ed5b8178a-…`), `mirror-pass-v1` (scripted Node mail → requests and the mirror left), `lane-v1` (custody state, sequences and recovery, the broker's lane rules; no app calendar route since P7-d), `encoder-v1` (intents → the operation's unsigned part) | none: `NodeClientVectorCaptureTests` (the Swift capture and reader) was deleted with the Swift client in P6-f | `core/nodeclient/...` (`TestVectorRouter`, `TestVectorReachability`, `TestVectorBackoff`, `TestVectorMirrorPass`, `TestVectorLane`, `TestVectorEncoder`; P6-r1, P6-fb, P6-m, P6-t) | Swift capture; Swift reader; Go readers so far: `TestVectorRouter` and `TestVectorBackoff`'s router half (`core/nodeclient/router`, P6-r1), `TestVectorEncoder` (`core/nodeclient/wire`, P6-r1, with the custody sign-shape check), `TestVectorReachability` (`core/nodeclient/reach`, P6-fb over the real intent router since the P6-r1 follow-ups: 56 cases run, the 2 that hold a send on the wire pending on Go for P6-r2); router-v1's seven send cases pending on Go (P6-r2); Go meets its Direct-account cases (client-runtime slices A1/A2: journal and show, the undo window, conflicts, cancel and undo) and its routed scheduling cases (`schedule-…`, CR-7: Direct with and without `deviceJobs`, Node, fallback, `needsSync`, `nodeLacksFeature`, the idempotency key stable across a retry; Go only), its bulk intent cases (`bulk-…`, #46: one Node bulk job per batch, the retry after a lost answer, per-message outcomes, Undo inside and after the window, the per-message path for a small batch, an older Node, a Direct account and a fallback; Go only: the shells send the batch as one `PerformAction` and the core routes it), `TestVectorLane` (meets every lane-v1 case, P6-t); Go meets `mirror-pass-v1` and `backoff-v1`'s mirror half (`core/nodeclient/mirror`, P6-m); 15 cases pending on Swift (the iPhone's fallback drafts, flag and move and the Google grant, P6-r1; the custody lease and the lane holding it per request, P6-a/P6-t → P6-h2; the lane's wall-clock timers and scheduled-job window, P6-t/P6-r2) |
| `conversation-objects-v1` | the conversation-object channel: the record and write envelope, bounds and the v1 kinds' payloads (`envelope-v1.json`), the `s.` derivation and `a.` UUIDv4 IDs (`object-id-v1.json`), the store's fold (compare-and-set on `baseRevision`, per-scope revisions, tombstones, owner-only writes, the single-valued check across anchors) and a reader's view of one thread (visibility, key intersection, duplicate singles fold to the newest) (`fold-v1.json`), the changes feed (revision order, page bound, owner-only records left out while the cursor passes them, tombstones, stale cursor) (`changes-v1.json`), and the Node API documents (changes request and result, write request and result, conflict) (`api-v1.json`). Design: `docs/plans/2026-11-19-conversation-state-design.md` §2.3, §3.3 | — (pending on Swift: the apps read objects through core-api-v1, slice 8) | `core/policy/convobjects` (`TestVectorConversationObjectEnvelope`, `TestVectorConversationObjectIDs`, `TestVectorConversationObjectFold`, `TestVectorConversationObjectChanges`, `TestVectorConversationObjectAPI`); the Node's store, live: `internal/node/postgres` (`TestVectorLiveConversationObjectFold`, `TestVectorLiveConversationObjectChanges`) | Spec; Go only |
| `feature-availability-v1` | feature availability for one account (core-account-registry design §3, §3.1): feature, source, Node capabilities, the platform's `deviceJobs` and Node membership → available, on this device, unavailable (fallback) or hidden with a reason and `definite`; the Q4 b cases (the Mac runs a Direct account's Send Later and follow-ups, the iPhone answers `needsSync`) | `FeatureAvailabilityBridgeVectorTests` (PlainpostCoreBridgeTests, since CR-8: every case through the core's `DebugFeatureAvailabilityVector`, macOS and iOS; the answer read as the gate's `SyncNodeFeatureAnswer`) | `core/policy/features` (`TestVectorFeatureAvailability`, `TestCaseExpectMatchesEveryFixture`); the core answers `FeatureAvailability` with it (core-api-v1 `calls-scheduling.json`) | Swift (through the core) and Go readers, none pending |
| `model-gateway-v1` | the model gateway (agent-actions design §5): a vendor's final response or stream events → the usage record's tokens and web searches (`usage.json`; `inputTokens` leaves out cache reads and writes; `webSearchRequests` absent is 0), and provider policy: policy + call + provider → allow or deny with a reason (`provider-policy.json`; `ProviderPolicy.standalone` is today's behaviour) | `ModelGatewayVectorTests` (AI): `ModelTokenUsage.parse`, `ModelUsageStreamReader`, `ProviderPolicy.decide` | `TestVectorModelGatewayUsage`, `TestVectorModelGatewayProviderPolicy` (`Services/PlainpostHosted/internal/central/modelgateway`; the gate's "go hosted TestVector*" step): `ParseUsage`, `StreamReader`, `ProviderPolicy.Decide`, which the Central model proxy meters and decides with | `plainpost-reads-mail` is `{"swift": "plainpost-vendor"}` until the apps' plainpost vendor exists (slice 13, the Mac's half); the `*-web-search*` cases are `{"swift": "server-tool-metering"}` until the apps meter searches |
| `hosted-session-v1` | hosted email and passkey sign-in (email-passkey sign-in design §7, §8): each document's exact bytes accepted or refused (`documents.json`; requests Central decodes strictly, answers it encodes), sign-in addresses → valid, the identity's key and the masked label (`address.json`), a typed code → what the app sends (`code-input.json`), the sign-in sheet's next step per answer (`next-step.json`), the handshake the apps send Central (`client-headers.json`, #100) and Central's warning-address and billing-portal gate on it (`account-settings-gate.json`, Central only) | `PlainpostUITests/HostedSessionWireVectorTests` (requests rebuilt byte for byte by `HostedSyncWire`, answers read by its decoders, addresses and codes by `HostedSignInText`, client headers by `NodeHandshake.central`) and `PlainpostUITests/HostedSignInNextStepVectorTests` (the shared `HostedSignInFlow` table), macOS and iOS | `TestVectorHostedSessionDocuments`, `TestVectorHostedSessionCodeInput`, `TestVectorHostedSessionNextStep` (`Services/PlainpostHosted/internal/hostedwire`) `TestVectorHostedSessionAddress` (`internal/central/hostedemail`) and `TestVectorHostedClientHeaders`, `TestVectorHostedAccountSettingsGate` (`internal/central/hosted`), the gate's "go hosted TestVector*" step: the decoders, `NormalizeEmailSignInCode`, `ValidateAddress`/`NormalizeSignInAddress`/`MaskAddress`; the next-step reader checks every answer is one Central sends | Swift: `client-headers.json` (#100, until the Mac runs it) |
| `mail-actions-v1` | the action contract (agent-actions design §2, §4, §6): the change-class mail actions' arguments (`validate.json`), the policy decision: entry, actor, grant, context and facts → verdict, reason and card (`policy.json`, the §4.2 matrix with O1 B), the inverse and its expiry from the state before (`undo.json`), and which results are untrusted and how a run's taint carries (`taint.json`) | `MailActionsBridgeVectorTests` (PlainpostCoreBridgeTests; every case through the core's `DebugMailActionVector`, macOS and iOS) | `core/policy/actionpolicy` (`TestVectorMailActionValidate`, `…Policy`, `…Undo`, `…Taint`; `TestCaseExpectMatchesEveryFixture`) | Spec; the rules are Go's, Swift reads them through the bridge |

`Scripts/test-calendar-contract.sh` also runs `CoreCalendarBoundarySourceTests` (PlainpostCoreBridgeTests, P7-d/R7):
no production Swift outside the bridge names a node-calendar-v1 route, whether the literal `/v1/calendar`, a split
(`"/v1/" + "calendar"`, `"v1/calendar"`) or `appendingPathComponent("calendar")` beside a `/v1` base, and no symbol
of the deleted Swift Node calendar client is back. It reads the tree through `#filePath`, so on the iPhone it runs from
`Scripts/test-shared-ios.sh`'s staged copy (`TARGETS=PlainpostCoreBridgeTests … -only-testing:PlainpostCoreBridgeTests/CoreCalendarBoundarySourceTests`).

The `source: swift` families (search-query-v1, reminder-date-v1, smart-inbox-rules-v1, message-identity-v1,
classifier-v1, body-text-v1, draft-render-v1, send-request-v1, search-results-v1, calendar-draft-v1,
calendar-time-v1) are captured from today's Swift code, as the acceptance tests for the Go core's port
(Spec A phases 4 and 5). Their case lists (id, doc, input) are in `Scripts/contract-vectors/` (body-text-v1's
fixtures are edited directly; its reader has no capture mode), and
`Scripts/generate-swift-captured-vectors.py` writes the fixtures, keeping each `expect`; the gate runs it with
`--check`. To add or change a case, edit the list, run the generator (a new case gets `"expect": null`), capture, and
read every captured `expect` by hand before committing it. With `PLAINPOST_VECTOR_CAPTURE` set the readers write
instead of comparing and fail every case with "capture mode", so a capture run never passes as a check (the gate
unsets the variable):

```sh
python3 Scripts/generate-swift-captured-vectors.py
PLAINPOST_VECTOR_CAPTURE="$PWD/.capture" Scripts/swift-test-isolated.sh \
  --filter 'PlainpostCoreTests\.SmartInboxRulesVectorTests'
# search-query-v1, reminder-date-v1 and search-results-v1 can't be captured again: their Swift implementations went
# (MailSearchQueryParser in P5-f, the others in P5-S2b), and their readers (CoreSearchQueryVectorTests,
# CoreReminderDateVectorTests, CoreSearchResultsVectorTests) read through the core; nor can smart-inbox-rules-v1's
# mute-v1 and block-v1 (P5-T2b, CoreSmartInboxRulesVectorTests). A new case's expect is written by hand and must
# pass in Go and through the bridge.
python3 Scripts/generate-swift-captured-vectors.py --capture "$PWD/.capture" && rm -r .capture
```

Runtime (2026-11-07, M-series Mac, warm SwiftPM and Xcode build caches): about 4½ minutes (271 s). Swift on macOS
156 s (`swift test` builds every test target, whatever the filter), Swift on iOS 80 s, the AJV validators 31 s
(npx), the Python generators 2 s. Go took 2 s from the test cache; uncached, `-run '^TestVector'` is about 23 s
and the conformance packages about 50 s (mostly `core/provider`). The first iOS run of a checkout builds a
fresh stage under `$TMPDIR/plainpost-contracts-ios-<hash>/` and takes a few minutes longer. The stage (about 1.8 GB
per checkout) is kept so reruns stay warm; delete it with the worktree, or leave it to a temp-dir cleanup once idle.

With the P2 families (2026-11-07, W3-b, `--require-live`): 425 s end to end, all steps green. Swift on macOS 196 s,
Swift on iOS 186 s (a fresh stage), the AJV validators 34 s, the live-Postgres readers 4 s, Go from the test cache
about 1 s (uncached: `-run '^TestVector'` 16 s, the conformance packages 65 s). The live step ran against a throwaway
container: `docker run -d --rm -e POSTGRES_PASSWORD=pp -p 55434:5432 postgres:18.6-alpine3.24` with
`TEST_POSTGRES_URL='postgres://postgres:pp@127.0.0.1:55434/postgres?sslmode=disable'`.

With the R1 gate fixes (2026-11-07, `--require-live`, Go uncached): 529 s end to end, all steps green. Go
`-run '^TestVector'` 9 s and the conformance packages 113 s (now uncached on every run), Swift on macOS 212 s, Swift
on iOS 148 s, the AJV validators 40 s, the live-Postgres readers 4 s.

The iOS step's `STAGE` and `DERIVED_DATA` must be on the Mac's internal disk: the simulator can't read an external
volume, so with either under `/Volumes/…` the build succeeds and then every test bundle fails with "Failed to create
a bundle instance … Check that the bundle exists on disk" (the readers also read `Protocol/` from the stage). Point
them at an internal folder you delete afterwards, e.g. `STAGE=~/Library/Developer/PlainpostGates/<name>/src
DERIVED_DATA=~/Library/Developer/PlainpostGates/<name>/dd`.

Test targets that build for iOS (`TARGETS="…" Scripts/test-shared-ios.sh build`, checked 2026-11-07), so vector
readers go in one of them: `PlainpostCoreTests`, `PlainpostAccountsTests`, `PlainpostAccountProtocolTests`,
`PlainpostDBTests`, `PlainpostNodeTransportTests`, `PlainpostProtocolTypesTests`, `PlainpostCoreBridgeTests` (checked
2026-11-07, W5; it links the core's ios-arm64-simulator slice) (plus the UI targets the script already ran:
`PlainpostUITests`, `PlainpostCalendarPresentationTests`). A test that needs a macOS-only API is guarded in the
test, as `NodeTLSClientTests`' `openssl` certificate fixture is (it skips on iOS).

`PlainpostAccountRuntimeTests` doesn't build for iOS (`AccountOperationFenceTests.swift` uses `Process`, checked
2026-11-07), so its readers (`NodeAccountVectorTests`, `CentralLinkVectorTests`, `NodeSessionTransportTests`) run on
macOS only; guarding that test with `#if os(macOS)` would let the gate run them on iOS too.

`PlainpostIntegrationTests` is macOS only: it depends on the Mac service and CLI. Its SMTP transcript reader
(`ProviderFixtureConformanceTests`, replaying through `LocalSMTPServer` and `CoreSMTPClient`, the core's SMTP) runs on
macOS only; the core it drives is the same on iOS. There is no Swift IMAP code since P4-g: tests that need new mail on a
server put it on the core's debug IMAP fixture (`DebugStartIMAPFixture`) with `FixtureIMAPAppender`. An OAuth
account's sync (Gmail, Microsoft) reaches that fixture with `serveAs` (R4-F4), which points the provider's fixed servers
at it until the core closes; with `DebugStartHTTPFixture` scripting the token endpoint, a test runs setup's first sync end
to end (`CoreOAuthAccountIntegrationTests`). `serveAs` needs `debugHooks` and `allowTestAnchors`, both DEBUG-only in the
bridge (`PlainpostCore.debugHooksAllowed`, `testAnchorsAllowed`); the Go gate refuses it otherwise (`TestServeAsGates`). Readers find `Protocol/` through `ProtocolVectors.protocolDirectory`
(`#filePath`), never the working directory, which on the simulator is the device's data folder.

What the readers refuse, on both sides (Go `contracttest`, Swift `ProtocolVectors`, the self-test is
`Protocol/contract-harness-v1/fixtures/loader-v1.json`): an unknown envelope or case key, an empty or malformed
`pending`, a case without `input` or `expect`, and an integer outside the Int64 range anywhere in a case (instead of
rounding it through a double; a whole number of 2^53 or more must be written as a plain integer, not `1e19`). `validate-vectors.mjs` also fails a file that isn't valid JSON, a `.vectors` file
without a `cases` array unless it's one of its listed grandfathered fixtures, and a new-style family without a
`vectors.schema.json` that covers each file's input and expect.

Object keys: Go's `encoding/json` matches struct fields case-insensitively (`"MessageID"` fills a field tagged
`messageID`), while Swift's `Codable` is exact, so a wrongly cased key reads on the Node and fails in the apps. The
decision (2026-11-07): not fixed in the hand codecs. Writers on both sides always emit the exact lower-camel keys the
schemas name, and the vectors pin exact keys, so a casing slip in a writer fails the other side's vector reader.
Exact matching on the Go side needs a custom decoder; Spec A's `core-api-v1` (the codegen's `types` mode) should
generate one rather than rely on `encoding/json`'s struct matching.

## Generated protocol code

`Scripts/protocol-codegen/codegen.py` (Python standard library only) generates code from the JSON Schemas under
`Protocol/` so that no hand-written literal copies a schema bound or closed enum (Spec E, E3). The families it reads,
their mode and their outputs are listed in `Scripts/protocol-codegen/families.json`; `Protocol/README.md`
("Generated code") says how to add one. Outputs are checked in, start with
`Code generated by protocol-codegen; DO NOT EDIT.`, and are the same bytes on every run:

- Swift: `Sources/PlainpostProtocolTypes/Generated/*.swift`, the dependency-free `PlainpostProtocolTypes` target
  (`PlainpostAccountProtocol`, which the iPhone Notification Service Extension links, and `PlainpostNodeTransport`
  depend on it).
- Go: `Services/PlainpostGo/protocol/gen/<package>/` (`constants.go`, or `types.go` for a types family).

```sh
python3 Scripts/protocol-codegen/codegen.py           # regenerate after a schema change (deletes outputs no family produces)
python3 Scripts/protocol-codegen/codegen.py --check   # exit 1 and name every stale, missing or orphaned file
```

`Scripts/test-contracts.sh` runs `--check` first. A schema change regenerates in the same commit, and a renamed or
removed constant then fails the Swift or Go build where a codec used it. The tests that pin the codecs' typed enums
and shared bounds against the generated constants are `GeneratedSchemaConstantsTests` (NodeTransport),
`GeneratedAccountSchemaConstantsTests` (AccountProtocol), and Go's `TestGeneratedBoundsAgree` /
`TestHandVocabularyMatchesSchema` (`internal/node/clientapi`, `protocol/account`). The full-type emitter is proven by
`Protocol/codegen-selftest-v1/fixtures/roundtrip.json`, read by `CodegenSelftestVectorTests`
(`PlainpostProtocolTypesTests`) and `TestVectorCodegenSelftest` (`protocol/gen/codegenselftest`), including an older
reader decoding a newer writer's forward-compatible union and enum and a cross-family `$ref` into the
`codegen-selftest-actions-v1` family (`actions.schema.json`). Its `fixtures/catalog.json` pins the `x-plainpost-action`
catalogue table (`testCatalogVectors`, `TestVectorCodegenSelftestCatalog`).
