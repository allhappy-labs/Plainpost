import Combine
import Foundation
import PlainpostCore
import PlainpostDB
import SwiftUI

// The mail store's startup states (phase 4 plan, decisions 7 and 13; P4-f0; R4 B1, M1, M4, M5), one
// model and one look for both apps: the iPhone's `MobileMailRootView` and the Mac's mail window show
// the same strip, and the same blocking screen in place of the mail.

/// A strip over the mail about the storage update: sends it found half done (dismissable), or a
/// core that couldn't bring its old file's drafts and outbox across yet.
public struct MailStoreUpdateNotice: Equatable, Sendable {
    public let title: String
    public let message: String
    /// The user can close it, and it doesn't come back (`PlainpostAppRuntime.dismissMailStoreUpdateNotice`).
    public let isDismissable: Bool
    /// `carryOverGivenUp`'s newest file given up on (its name): closing the notice covers it and every older one.
    let givenUpThrough: String?

    init(title: String, message: String, isDismissable: Bool, givenUpThrough: String? = nil) {
        self.title = title
        self.message = message
        self.isDismissable = isDismissable
        self.givenUpThrough = givenUpThrough
    }

    public static let identifier = "mail-store.update-notice"
    public static let dismissIdentifier = "mail-store.update-notice.dismiss"

    /// The core started its storage over and couldn't bring the old file's drafts and outbox across yet: they're
    /// kept aside, nothing is lost, and the next start tries again.
    static let carryOverPending = MailStoreUpdateNotice(
        title: "Mail storage update didn't finish",
        message: "Your drafts and unsent mail are kept safe aside; Plainpost brings them back the next time it starts.",
        isDismissable: false
    )

    /// Sends that were under way when the storage update ran (their process ended mid-delivery): they're
    /// never sent again, and each shows as "may have been sent" (R4 M5).
    static func sendsMayHaveBeenSent(_ count: Int) -> MailStoreUpdateNotice {
        MailStoreUpdateNotice(
            title: count == 1
                ? "1 message may have been sent" : "\(count) messages may have been sent",
            message: count == 1
                ? "It was being sent when Plainpost updated its mail storage. Check Sent before sending it again."
                : "They were being sent when Plainpost updated its mail storage. Check Sent before sending them again.",
            isDismissable: true
        )
    }

    /// The core's file was gone at a writer's start and an empty one took its place (R4 M3).
    static let coreStoreRebuilt = MailStoreUpdateNotice(
        title: "Mail storage was rebuilt",
        message: "Plainpost's mail storage file was missing, so your mail is syncing again from your accounts. "
            + "Drafts and unsent mail that were only on this device couldn't be recovered.",
        isDismissable: true
    )

    /// The core gave up carrying an old file's user content over (STO-1): after its last attempt it renamed the file
    /// `core-mail.sqlite.failed-<ts>` and keeps it for support, never trying again, so some drafts, outbox mail or
    /// queued changes didn't come back. Closable; a later file given up on shows it again. `newest` is that file.
    static func carryOverGivenUp(_ newest: URL) -> MailStoreUpdateNotice {
        MailStoreUpdateNotice(
            title: "Some mail couldn't be restored",
            message: "Plainpost couldn't bring some drafts, unsent mail or queued changes back into its mail storage. "
                + "The old storage file is kept \(keptLocation(newest)) for support, and isn't deleted.",
            isDismissable: true, givenUpThrough: newest.lastPathComponent
        )
    }

    /// Where a file beside the core's is kept, said for this platform: the Mac's `Core` folder (home-relative), the
    /// iPhone's app data.
    static func keptLocation(_ file: URL) -> String {
        #if os(macOS)
        let folder = file.deletingLastPathComponent().path
        let home = FileManager.default.homeDirectoryForCurrentUser.path
        let shown = folder.hasPrefix(home + "/") ? "~" + folder.dropFirst(home.count) : folder
        return "in \(shown) on this Mac, as \(file.lastPathComponent)"
        #else
        return "in Plainpost's own storage on this iPhone, as \(file.lastPathComponent)"
        #endif
    }

