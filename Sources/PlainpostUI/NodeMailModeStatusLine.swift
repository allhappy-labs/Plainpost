import Combine
import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes
import PlainpostServiceIPC
import SwiftUI
#if os(macOS)
import AppKit
#endif

/// The mailbox header's Sync Node status line. The service owns the Node
/// session, fallback and reconnect; the app only renders the status it
/// reports and holds no Node session for mail.
public enum NodeMailModeStatusLine {
    public static func text(for status: PlainpostNodeMailModeStatus?, wording: NodeWording = .current) -> String? {
        switch status?.state {
        case .connectedDirectly: "\(wording.productName) unavailable — connected directly"
        case .updateRequired: wording.isHosted ? PlainpostSyncCopy.notAvailableNow : "Update your server"
        case .reconnectRequired: "Reconnect \(wording.productName)"
        // ENG-4: the Node refuses this device's requests because its clock is off; reconnecting can't fix that.
        case .clockWrong: clockWrongLine(wording: wording)
        // The version handshake: this app is too old for the Node. Neither reconnecting nor waiting helps.
        case .appUpdateRequired: appUpdateRequiredLine(wording: wording)
        case .connected, .noNode, nil: nil
        }
    }

    /// What the line offers to do about its state, besides saying it.
    public static func action(for status: PlainpostNodeMailModeStatus?) -> NodeMailModeStatusAction? {
        status?.state == .clockWrong ? .fixDateAndTime : nil
    }

    /// The device clock is more than 4 minutes off the Node's (ENG-4): "your server" or "Plainpost Sync" is what it's
    /// compared with.
    static func clockWrongLine(wording: NodeWording) -> String {
        "Check this device’s date and time to sync with \(wording.theName)"
    }

    /// This app's protocol level is below the lowest the Node serves it (`client_update_required`).
    static func appUpdateRequiredLine(wording: NodeWording) -> String {
        "Update Plainpost to sync with \(wording.theName)"
    }
}

/// Something the status line can do about its state.
public enum NodeMailModeStatusAction: Equatable, Sendable {
    /// The device clock is wrong (ENG-4): the system's Date & Time settings.
    case fixDateAndTime
}

/// The system's Date & Time settings, where a wrong device clock is fixed (ENG-4). The Mac opens them directly; iOS
/// has no public link into Settings › General, so the iPhone says where they are instead.
enum DeviceDateTimeSettings {
    #if os(macOS)
    /// System Settings › General › Date & Time (macOS 13 and later).
    static let url = URL(string: "x-apple.systempreferences:com.apple.Date-Time-Settings.extension")
    #else
    static let url: URL? = nil
    #endif

    /// The open action's title where there is one.
    static var openTitle: String? { url == nil ? nil : "Open Date & Time Settings" }

    /// Where to fix it, in this platform's words.
    static var instructions: String {
        #if os(macOS)
        "Open System Settings › General › Date & Time and turn on “Set time and date automatically”."
        #else
        "Open Settings › General › Date & Time and turn on Set Automatically."
        #endif
    }

    /// Opens the Date & Time settings; false where this platform can't.
    @MainActor @discardableResult
    static func open() -> Bool {
        #if os(macOS)
        guard let url else { return false }
        return NSWorkspace.shared.open(url)
        #else
        return false
        #endif
    }
}

/// A send the service reported as queued ("Queued for Sync Node") that later
/// ended without a confirmed delivery.
public struct NodeSendOutcomeNotice: Equatable, Identifiable, Sendable {
    /// The intent's operation ID.
    public let id: String
    public let message: String
    let settledAt: Date

    /// At most this many outcomes are read per refresh.
    static let loadLimit = 20
    static let noSubject = "(no subject)"

    static func message(for state: MailIntentState, subject: String, reason: DirectDeferralReason? = nil) -> String? {
        switch state {
        case .failed:
            if let reason {
                "Couldn't send “\(subject)”. \(reason.message) It's in Drafts."
            } else {
                "Couldn't send “\(subject)”. It's in Drafts."
            }
        case .unconfirmed, .unconfirmedAfterRemoval:
            "“\(subject)” may have been sent. Check Sent before sending it again."
        case .pending, .dispatching, .admitted, .confirmed, .uncertain:
            nil
        }
    }

    /// Send outcomes settled after `watermark` that no request reported
    /// (the router marks the ones it returned to the user's own request),
    /// oldest first. An indexed, bounded query; a read error yields none and
    /// the next refresh retries.
    static func load(store: SQLiteMailStore, after watermark: Date, afterOperationID: String = "") -> [NodeSendOutcomeNotice] {
        guard let rows = try? store.unreportedSendOutcomes(after: watermark, afterOperationID: afterOperationID, limit: loadLimit)
        else { return [] }
        return rows.compactMap { row in
            let subject = row.draftID
                .flatMap { try? store.draft(id: $0).subject }
                .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
                .flatMap { $0.isEmpty ? nil : $0 } ?? noSubject
            guard let message = message(for: row.state, subject: subject, reason: row.deferralReason) else { return nil }
            return NodeSendOutcomeNotice(id: row.operationID, message: message, settledAt: row.updatedAt)
        }
    }
}

