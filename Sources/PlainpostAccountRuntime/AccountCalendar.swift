import Foundation
import PlainpostNodeTransport

public protocol CalendarServing: Sendable {
    func capabilities() async throws -> NodeCalendarCapabilities
    func connections() async throws -> [NodeCalendarConnection]
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot
    func event(id: String) async throws -> NodeCalendarEvent
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation]
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt]
    /// Receipt metadata and terminal give-ups together, so confirmed creates can record
    /// their device effects even when invitation delivery was later abandoned.
    func receiptSnapshot(operationIDs: [String]) async throws -> (receipts: [NodeCalendarReceipt], abandoned: [String])
    /// Durable receipts observed by any surface of the same account authority.
    func receiptUpdates() async -> AsyncStream<NodeCalendarReceipt>
    /// `window` with the core's resolved times (P7-u1); a service with no core behind it carries none.
    func timedWindow(_ request: NodeCalendarWindowRequest) async throws -> CalendarTimedWindow
}

extension CalendarServing {
    public func receiptSnapshot(operationIDs: [String]) async throws -> (receipts: [NodeCalendarReceipt], abandoned: [String]) {
        (try await receipts(operationIDs: operationIDs), [])
    }
    public func receiptUpdates() async -> AsyncStream<NodeCalendarReceipt> { AsyncStream { $0.finish() } }
    public func timedWindow(_ request: NodeCalendarWindowRequest) async throws -> CalendarTimedWindow {
        CalendarTimedWindow(snapshot: try await window(request))
    }
}

/// One event's times as the core resolved them in the window's zone (phase 7 decision 11): Unix milliseconds and, for
/// an all-day event, its days (end exclusive).
public struct CalendarWindowEventTimes: Equatable, Sendable {
    public var startInstant: Int
    public var endInstant: Int
    public var startDay: String?
    public var endDay: String?

    public init(startInstant: Int, endInstant: Int, startDay: String? = nil, endDay: String? = nil) {
        self.startInstant = startInstant
        self.endInstant = endInstant
        self.startDay = startDay
        self.endDay = endDay
    }
}

/// A window with what the core resolved for each event (`times[i]` is `snapshot.events[i]`'s; nil where the service
/// resolves nothing, as the Node client didn't) and which account each event is of (P7-u1).
public struct CalendarTimedWindow: Equatable, Sendable {
    public var snapshot: NodeCalendarWindowSnapshot
    public var times: [CalendarWindowEventTimes?]

    public init(snapshot: NodeCalendarWindowSnapshot, times: [CalendarWindowEventTimes?] = []) {
        self.snapshot = snapshot
        self.times = times
    }
}

/// What an imported operation is (decision 12's `CalendarFollowOperation`).
public enum CalendarFollowedOperation: String, Sendable {
    case create, response
}

/// One account's calendar as the views hold it (P7-u1): the `CalendarServing` seam plus whose it is, its identity (a
/// new instance after an account change), its end, and what the core adds (its changes, the window's resolved times).
/// `CoreCalendarAccount` and `CoreMergedCalendar` are the apps' (the core's calendar, the one production
/// `CalendarServing`; P7-d deleted the Swift Node client and its `PlainpostCalendarAuthority`).
public protocol AccountCalendar: CalendarServing, AnyObject {
    /// The account the calendar's commands go to (the merged calendar's first).
    var accountID: String { get }
    func invalidate() async
    /// The sending mailboxes Settings offers (re-read each time; empty when unknown).
    func currentSendingMailboxes() async -> [CalendarSendingMailbox]
    /// Every `calendarChanged` the core announces for this calendar's accounts (empty with no core behind it).
    func calendarChanges() async -> AsyncStream<CoreCalendarChange>
    /// Hands an operation the app started before the switch to the core (decision 12's import): true when the core
    /// knew it already. Throws when the core didn't take it (the caller keeps it for the next launch).
    func followOperation(_ command: NodeCalendarCommand, operation: CalendarFollowedOperation) async throws -> Bool
    /// The account a connection belongs to (the first account for one this calendar hasn't seen).
    func accountID(ofConnection connectionID: String) async -> String
    /// Every account this calendar covers, in its order (one for a single account's calendar).
    var calendarAccountIDs: [String] { get }
    /// The covered accounts whose calendar is this device's own (Direct, P7-u2): Settings sets each up on its own,
    /// with its own CalDAV server and password. Empty when every account is on the Node.
    var directAccountIDs: Set<String> { get }
    /// A new connection for one of `calendarAccountIDs` (the others go to `accountID`, as `configure(_:)`).
    func configure(_ command: NodeCalendarConnectionCommand, accountID: String) async throws -> NodeCalendarConnectionResult
    /// Tells the calendar which account sent these operations (a ledger's entries after a relaunch): their receipts are
    /// read there first.
    func rememberOperations(_ operationIDs: [String], accountID: String) async
    /// `CalendarAccess` for one of `calendarAccountIDs` (P7-g2: a Direct Google account's `needsCalendarAccess`); nil
    /// where no core answers it.
    func calendarAccess(accountID: String) async throws -> CoreCalendarAccess?
    /// The invitations of messages of one mail account (`accountID`, nil when unknown): a merged calendar asks that
    /// account's calendar, and nothing of an account it doesn't cover (P7-u3).
    func invitations(messageIDs: [String], accountID: String?) async throws -> [NodeCalendarInvitation]
}

public extension AccountCalendar {
    var calendarAccountIDs: [String] { [accountID] }
    var directAccountIDs: Set<String> { [] }
    func configure(_ command: NodeCalendarConnectionCommand, accountID: String) async throws -> NodeCalendarConnectionResult {
        try await configure(command)
    }
    func rememberOperations(_ operationIDs: [String], accountID: String) async {}
    func calendarAccess(accountID: String) async throws -> CoreCalendarAccess? { nil }
    func invitations(messageIDs: [String], accountID: String?) async throws -> [NodeCalendarInvitation] {
        guard accountID.map(calendarAccountIDs.contains) ?? true else { return [] }
        return try await invitations(messageIDs: messageIDs)
    }
}

public struct CalendarSendingMailbox: Equatable, Sendable, Identifiable {
    public let id: String
    public let name: String
    public init(id: String, name: String) { self.id = id; self.name = name }
}
