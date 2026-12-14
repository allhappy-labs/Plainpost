import Combine
import Foundation
import PlainpostAccountRuntime
import PlainpostProtocolTypes
import SwiftUI

/// What the device calendar file has to say (R7, `CalendarAccessResult.store`), on both apps: over the week, in
/// Settings › Calendars and, while a restore runs, in place of "Connect a calendar". The file is the device's, so the
/// core reports it on every account's answer, and announces `calendarChanged{access}` when it changes.
enum CalendarStoreNotice: Equatable, Identifiable, Sendable {
    /// A storage reset's carry-over hasn't copied the calendar connections across yet: they may look missing, and
    /// invitation replies wait. Nothing is to be set up again.
    case restoring
    /// The carry-over was given up on: the connections are lost to the app, and `file` is kept for support. Until
    /// the user closes it (keyed by the file's name).
    case restoreFailed(file: String)
    /// Deleted accounts whose data a kept calendar file still holds (it couldn't be read); retried at every launch.
    case unerasedAccounts(Int)

    var id: String {
        switch self {
        case .restoring: "restoring"
        case let .restoreFailed(file): "restoreFailed." + file
        case .unerasedAccounts: "unerasedAccounts"
        }
    }

    static let restoringTitle = "Calendar data is being restored"
    static let restoringMessage = "Your calendars show again once it finishes, and invitation replies are sent then. There’s nothing to set up again."
    static let restoreFailedTitle = "Calendar data couldn’t be restored"
    static let restoreFailedMessage = "Reconnect your calendar in Settings › Calendars. The old calendar file is kept for support."
    /// Settings › Calendars itself says it without sending the user where they already are.
    static let restoreFailedMessageInSettings = "Reconnect your calendar. The old calendar file is kept for support."

    var title: String {
        switch self {
        case .restoring: Self.restoringTitle
        case .restoreFailed: Self.restoreFailedTitle
        case let .unerasedAccounts(count):
            count == 1 ? "A deleted account’s calendar data is still on this device"
                : "\(count) deleted accounts’ calendar data is still on this device"
        }
    }

    var message: String { message(inSettings: false) }

    /// `inSettings`: shown in Settings › Calendars, which needs no directions to itself.
    func message(inSettings: Bool) -> String {
        switch self {
        case .restoring: Self.restoringMessage
        case .restoreFailed: inSettings ? Self.restoreFailedMessageInSettings : Self.restoreFailedMessage
        case .unerasedAccounts:
            "It’s in a kept calendar file Plainpost couldn’t read to erase it. Plainpost tries again each time it starts."
        }
    }

    /// The whole notice as one line (a strip, a status row).
    var text: String { text(inSettings: false) }

    func text(inSettings: Bool) -> String { "\(title). \(message(inSettings: inSettings))" }

    var isDismissable: Bool {
        if case .restoreFailed = self { return true }
        return false
    }

    /// Over the week as well as in Settings › Calendars. A deleted account's leftovers are said in Settings only.
    var showsOverWeek: Bool {
        if case .unerasedAccounts = self { return false }
        return true
    }

    var systemImage: String {
        switch self {
        case .restoring: "arrow.triangle.2.circlepath"
        case .restoreFailed: "exclamationmark.triangle"
        case .unerasedAccounts: "externaldrive.badge.exclamationmark"
        }
    }

    var kind: StatusKind { self == .restoring ? .info : .warning }

    var identifier: String {
        switch self {
        case .restoring: "calendar.store.restoring"
        case .restoreFailed: "calendar.store.restoreFailed"
        case .unerasedAccounts: "calendar.store.unerased"
        }
    }

    /// The notices for `state`, most pressing first; a failed restore the user closed doesn't come back. While a restore
    /// runs, an older one given up on isn't said (the core keeps both when a newer file waits): "reconnect" would
    /// contradict "nothing to set up again", and no setup is offered meanwhile. It shows once the restore ends.
    static func notices(for state: CoreAPIV1.CalendarStoreState?, dismissed: Set<String>) -> [CalendarStoreNotice] {
        guard let state else { return [] }
        var notices: [CalendarStoreNotice] = []
        if state.carryOverPending { notices.append(.restoring) }
        if !state.carryOverPending, let file = state.carryOverFailedFile, !file.isEmpty, !dismissed.contains(file) {
            notices.append(.restoreFailed(file: file))
        }
        if let count = state.unerasedAccounts, count > 0 { notices.append(.unerasedAccounts(count)) }
        return notices
    }

