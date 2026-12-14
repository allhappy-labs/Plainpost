import Foundation
import os
import PlainpostCoreBridge
import PlainpostDB

/// Reset Mail Storage (R4-F4), one implementation for both writers: the iPhone app runs it in process,
/// the Mac service for its app's request (`resetMailStorage` over XPC). The way out of "Mail can't start"
/// (the writer core didn't open) and of a storage update Try Again can't finish (`coreAlreadyLive`, a copy
/// that keeps failing).
///
/// What lives only in the core's file, and what a reset does with it:
/// - Drafts, the outbox (send intents, approvals), queued changes and the intent journal, label definitions
///   and assignments, account sources and sync preferences, rule bookkeeping: held aside with the old file
///   (`core-mail.sqlite.held-<ts>`, never deleted), then copied into the new file (`carryOverHeld`), a held
///   row winning over an older copy the storage update imported meanwhile.
/// - Messages, mailboxes, search, sync state and the Node mirror: caches, downloaded again.
/// - Smart Inbox's AI sorting of downloaded mail (it lives on the message rows): not kept.
/// Rules, accounts, signatures, templates and the rest of the app's settings are in the app DB, untouched.
///
/// The order matters: the app DB's storage update (the store split's ImportPending) copies into the core's
/// file only while it is empty, and replaces what is there, so the held content comes over after it.
public enum MailStorageReset {
    private static let logger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "core")

    public struct Outcome: Equatable, Sendable {
        /// User content still waits beside the new file (a held file that couldn't be copied yet); the apps
        /// show "Mail storage update didn't finish" and the next start tries again.
        public let carryOverPending: Bool
    }

    /// Resets the writer core's storage and finishes the host's: `core.resetStore()` on a core that is open,
    /// else `openWithReset()` (a writer opened with `Configuration.resetStore`: how one whose open failed gets a
    /// new file); then `finishStorageUpdate()` (the app DB's store split, which throws while it is blocked:
    /// the held file then waits, and the next start carries it over once the split ran); then the held content
    /// comes over. Calendar writes still under way throw `MailStorageCalendarBusy` with nothing changed; `force`
    /// ("Reset anyway") carries them over as uncertain instead (phase 7 decision 6).
    public static func run(
        core: PlainpostCore?,
        force: Bool = false,
        openWithReset: () throws -> PlainpostCore,
        finishStorageUpdate: () throws -> Void
    ) async throws -> Outcome {
        let writer: PlainpostCore
        if let core {
            try await core.resetStore(force: force)
            writer = core
        } else {
            writer = try openWithReset()
        }
        try finishStorageUpdate()
        return Outcome(carryOverPending: try await writer.carryOverHeld().carryOverPending)
    }

    /// At start, once the host's storage update ran (or was done before): brings over what a reset held, when
    /// the process ended between the reset and its carry-over. Synchronous, for the launch code that runs it
    /// before anything reads the store: without a held file (every start but one after an interrupted reset) it
    /// returns false at once, without a core call; with one it waits for the submit
    /// (`PlainpostCore.carryOverHeldAtLaunch`). Returns whether user content still waits beside the store (the
    /// apps' notice reads the files aside on its own).
    @discardableResult
    public static func carryOverHeld(core: PlainpostCore) -> Bool {
        do {
            return try core.carryOverHeldAtLaunch()?.carryOverPending ?? false
        } catch {
            logger.error("Carrying held mail storage over failed: \(String(describing: error), privacy: .public)")
            return true
        }
    }
}
