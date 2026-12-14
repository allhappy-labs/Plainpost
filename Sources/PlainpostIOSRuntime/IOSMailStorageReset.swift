import Foundation
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostProtocolTypes

/// The iPhone's Reset Mail Storage (R4-F4): `MailStorageReset` on the process's writer core, in process. The
/// app target links no `PlainpostCoreNodeStore`, so it runs it through here.
public enum IOSMailStorageReset {
    /// Resets the writer core's storage (`PlainpostCoreRuntime.current`, or `openWithReset` when it didn't
    /// open), runs `finishStorageUpdate` (the app DB's store split), then brings the held drafts and outbox over.
    /// Returns whether user content still waits aside.
    @discardableResult
    public static func run(
        force: Bool = false, openWithReset: () throws -> PlainpostCore, finishStorageUpdate: () throws -> Void
    ) async throws -> Bool {
        let current = PlainpostCoreRuntime.current.flatMap { $0.configuration.role == .writer ? $0 : nil }
        return try await MailStorageReset.run(
            core: current, force: force, openWithReset: openWithReset, finishStorageUpdate: finishStorageUpdate
        ).carryOverPending
    }

    /// At start, after the store split: what a reset held comes over (at once, without a core call, when nothing
    /// is held; `MailStorageReset.carryOverHeld(core:)`).
    public static func carryOverHeld() {
        guard let core = PlainpostCoreRuntime.current, core.configuration.role == .writer else { return }
        MailStorageReset.carryOverHeld(core: core)
    }
}