    /// What a read of the file's state found.
    enum Reading: Equatable, Sendable {
        /// The core answered: nil is nothing to report (or no calendar to ask).
        case state(CoreAPIV1.CalendarStoreState?)
        /// It couldn't be read (a failed call; the calendar unavailable with no state, as during a storage reset's
        /// swap): the notices shown stand. Never "the restore ended", which would offer Connect mid-restore.
        case unreadable

        /// The state read, or nil when it couldn't be.
        var state: CoreAPIV1.CalendarStoreState? { if case let .state(state) = self { state } else { nil } }
    }

    /// The device calendar file's state, as the core reports it on any account's `CalendarAccess` whatever its route
    /// (the file is the device's: a device whose last Direct account went still hears about it). One call, on the
    /// calendar's first account.
    static func read(_ calendar: (any AccountCalendar)?) async -> Reading {
        guard let calendar, let accountID = calendar.calendarAccountIDs.first else { return .state(nil) }
        do {
            guard let access = try await calendar.calendarAccess(accountID: accountID) else { return .state(nil) }
            // An unavailable answer says nothing of the file (the core couldn't read it either), unless it carries it.
            if access.state == .unavailable, access.store == nil { return .unreadable }
            return .state(access.store)
        } catch {
            return .unreadable
        }
    }

    /// The notices after `reading`: the ones shown stand when it couldn't be read.
    static func notices(after reading: Reading, current: [CalendarStoreNotice], dismissed: Set<String>) -> [CalendarStoreNotice] {
        guard case let .state(state) = reading else { return current }
        return notices(for: state, dismissed: dismissed)
    }
}

/// The failed restores the user closed, by the kept file's name: one list for both surfaces and both apps' hosts.
/// Closing it in one place closes it in every open one (`dismissedFiles`: the week and Settings follow it).
@MainActor
final class CalendarStoreNoticeDismissals {
    static let shared = CalendarStoreNoticeDismissals()
    static let key = "plainpost.calendar.store.dismissedFailedFiles"
    private let defaults: UserDefaults
    private let dismissedSubject = PassthroughSubject<String, Never>()

    init(defaults: UserDefaults = .standard) { self.defaults = defaults }

    /// Each kept file's name as it is closed, wherever it was.
    var dismissedFiles: AnyPublisher<String, Never> { dismissedSubject.eraseToAnyPublisher() }

    var dismissed: Set<String> { Set(defaults.stringArray(forKey: Self.key) ?? []) }

    func dismiss(_ notice: CalendarStoreNotice) {
        guard case let .restoreFailed(file) = notice else { return }
        var files = defaults.stringArray(forKey: Self.key) ?? []
        guard !files.contains(file) else { return }
        files.append(file)
        // A few names at most; older ones name files long gone.
        defaults.set(Array(files.suffix(16)), forKey: Self.key)
        dismissedSubject.send(file)
    }

    /// `notices` with `file`'s failed restore gone (another surface closed it).
    static func removing(_ file: String, from notices: [CalendarStoreNotice]) -> [CalendarStoreNotice] {
        notices.filter { $0 != .restoreFailed(file: file) }
    }
}

/// The notices as rows, on both apps: a strip over the week, a section in Settings › Calendars.
struct CalendarStoreNoticeStrip: View {
    let notice: CalendarStoreNotice
    /// In Settings › Calendars (its words don't send the user there).
    var inSettings = false
    let dismiss: () -> Void

    var body: some View {
        PlainpostNotice(
            notice.kind, message: notice.text(inSettings: inSettings), systemImage: notice.systemImage, style: .strip,
            dismiss: notice.isDismissable ? dismiss : nil, dismissIdentifier: notice.identifier + ".dismiss"
        )
        .accessibilityIdentifier(notice.identifier)
    }
}