    /// For a runtime's store: a lost core file, else the sends the split settled (each until seen), else a core
    /// file given up on that the user hasn't closed the notice for, else a core that couldn't carry its old file's
    /// user content over yet.
    public static func current(for store: SQLiteMailStore) -> MailStoreUpdateNotice? {
        let report = try? store.mailStoreStartupReport()
        if report?.coreStoreLost == true { return coreStoreRebuilt }
        if let settled = report?.settledSends, settled > 0 { return sendsMayHaveBeenSent(settled) }
        // The names end in the same-width time they were given up: a newer file sorts after the one seen.
        if let newest = store.coreStoreCarryOverGivenUp.last,
           report?.carryOverGivenUpSeen.map({ newest.lastPathComponent > $0 }) ?? true {
            return carryOverGivenUp(newest)
        }
        return store.coreStoreCarryOverPending ? carryOverPending : nil
    }

    /// The user closed `notice`: it doesn't come back.
    static func acknowledge(_ notice: MailStoreUpdateNotice, in store: SQLiteMailStore) {
        if let file = notice.givenUpThrough {
            try? store.acknowledgeCarryOverGivenUp(through: file)
        } else if notice == coreStoreRebuilt {
            try? store.acknowledgeCoreStoreLost()
        } else if notice.isDismissable {
            try? store.acknowledgeSettledSends()
        }
    }
}

/// Mail can't start, and the screen says why in place of the mail (decision 13; R4 B1, M4): the writer
/// core didn't open, or the storage update (the store split) is blocked. Nothing runs meanwhile: no
/// account is registered with the core, nothing syncs or sends, nothing is written. Try Again (or the
/// next launch) tries again.
public struct MailCantStartNotice: Equatable, Sendable, Error, LocalizedError {
    public enum Kind: Equatable, Sendable {
        /// The writer core didn't open.
        case cantStart
        /// The store split is blocked (`StoreSplitBlock`).
        case storageUpdateBlocked
    }

    public static let title = "Mail can't start"
    public static let storageUpdateTitle = "Finishing the mail storage update"
    public static let identifier = "mail-store.cant-start"
    public static let storageUpdateIdentifier = "mail-store.update-blocked"
    public static let retryIdentifier = "mail-store.cant-start.retry"

    public let kind: Kind
    /// The core's fault as it gave it, or why the update is blocked.
    public let fault: String
    /// The Mac: the problem is Plainpost Service's (its core, its split), so Try Again restarts it.
    public let isServiceSide: Bool
    /// Reset Mail Storage is the way out (R4-F4): the writer core didn't open, or the storage update is
    /// blocked in a way Try Again can't clear (`coreAlreadyLive`, a copy that failed for a reason other than a
    /// busy database). Not for a Mac app still waiting on its service.
    public let offersStorageReset: Bool

    public init(fault: String, isServiceSide: Bool = false) {
        self.init(kind: .cantStart, fault: fault, isServiceSide: isServiceSide)
    }

    init(kind: Kind, fault: String, isServiceSide: Bool, offersStorageReset: Bool = false) {
        self.kind = kind
        self.fault = fault
        self.isServiceSide = isServiceSide
        self.offersStorageReset = offersStorageReset
    }

    /// The writer core didn't open (the iPhone's own, or the Mac service's from its startup report).
    public static func coreDidNotOpen(fault: String, isServiceSide: Bool = false) -> MailCantStartNotice {
        MailCantStartNotice(kind: .cantStart, fault: fault, isServiceSide: isServiceSide, offersStorageReset: true)
    }

    /// The store split is blocked: mail stays paused until it finishes.
    public static func storageUpdateBlocked(_ block: StoreSplitBlock, isServiceSide: Bool = false) -> MailCantStartNotice {
        MailCantStartNotice(
            kind: .storageUpdateBlocked, fault: reason(block), isServiceSide: isServiceSide,
            offersStorageReset: resetClears(block))
    }

