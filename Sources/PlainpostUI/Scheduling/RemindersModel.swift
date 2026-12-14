import Combine
import Foundation
import PlainpostCore

/// The one Reminders view, on the Mac and the iPhone: conversations coming back at their time,
/// and what waits for a reply, from `SnoozedMailModel` and `ScheduledMailModel`.
@MainActor
public final class RemindersModel: ObservableObject {
    public enum Section: String, Sendable {
        case comingBack, waitingForReply

        public var title: String {
            switch self {
            case .comingBack: "Coming back"
            case .waitingForReply: "Waiting for reply"
            }
        }
    }

    public enum Item: Identifiable, Equatable {
        case reminder(SnoozedRow)
        case followUp(FollowUpRow)

        public var id: String {
            switch self {
            case .reminder(let row): row.jobID
            case .followUp(let row): row.jobID
            }
        }
    }

    public let snoozed: SnoozedMailModel?
    public let scheduled: ScheduledMailModel?
    private let hasNodeAccount: () -> Bool
    private var forwarding: [AnyCancellable] = []

    public init(snoozed: SnoozedMailModel?, scheduled: ScheduledMailModel?, hasNodeAccount: @escaping () -> Bool) {
        self.snoozed = snoozed
        self.scheduled = scheduled
        self.hasNodeAccount = hasNodeAccount
        if let snoozed {
            forwarding.append(snoozed.objectWillChange.sink { [weak self] _ in self?.objectWillChange.send() })
        }
        if let scheduled {
            forwarding.append(scheduled.objectWillChange.sink { [weak self] _ in self?.objectWillChange.send() })
        }
    }

    public var sections: [(Section, [Item])] {
        Self.sections(reminders: snoozed?.rows ?? [], dueFollowUps: scheduled?.followUps ?? [], pendingFollowUps: scheduled?.pendingFollowUps ?? [])
    }

    public var showsNeedsSync: Bool { !hasNodeAccount() }

    /// The drawer's badge: what is live or needs a look now, not what merely waits.
    public var count: Int { Self.count(reminders: snoozed?.rows ?? [], dueFollowUps: scheduled?.followUps ?? []) }

    /// The row J and K have reached, and ↩ opens.
    @Published public private(set) var focusedItemID: String?
    /// The rows in the order the keys walk them. Replaced by tests.
    lazy var rowsForKeys: () -> [(Section, [Item])] = { [unowned self] in sections }

    /// Nil once its reminder has gone.
    var focusedItem: Item? {
        rowsForKeys().flatMap(\.1).first { $0.id == focusedItemID }
    }

    /// J and K, as in the mail list: they stop at either end, and with no row in focus they start at the first.
    func moveFocus(down: Bool) {
        let items = rowsForKeys().flatMap(\.1)
        guard let index = items.firstIndex(where: { $0.id == focusedItemID }) else {
            focusedItemID = items.first?.id
            return
        }
        focusedItemID = items[max(0, min(items.count - 1, index + (down ? 1 : -1)))].id
    }

    public var errorText: String? { snoozed?.listingError ?? scheduled?.remindersError }

    public func reload() async {
        await snoozed?.reload()
        await scheduled?.reload()
    }

    /// Coming back: Standard and Regardless, by time. Waiting for reply: If no reply by time,
    /// then the compose follow-ups, those with no reply yet first. An empty section isn't listed.
    static func sections(reminders: [SnoozedRow], dueFollowUps: [FollowUpRow], pendingFollowUps: [FollowUpRow]) -> [(Section, [Item])] {
        let byTime = reminders.sorted { ($0.wakeAt, $0.jobID) < ($1.wakeAt, $1.jobID) }
        let comingBack = byTime.filter { $0.mode != .ifNoReply }.map(Item.reminder)
        let waiting = byTime.filter { $0.mode == .ifNoReply }.map(Item.reminder)
            + dueFollowUps.map(Item.followUp)
            + pendingFollowUps.sorted { $0.dueAt < $1.dueAt }.map(Item.followUp)
        // As a mailbox's date groups: a section only with rows; none at all is the empty state.
        return [(Section.comingBack, comingBack), (.waitingForReply, waiting)].filter { !$0.1.isEmpty }
    }

    static func count(reminders: [SnoozedRow], dueFollowUps: [FollowUpRow]) -> Int {
        reminders.count + dueFollowUps.count
    }
}