extension PlainpostNodeMailModeStatus {
    /// The status line's status from the core's `NodeClientStatus` (decision 6; P6-h2): the device's state, the
    /// Node-backed accounts and their waiting changes. `unknown` (the supervisor's persisted row is missing or stale:
    /// the service isn't running, or hasn't probed since the account was bound) shows no line, as the Swift
    /// supervisor's `noNode` before its first probe did.
    public init(clientStatus: CoreAPIV1.NodeClientStatusResult) {
        let state: State = switch clientStatus.state {
        case .noNode?, nil: .noNode
        case .connected?, .unknown?: .connected
        case .connectedDirectly?: .connectedDirectly
        case .updateRequired?: .updateRequired
        case .reconnectRequired?: .reconnectRequired
        case .clockWrong?: .clockWrong
        case .appUpdateRequired?: .appUpdateRequired
        }
        let accounts = clientStatus.accounts ?? []
        self.init(
            state: accounts.isEmpty ? .noNode : state,
            nodeBackedAccountCount: accounts.count,
            waitingIntentCount: accounts.reduce(0) { $0 + Int($1.waitingIntentCount) })
    }

    /// The store's reader core's `NodeClientStatus` as the status line reads it.
    public static func read(from store: SQLiteMailStore) throws -> PlainpostNodeMailModeStatus {
        PlainpostNodeMailModeStatus(clientStatus: try store.nodeClientStatus())
    }
}

/// Reads the core's `NodeClientStatus` (the app's reader core, P6-h2) for the status line and the shared store's
/// journal for send outcome notices, when a signal says they may have changed (`MailActivityCoordinator`: the core's
/// `NodeClientState`, as `CoreChangeSignal.nodeStatusChanged`; `.accounts` and `.operations` changes), never on a
/// timer (client-runtime B4a). A dismissed notice never returns: the dismissal watermark is kept in user defaults.
@MainActor
public final class NodeMailModeStatusModel: ObservableObject {
    static let watermarkKey = "PlainpostNodeSendNoticeWatermark"
    /// The dismissed notice's operation ID: the watermark's tiebreak, so a
    /// second outcome with the same timestamp is still shown.
    static let watermarkIDKey = "PlainpostNodeSendNoticeWatermarkID"

    @Published public private(set) var statusLine: String?
    /// What the line offers to do (open Date & Time while the clock is wrong); nil when it only says.
    @Published public private(set) var statusAction: NodeMailModeStatusAction?
    @Published public private(set) var notice: NodeSendOutcomeNotice?
    /// The iPhone's wrong-clock notice was closed: it stays closed until the clock is fixed and goes wrong again.
    @Published public private(set) var clockNoticeDismissed = false

    /// The wrong-clock notice (the iPhone shows it, having no status line): the line and where to fix it.
    public var clockNotice: String? {
        guard statusAction == .fixDateAndTime, !clockNoticeDismissed else { return nil }
        return statusLine
    }

    private let fetchStatus: (@Sendable () async throws -> PlainpostNodeMailModeStatus)?
    private let store: SQLiteMailStore?
    private let defaults: UserDefaults
    private let now: @Sendable () -> Date
    private var pending: [NodeSendOutcomeNotice] = []
    private var refreshGeneration: UInt64 = 0

    public init(
        fetchStatus: (@Sendable () async throws -> PlainpostNodeMailModeStatus)?,
        store: SQLiteMailStore?,
        defaults: UserDefaults = .standard,
        now: @escaping @Sendable () -> Date = Date.init
    ) {
        self.fetchStatus = fetchStatus
        self.store = store
        self.defaults = defaults
        self.now = now
    }

    /// No service and no store: shows nothing (previews, iOS without a service).
    public static func inactive() -> NodeMailModeStatusModel {
        NodeMailModeStatusModel(fetchStatus: nil, store: nil)
    }

    public func refresh() async {
        await refresh(canPublish: { true })
    }

    func refresh(canPublish: () -> Bool) async {
        guard !Task.isCancelled else { return }
        refreshGeneration &+= 1
        let generation = refreshGeneration
        let line: String?
        var action: NodeMailModeStatusAction?
        if let fetchStatus {
            let status = try? await fetchStatus()
            guard !Task.isCancelled, generation == refreshGeneration, canPublish() else { return }
            line = NodeMailModeStatusLine.text(for: status) ?? deferralLine()
            action = NodeMailModeStatusLine.action(for: status)
        } else {
            guard canPublish() else { return }
            line = deferralLine()
        }
        // Read again on every signal: an unchanged line isn't news (a publish redraws the window).
        if statusLine != line { statusLine = line }
        if statusAction != action {
            statusAction = action
            if action == nil, clockNoticeDismissed { clockNoticeDismissed = false }
        }
        loadNotices()
    }