    /// Whether Reset Mail Storage clears a block: a core that already ran on its file, or a copy that failed
    /// for good. A busy database or another process's write passes on Try Again instead.
    static func resetClears(_ block: StoreSplitBlock) -> Bool {
        switch block {
        case .coreAlreadyLive: true
        case .importFailed: !block.mayPassOnRetry
        case .changedDuringImport: false
        }
    }

    static func reason(_ block: StoreSplitBlock) -> String {
        switch block {
        case .changedDuringImport:
            "Another copy of Plainpost changed your mail while it was being moved. Quit any other copy of "
                + "Plainpost (an older version still running, for one), then try again."
        case .importFailed(let table, let reason):
            "Plainpost couldn't copy your mail into its new storage"
                + (table.isEmpty ? "" : " (\(table))") + ": \(reason)"
        case .coreAlreadyLive:
            "The new mail storage already has mail Plainpost wrote there since, so Plainpost won't copy the older "
                + "mail over it."
        }
    }

    public var displayTitle: String {
        kind == .cantStart ? Self.title : Self.storageUpdateTitle
    }

    public var screenIdentifier: String {
        kind == .cantStart ? Self.identifier : Self.storageUpdateIdentifier
    }

    public var message: String {
        switch kind {
        case .cantStart:
            "Plainpost couldn't open its mail storage, so nothing was changed. Try again, or restart Plainpost.\n\n\(fault)"
        case .storageUpdateBlocked:
            "Plainpost is moving your mail to its new storage and couldn't finish yet. Mail is paused until it "
                + "does, so nothing is synced, sent or changed meanwhile, and nothing was lost.\n\n\(fault)"
        }
    }

    public var errorDescription: String? { "\(displayTitle). \(message)" }
}

/// The notice as a strip above the mail, on both apps.
public struct MailStoreUpdateNoticeStrip: View {
    let notice: MailStoreUpdateNotice
    let dismiss: (() -> Void)?

    public init(_ notice: MailStoreUpdateNotice, dismiss: (() -> Void)? = nil) {
        self.notice = notice
        self.dismiss = dismiss
    }

    public var body: some View {
        AppShellStatusStrip(
            .notice(.warning, systemImage: notice.isDismissable ? "questionmark.circle" : "arrow.triangle.2.circlepath"),
            message: "\(notice.title). \(notice.message)",
            identifier: MailStoreUpdateNotice.identifier,
            dismiss: notice.isDismissable ? dismiss : nil,
            dismissIdentifier: MailStoreUpdateNotice.dismissIdentifier
        )
    }
}

/// The blocking screen in place of the mail, on both apps. With a `reset` (the app's way to run
/// Reset Mail Storage) and a notice that offers it, a second action asks to reset, with a confirmation.
public struct MailCantStartView: View {
    let notice: MailCantStartNotice
    let retry: () -> Void
    @StateObject private var reset: MailStorageResetPrompt

    public init(_ notice: MailCantStartNotice, reset: MailStorageResetAction? = nil, retry: @escaping () -> Void) {
        self.notice = notice
        self.retry = retry
        _reset = StateObject(wrappedValue: MailStorageResetPrompt(action: reset, afterReset: retry))
    }

