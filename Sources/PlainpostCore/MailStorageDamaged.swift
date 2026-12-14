import Foundation
import Synchronization

/// The core found its mail storage (`core-mail.sqlite`) damaged and answered `store_corrupt` (production-readiness
/// audit STO-5): SQLite read a malformed page. The writer has stopped writing to the file, so whatever the request
/// was it can't succeed until Reset Mail Storage sets the file aside and starts a new one (drafts, the outbox and
/// queued changes are carried over). Both apps throw it for the core's `store_corrupt`, from the writer core and
/// the reader cores, and the Mac's service sends it to its app over XPC.
public struct MailStorageDamaged: MailStorageDamageCarrying, Equatable, Sendable, LocalizedError {
    /// The core's message (for logs: SQLite's own words).
    public let detail: String

    public init(detail: String) {
        self.detail = detail
    }

    public var errorDescription: String? {
        "Plainpost's mail storage on this device is damaged. Reset Mail Storage to start it over; your drafts and "
            + "unsent mail are kept."
    }

    public var isMailStorageDamage: Bool { true }

    /// Whether `error` says the store is damaged: this error, or another that carries the core's `store_corrupt`
    /// (the bridge's `PlainpostCore.CoreError.failed`, which modules below the bridge can't name).
    public static func isDamage(_ error: any Error) -> Bool {
        (error as? any MailStorageDamageCarrying)?.isMailStorageDamage == true
    }
}

/// An error that may carry the core's `store_corrupt` (STO-5).
public protocol MailStorageDamageCarrying: Error {
    var isMailStorageDamage: Bool { get }
}

/// This process heard a core answer `store_corrupt` (STO-5): the signal both apps' damaged-storage prompt
/// follows. The cores' bridge reports every such answer, whatever the request (`PlainpostCore`'s calls and submits),
/// and so does the Mac app's service client for an answer its service relays. Reported once until cleared: after
/// a reset (`clear()`) the next damage reports again.
public final class MailStorageDamageMonitor: Sendable {
    /// The process's monitor.
    public static let shared = MailStorageDamageMonitor()

    /// Posted (object: the monitor, on no particular thread) when the monitor goes from clear to damaged.
    public static let damageReported = Notification.Name("PlainpostMailStorageDamageReported")

    private struct State {
        var damaged = false
        /// The app asked about this damage (`claimPrompt()`).
        var asked = false
    }

    private let state = Mutex(State())

    public init() {}

    /// A core answered `store_corrupt` since the last `clear()`.
    public var isDamaged: Bool { state.withLock { $0.damaged } }

    /// A core answered `store_corrupt`; posts `damageReported` the first time since the last `clear()`.
    public func report() {
        let first = state.withLock { state in
            defer { state.damaged = true }
            return !state.damaged
        }
        if first { NotificationCenter.default.post(name: Self.damageReported, object: self) }
    }

    /// The app's prompt may ask about the damage: true once per damage (until `clear()`), so the process asks once
    /// per session whichever view hosts the prompt, and however often it is rebuilt.
    public func claimPrompt() -> Bool {
        state.withLock { state in
            guard state.damaged, !state.asked else { return false }
            state.asked = true
            return true
        }
    }

    /// Reset Mail Storage replaced the file: damage reports, and the app asks, again from now on.
    public func clear() {
        state.withLock { $0 = State() }
    }

    /// Reports `raw` when it is a core response refused `store_corrupt`. The bytes are searched for the error's
    /// `"code":"store_corrupt"` as the core encodes it, which no string inside a response can produce (its quotes
    /// would be escaped), so a message that mentions the code isn't taken for one.
    public func inspect(_ raw: Data) {
        if Self.isStoreCorrupt(raw) { report() }
    }

    static let marker = Data(#""code":"store_corrupt""#.utf8)

    /// Whether `raw` (a response envelope, or an event carrying one) answers `store_corrupt`.
    public static func isStoreCorrupt(_ raw: Data) -> Bool {
        raw.range(of: marker) != nil
    }

    /// The core's error code for a damaged store (core-api-v1 `coreErrorCode`).
    public static let code = "store_corrupt"
}