    /// A change of an account in fallback that is waiting because the mail
    /// server or Google could not be reached: it is retried, then fails. The
    /// line names the account (the most recent one when several wait).
    private func deferralLine() -> String? {
        guard let waiting = (try? store?.pendingDirectDeferrals())?.first else { return nil }
        return "\(waiting.accountName): \(waiting.reason.message) It will retry."
    }

    /// Closes the wrong-clock notice until the clock is right again.
    public func dismissClockNotice() {
        guard statusAction == .fixDateAndTime else { return }
        clockNoticeDismissed = true
    }

    public func dismissNotice() {
        guard let notice else { return }
        let current = currentWatermark()
        if (notice.settledAt, notice.id) > (current.date, current.id) {
            defaults.set(notice.settledAt.timeIntervalSince1970, forKey: Self.watermarkKey)
            defaults.set(notice.id, forKey: Self.watermarkIDKey)
        }
        let watermark = currentWatermark()
        pending.removeAll { ($0.settledAt, $0.id) <= (watermark.date, watermark.id) }
        self.notice = pending.first
    }

    private func currentWatermark() -> (date: Date, id: String) {
        if defaults.object(forKey: Self.watermarkKey) != nil {
            return (Date(timeIntervalSince1970: defaults.double(forKey: Self.watermarkKey)),
                    defaults.string(forKey: Self.watermarkIDKey) ?? "")
        }
        // First run: outcomes from before this app knew about notices are
        // not replayed.
        let start = now()
        defaults.set(start.timeIntervalSince1970, forKey: Self.watermarkKey)
        defaults.set("", forKey: Self.watermarkIDKey)
        return (start, "")
    }

    private func loadNotices() {
        guard let store else {
            pending = []
            notice = nil
            return
        }
        let watermark = currentWatermark()
        pending = NodeSendOutcomeNotice.load(store: store, after: watermark.date, afterOperationID: watermark.id)
        if notice != pending.first { notice = pending.first }
    }
}

/// The status line under the mailbox title: small and secondary. A line with an action (the wrong clock's Date &
/// Time settings) is a link to it where the platform can open it.
struct NodeMailModeStatusLineView: View {
    let text: String
    var action: NodeMailModeStatusAction? = nil

    var body: some View {
        if action == .fixDateAndTime, let title = DeviceDateTimeSettings.openTitle {
            Button { DeviceDateTimeSettings.open() } label: {
                Label(text, systemImage: "clock.badge.exclamationmark")
                    .labelStyle(.titleAndIcon)
                    .font(.caption2)
                    .foregroundStyle(PlainpostTokens.Palette.statusWarning)
                    .lineLimit(1)
            }
            .buttonStyle(.plain)
            .help(DeviceDateTimeSettings.instructions)
            .accessibilityLabel(text)
            .accessibilityHint(title)
            .accessibilityIdentifier("mailbox.header.sync-node-status")
        } else {
            Text(text)
                .font(.caption2)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .lineLimit(1)
                .accessibilityIdentifier("mailbox.header.sync-node-status")
        }
    }
}

/// The wrong device clock, as a notice where no status line shows (the iPhone's mail list): what's wrong, where to fix
/// it, and the settings button where the platform can open them.
struct NodeClockWrongNoticeView: View {
    let line: String
    let dismiss: () -> Void
    private static let glyph = "clock.badge.exclamationmark"
    private static let dismissIdentifier = "mailbox.sync-node.clock-notice.dismiss"

    var body: some View {
        Group {
            if let title = DeviceDateTimeSettings.openTitle {
                PlainpostNotice(
                    .warning, title: line, message: DeviceDateTimeSettings.instructions, systemImage: Self.glyph,
                    style: .card, dismiss: dismiss, dismissIdentifier: Self.dismissIdentifier
                ) {
                    Button(title) { DeviceDateTimeSettings.open() }
                        .buttonStyle(.plainpost(.secondary, size: .small))
                }
            } else {
                PlainpostNotice(
                    .warning, title: line, message: DeviceDateTimeSettings.instructions, systemImage: Self.glyph,
                    style: .card, dismiss: dismiss, dismissIdentifier: Self.dismissIdentifier)
            }
        }
        .accessibilityIdentifier("mailbox.sync-node.clock-notice")
    }
}

/// A dismissable notice for a send that did not go out as confirmed: a card (as the send
/// status it follows is), a grey glyph, the message, and Dismiss beside it.
struct NodeSendOutcomeNoticeView: View {
    let notice: NodeSendOutcomeNotice
    let dismiss: () -> Void

    var body: some View {
        PlainpostNotice(
            .neutral, message: notice.message, systemImage: "exclamationmark.circle", style: .card,
            actionsPlacement: .trailing
        ) {
            Button("Dismiss", action: dismiss)
                .buttonStyle(.plainpost(.secondary, size: .small))
        }
        .accessibilityIdentifier("mailbox.sync-node.send-notice")
    }
}