    public var body: some View {
        let offersReset = reset.isAvailable && notice.offersStorageReset
        AppShellPrompt(
            systemImage: notice.kind == .cantStart ? "exclamationmark.triangle" : "arrow.triangle.2.circlepath",
            title: notice.displayTitle, message: notice.message, tint: PlainpostTokens.Palette.statusWarning,
            actions: [AppShellPromptAction("Try Again", identifier: MailCantStartNotice.retryIdentifier, action: retry)]
                + (offersReset && !reset.isResetting ? [AppShellPromptAction(
                    MailStorageResetPrompt.buttonTitle, identifier: MailStorageResetPrompt.buttonIdentifier,
                    action: reset.requestReset)] : [])
                + (offersReset && reset.offersResetAnyway && !reset.isResetting ? [AppShellPromptAction(
                    MailStorageResetPrompt.resetAnywayTitle, identifier: MailStorageResetPrompt.resetAnywayIdentifier,
                    action: { reset.resetAnyway() })] : []),
            statusKind: reset.failure == nil ? .info : .error,
            statusMessage: offersReset ? reset.statusLine : nil
        )
        .accessibilityIdentifier(notice.screenIdentifier)
        .alert(MailStorageResetPrompt.confirmationTitle, isPresented: $reset.isConfirming) {
            Button(MailStorageResetPrompt.confirmButtonTitle, role: .destructive) { reset.confirm() }
                .accessibilityIdentifier(MailStorageResetPrompt.confirmIdentifier)
            Button("Cancel", role: .cancel) {}
        } message: {
            Text(reset.confirmationMessage)
        }
    }
}

/// How an app runs Reset Mail Storage (R4-F4): the iPhone in process (`MailStorageReset` on its writer
/// core), the Mac through its service (`resetMailStorage` over XPC, then a restart). `heldLocation` says
/// where the old storage file waits until its drafts and outbox are back.
public struct MailStorageResetAction: Sendable {
    public let heldLocation: String
    /// `force`: "Reset anyway" (the core carries calendar writes still under way over as uncertain); without it a
    /// reset that finds them throws `MailStorageCalendarBusy` and changes nothing.
    public let run: @Sendable (_ force: Bool) async throws -> Void

    public init(heldLocation: String, run: @escaping @Sendable (_ force: Bool) async throws -> Void) {
        self.heldLocation = heldLocation
        self.run = run
    }

    /// Where the old file waits, said for this platform: the Mac's `Core` folder beside the app DB (with a
    /// home-relative path), the iPhone's app data.
    public static func heldLocation(besideDatabase databaseURL: URL) -> String {
        #if os(macOS)
        let folder = databaseURL.deletingLastPathComponent().appendingPathComponent("Core", isDirectory: true).path
        let home = FileManager.default.homeDirectoryForCurrentUser.path
        let shown = folder.hasPrefix(home + "/") ? "~" + folder.dropFirst(home.count) : folder
        return "in \(shown) on this Mac, as core-mail.sqlite.held-…"
        #else
        return "in Plainpost's own storage on this iPhone"
        #endif
    }
}

/// Reset Mail Storage's confirmation and progress, one model for both apps (R4-F4). Asking shows the
/// confirmation; confirming runs the app's reset and then Try Again (`afterReset`), which starts mail on the new
/// storage; a failure stays on the screen with its reason, and nothing else changes.
@MainActor public final class MailStorageResetPrompt: ObservableObject {
    public static let buttonTitle = "Reset Mail Storage…"
    public static let buttonIdentifier = "mail-store.reset"
    public static let confirmationTitle = "Reset Mail Storage?"
    public static let confirmButtonTitle = "Reset Mail Storage"
    public static let confirmIdentifier = "mail-store.reset.confirm"
    public static let resettingLine = "Resetting mail storage…"

    /// What a reset does, what it keeps (and where, until it is back), and what it doesn't keep.
    public static func confirmationMessage(heldLocation: String) -> String {
        "Plainpost sets its current mail storage aside and starts a new one. Your mail stays on your accounts' "
            + "servers and is downloaded again, which can take a while.\n\n"
            + "Kept: drafts, unsent and queued mail, labels, and changes not yet sent to your mail servers. Plainpost "
            + "moves them into the new storage; until then they wait in the old storage file, kept aside "
            + "\(heldLocation), and are never deleted.\n\n"
            + "Not kept: the Smart Inbox sorting AI already did for downloaded mail."
    }

