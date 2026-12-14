# Seeded Mac e2e (56 checks)

Drives the seeded Debug Mac app (core as writer, `Scripts/run-mac-seeded-mail-fixture.sh`) against the Go mail
fixture: sync, IDLE, open/read, flag, unread, archive, delete + Undo, junk, draft autosave, send, approvals, and
search through the app's reader core (a common term over two pages, `from:`, a phrase, suggestions, typing on),
the unified Inbox's split tabs through the core (P5-T2a: the tabs; Important and Notifications each list their categories' mail and not the other's, All both), and the Starred and Done lists through the core (P5-r2),
and mute through the core (P5-T2b: Mute, Done, the Muted view, Unmute; Mute sender, Muted senders, Unmute),
and the calendar on its seeded core (P7-seed: open, week switch, an event's popover, a create's toast).
Each step is checked in the core's file (read-only) and the fixture's `/state`; the app is driven with the
AX tools in `tools/` (compiled into the scratch dir on first use).

    Scripts/e2e-seeded-mac/e2e-seeded.sh --build     # build the app and the fixture, then run
    Scripts/e2e-seeded-mac/e2e-seeded.sh             # --no-build: reuse the last app build

    e2e-seeded.sh [--build] [worktree] [derived data]

| Parameter | Default |
|---|---|
| `worktree` | the repo this script lives in |
| `derived data` (or `PLAINPOST_SEEDED_DERIVED_DATA`) | the runner's own, `<worktree>/.build/compatible/mac-app-seeded` |
| `E2E_SCRATCH` | a new `mktemp -d` dir (tools, `seeded-<step>.png` screenshots, the fixture work dir); pass it again to reuse the compiled tools |

Prints `PASS`/`FAIL` per check and `passed=N failed=M`; exits 0 only when all 56 pass. It stops only the app
and fixture it started. Needs Accessibility permission for the terminal running it; the machine's UI is used,
so don't touch the mouse or keyboard while it runs (the suggestions check brings the app forward and types). Checks that depend on a background step (`idle-events`,
the server copies) use `waitfor`, so load slows the run instead of failing it.
