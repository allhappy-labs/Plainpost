import Combine
import Foundation
import PlainpostCore
import PlainpostDB

/// How old mail must be for Get Me To Zero to mark it Done.
enum GetMeToZeroAge: CaseIterable, Identifiable, Hashable {
    case oneWeek, twoWeeks, oneMonth, threeMonths

    /// The sheet's sentence around the age: "Mark all email older than [1 week ▾] as Done".
    static let sentenceLead = "Mark all email older than"
    static let sentenceTrail = "as Done"

    var id: Self { self }

    /// The age's menu item.
    var title: String {
        switch self {
        case .oneWeek: "1 week (most popular)"
        case .twoWeeks: "2 weeks"
        case .oneMonth: "1 month"
        case .threeMonths: "3 months"
        }
    }

    /// The age on the menu's button, in the sentence: "1 week".
    var buttonTitle: String {
        self == .oneWeek ? "1 week" : title
    }
}

/// The sheet's choices: "Mark all email older than [age] as Done", "Keep unread", "Keep starred".
struct GetMeToZeroOptions: Equatable {
    var age: GetMeToZeroAge = .oneWeek
    var keepUnread = true
    var keepStarred = true

    /// Mail sent before this is old enough: 7 or 14 days ago, or 1 or 3 calendar months ago.
    func cutoff(now: Date, calendar: Calendar) -> Date {
        switch age {
        case .oneWeek: now.addingTimeInterval(-7 * 86_400)
        case .twoWeeks: now.addingTimeInterval(-14 * 86_400)
        case .oneMonth: calendar.date(byAdding: .month, value: -1, to: now) ?? now
        case .threeMonths: calendar.date(byAdding: .month, value: -3, to: now) ?? now
        }
    }
}

/// Get Me To Zero (spec §5.8): marks the whole Inbox's old mail Done in the current account
/// scope, every split. The sheet counts the conversations its options select, live; the
/// conversations are selected once more at confirmation, so mail that arrives later is never
/// included, and they go as one Done batch with a 30 s grace and one Undo
/// (`markDone(_:with:)`), through the same Done action E uses.
@MainActor
final class GetMeToZeroModel: ObservableObject, Identifiable {
    /// The selection for a cutoff, "Keep unread" and "Keep starred".
    typealias Select = @MainActor (_ cutoff: Date, _ keepUnread: Bool, _ keepStarred: Bool) async throws -> InboxOlderThanSelection

    /// How long Undo lasts for the batch.
    static let grace: Duration = .seconds(30)

    let id = UUID()
    @Published var options = GetMeToZeroOptions() {
        didSet { if options != oldValue { scheduleRefresh() } }
    }
    /// How many conversations the options select; nil while counting.
    @Published private(set) var conversationCount: Int?
    @Published private(set) var isConfirming = false
    /// The last count couldn't read the mail: never taken for "nothing to mark".
    @Published private(set) var readFailed = false

    private let select: Select
    /// The selection and the settings it was made with (a Sync Node selects by itself).
    private let markDone: @MainActor (InboxOlderThanSelection, NodeBulkMailPayload.Sweep) -> Void
    private let now: () -> Date
    private let calendar: Calendar
    private let locale: Locale
    private var refreshTask: Task<Void, Never>?
    private var generation = 0

    init(
        select: @escaping Select,
        markDone: @escaping @MainActor (InboxOlderThanSelection, NodeBulkMailPayload.Sweep) -> Void,
        now: @escaping () -> Date = Date.init,
        calendar: Calendar = .current,
        locale: Locale = .current
    ) {
        self.select = select
        self.markDone = markDone
        self.now = now
        self.calendar = calendar
        self.locale = locale
    }

    /// "1,240 conversations will be marked Done.", "Nothing to mark Done.", or "Counting…".
    var summary: String {
        if readFailed { return "Couldn't count your mail." }
        guard let conversationCount else { return "Counting…" }
        return Self.summary(count: conversationCount, locale: locale)
    }

    static func summary(count: Int, locale: Locale) -> String {
        switch count {
        case 0: "Nothing to mark Done."
        case 1: "1 conversation will be marked Done."
        default: "\(count.formatted(.number.locale(locale))) conversations will be marked Done."
        }
    }

    var canConfirm: Bool { (conversationCount ?? 0) > 0 && !isConfirming }

    /// Counts the conversations the options select now.
    func refresh() async {
        generation += 1
        let current = generation
        let selection = try? await selectNow()
        guard current == generation else { return }
        readFailed = selection == nil
        conversationCount = selection?.conversationCount
    }

    /// Waits for the count the latest option change started.
    func settled() async {
        await refreshTask?.value
    }

    /// "Get me to zero": selects the conversations again, now, and marks them Done as one
    /// batch. Returns false when there was nothing to mark (or the read failed).
    @discardableResult
    func confirm() async -> Bool {
        guard !isConfirming else { return false }
        isConfirming = true
        defer { isConfirming = false }
        let sweep = NodeBulkMailPayload.Sweep(
            cutoff: options.cutoff(now: now(), calendar: calendar), keepUnread: options.keepUnread, keepStarred: options.keepStarred
        )
        guard let selection = try? await select(sweep.cutoff, sweep.keepUnread, sweep.keepStarred) else {
            readFailed = true
            conversationCount = nil
            return false
        }
        readFailed = false
        guard !selection.messageIDs.isEmpty else {
            conversationCount = 0
            return false
        }
        markDone(selection, sweep)
        return true
    }

    private func scheduleRefresh() {
        conversationCount = nil
        refreshTask = Task { await refresh() }
    }

    private func selectNow() async throws -> InboxOlderThanSelection {
        try await select(options.cutoff(now: now(), calendar: calendar), options.keepUnread, options.keepStarred)
    }

    /// One Done batch over the selection's messages, shown in the Inbox, with Get Me To Zero's
    /// 30 s grace; its toast and status count conversations ("1,240 Done").
    static func markDone(_ selection: InboxOlderThanSelection, sweep: NodeBulkMailPayload.Sweep? = nil, with actions: MessageActionController) {
        let ids = selection.messageIDs.map(\.rawValue)
        var keys = Dictionary(uniqueKeysWithValues: selection.conversationKeys.map { ($0.key.rawValue, $0.value) })
        // A selection without keys counts each message as its own conversation.
        for id in ids where keys[id] == nil { keys[id] = id }
        Task {
            _ = await actions.performBatch(
                .archive, messageIDs: ids, shownIn: "INBOX", delay: grace, conversationKeys: keys, sweep: sweep
            )
        }
    }
}