    public static let resetAnywayTitle = "Reset Anyway"
    public static let resetAnywayIdentifier = "mail-store.reset.anyway"
    /// Calendar writes were still under way (decision 6): nothing changed; Reset Anyway doesn't wait for them.
    public static let calendarBusyLine = "Plainpost didn’t reset its mail storage: calendar changes are still being saved. "
        + "Wait a moment and try again, or reset anyway — those changes are then checked again later and may need to be redone."

    /// The reset didn't run to the end; nothing else was changed, and Try Again or another reset may follow.
    public static func failureLine(_ error: any Error) -> String {
        "Plainpost couldn't reset its mail storage: \(error.localizedDescription) Your drafts and unsent mail are "
            + "kept; try again."
    }

    @Published public var isConfirming = false
    @Published public private(set) var isResetting = false
    @Published public private(set) var failure: String?
    /// The last reset found calendar writes under way: the screen offers Reset Anyway.
    @Published public private(set) var offersResetAnyway = false

    private let action: MailStorageResetAction?
    private let afterReset: () -> Void

    public init(action: MailStorageResetAction?, afterReset: @escaping () -> Void) {
        self.action = action
        self.afterReset = afterReset
    }

    /// The app can reset (the screen still asks the notice whether it offers it).
    public var isAvailable: Bool { action != nil }

    public var confirmationMessage: String {
        Self.confirmationMessage(heldLocation: action?.heldLocation ?? "on this device")
    }

    /// The line under the actions: resetting, or why the last reset failed.
    public var statusLine: String? { isResetting ? Self.resettingLine : failure }

    public func requestReset() {
        guard action != nil, !isResetting else { return }
        isConfirming = true
    }

    /// Runs the reset; the returned task is for tests. `force` is Reset Anyway's.
    @discardableResult
    public func confirm(force: Bool = false) -> Task<Void, Never>? {
        isConfirming = false
        guard let action, !isResetting else { return nil }
        isResetting = true
        failure = nil
        offersResetAnyway = false
        return Task { [weak self] in
            do {
                try await action.run(force)
                guard let self else { return }
                self.isResetting = false
                self.afterReset()
            } catch is MailStorageCalendarBusy {
                guard let self else { return }
                self.isResetting = false
                self.failure = Self.calendarBusyLine
                self.offersResetAnyway = true
            } catch {
                guard let self else { return }
                self.isResetting = false
                self.failure = Self.failureLine(error)
            }
        }
    }

    /// Reset Anyway: the same reset, not waiting for the calendar's writes (the confirmation was already given).
    @discardableResult
    public func resetAnyway() -> Task<Void, Never>? {
        guard offersResetAnyway else { return nil }
        return confirm(force: true)
    }
}

/// This app's own core didn't open: the core's error, and whether it was its open code for a store it can't use
/// (`PlainpostCore.openStoreUnusable`).
public struct MailCoreOpenFailure: Error, Equatable, Sendable {
    public let description: String
    public let storeUnusable: Bool

    public init(description: String, storeUnusable: Bool = false) {
        self.description = description
        self.storeUnusable = storeUnusable
    }
}

/// Opens this app's own mail core before its mail, for both apps (R5): the iPhone's writer core and the Mac app's
/// reader core. Its mail reads all go through that core, so without it nothing can show: the app shows
/// "Mail can't start" (with Reset Mail Storage) in place of the mail, and Try Again calls `notice()` again, which
/// tries to open the core again. A core already open stays open (one per process); `open` returns at once then.
public struct MailCoreLaunch: Sendable {
    let open: @Sendable () -> MailCoreOpenFailure?

    /// `open` opens the core, or returns the one already open; nil when it's open, else why it isn't.
    public init(open: @escaping @Sendable () -> MailCoreOpenFailure?) {
        self.open = open
    }

    /// Nil once the core is open (opening it now if it isn't yet); else "Mail can't start" with the core's fault.
    public func notice() -> MailCantStartNotice? {
        guard let failure = open() else { return nil }
        return .coreDidNotOpen(fault: MailCantStartFault.text(failure.description, storeUnusable: failure.storeUnusable))
    }

    /// `notice()`, thrown.
    public func requireOpen() throws {
        if let notice = notice() { throw notice }
    }
}

extension MailCantStartNotice {
    /// The notice for a store that didn't open because of its core file; nil for any other error.
    public static func from(_ error: any Error) -> MailCantStartNotice? {
        if let notice = error as? MailCantStartNotice { return notice }
        if case .coreStoreMissing? = error as? CoreStoreAttachError {
            return MailCantStartNotice(fault: "The mail storage file (Core/core-mail.sqlite) is missing.")
        }
        return nil
    }
}

/// Whether a migrated store's mail may start (R4 B1, M1, M4), for both apps: nothing may register an
/// account with the core, install its writer, sync or send while it throws.
public enum MailStoreStartupGate {
    /// Throws the blocking notice when:
    /// - this process's split (the iPhone's) was blocked;
    /// - the writer's report (the Mac service's) says its split is blocked and the app DB isn't split;
    /// - the writer's report says its core didn't open (the Mac service's; the iPhone's own core
    ///   failure stops it before any store opens).
    public static func check(_ store: SQLiteMailStore, writerIsThisProcess: Bool) throws {
        if case .blocked(let block) = store.storeSplitOutcome {
            throw MailCantStartNotice.storageUpdateBlocked(block, isServiceSide: !writerIsThisProcess)
        }
        guard let report = try? store.mailStoreStartupReport() else { return }
        if !writerIsThisProcess, let fault = report.writerCoreFault {
            throw MailCantStartNotice.coreDidNotOpen(fault: fault, isServiceSide: true)
        }
        if let block = report.splitBlock, (try? store.storeSplitStatus()) == .pending {
            throw MailCantStartNotice.storageUpdateBlocked(block, isServiceSide: !writerIsThisProcess)
        }
    }
}

/// The Mac app's mail store needs its service's core file (`Core/core-mail.sqlite`, which the service's
/// writer core creates before it answers). The app never creates it: it waits a moment for it, and
/// without it the window shows "Mail can't start" with Try Again. The waits run off the main actor
/// (R4 swift-parity m4): they sleep between polls.
public enum MacCoreStoreWait {
    public static func waitForServiceCoreStore(
        besideDatabase databaseURL: URL, timeout: Duration = .seconds(3), poll: Duration = .milliseconds(50)
    ) async throws {
        #if os(macOS)
        // Test stores have a core file of their own (`SQLiteMailStore.CoreStoreAttachment.automatic`).
        guard !SQLiteMailStore.runsUnderXCTest else { return }
        let path = SQLiteMailStore.coreStoreURL(besideDatabase: databaseURL).path
        let clock = ContinuousClock()
        let deadline = clock.now + timeout
        while !FileManager.default.fileExists(atPath: path) {
            guard clock.now < deadline else {
                throw MailCantStartNotice(
                    fault: "Plainpost Service hasn't created the mail storage file (Core/core-mail.sqlite).",
                    isServiceSide: true
                )
            }
            try await Task.sleep(for: poll)
        }
        #endif
    }

    /// The app migrates its database only after the service did (`SQLiteMailStore.writerHasMigrated`): on a
    /// fresh install the service creates the database, migrates and splits it right after it opens its core,
    /// so the app waits a moment more; without it the window shows "Mail can't start" with Try Again.
    public static func waitForServiceMigration(
        databaseURL: URL, timeout: Duration = .seconds(10), poll: Duration = .milliseconds(50)
    ) async throws {
        #if os(macOS)
        guard !SQLiteMailStore.runsUnderXCTest else { return }
        let clock = ContinuousClock()
        let deadline = clock.now + timeout
        while !(await Task.detached { SQLiteMailStore.writerHasMigrated(databaseAt: databaseURL.path) }.value) {
            guard clock.now < deadline else {
                throw MailCantStartNotice(
                    fault: "Plainpost Service hasn't finished preparing the mail database.", isServiceSide: true
                )
            }
            try await Task.sleep(for: poll)
        }
        #endif
    }
}
