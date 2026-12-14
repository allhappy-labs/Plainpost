import Combine
import Foundation
import PlainpostDB
import PlainpostProtocolTypes

/// One held change as both apps' Agent Approvals show it (agent-actions #71): who asked, what it does, why it waits
/// and until when. Its facts are worked out once here from the core's record; the views only lay them out.
public struct HeldChangeRow: Identifiable, Equatable, Sendable {
    public let id: String
    /// Who asked: the name the person gave the MCP client ("Claude Desktop"), else "Ask Mail" or "Plainpost".
    public let requester: String
    /// What it does, as a sentence: "Move 3 messages to Trash".
    public let headline: String
    /// Why it waits for the person, in plain words; nil when the core gave no reason this build knows.
    public let reason: String?
    public let messageCount: Int
    /// The folder it moves the messages to, its whole path ("Archive / Receipts"), nil when it moves nothing or moves
    /// to Trash.
    public let destination: String?
    public let movesToTrash: Bool
    public let createdAt: Date
    public let expiresAt: Date
    public let state: CoreAPIV1.ActionApprovalState
    /// The messages it changes, in the action's order (none from a core that doesn't name them). Third-party text:
    /// shown verbatim.
    public let targets: [HeldChangeTarget]
    /// Approved, but its run didn't finish (no result kept): approving again runs it again.
    public let isUnfinished: Bool
    /// The undo entry the approved run made, while it can still be undone.
    public let undoEntryID: String?
    public let undoExpiresAt: Date?

    /// How many messages the card lists before "Show all".
    static let foldedTargetCount = 3

    /// Still waiting at `now`: the core reads a waiting change past its expiry as expired, so the app does too.
    public func awaitsAnswer(now: Date = Date()) -> Bool { state == .waiting && expiresAt > now }

    /// The messages the card lists: the first few, or `all`.
    public func shownTargets(all: Bool) -> [HeldChangeTarget] {
        all ? targets : Array(targets.prefix(Self.foldedTargetCount))
    }

    /// "Show all 25" when the card folds some of its messages away; nil when it lists them all.
    public var showAllTitle: String? {
        targets.count > Self.foldedTargetCount ? "Show all \(targets.count)" : nil
    }

    /// How it ended, for a card that shows no answer given here (read from the core as it stands).
    public var closedText: String {
        isUnfinished ? HeldChangeWords.unfinished : HeldChangeWords.expired
    }

    /// "Claude Desktop · 5 min ago".
    public func requestedLine(now: Date = Date()) -> String {
        let when = ApprovalStatusPresentation.requestedText(createdAt, now: now)
        return when.isEmpty ? requester : "\(requester) · \(when)"
    }

    /// "Expires in 3 hr" while it waits; how it ended after.
    public func statusText(now: Date = Date()) -> String {
        if awaitsAnswer(now: now) { return ApprovalStatusPresentation.expiryText(expiresAt, now: now) ?? "Waiting" }
        if isUnfinished { return "Approved, not finished" }
        switch state {
        case .waiting, .expired: return "Expired"
        case .approved: return "Approved"
        case .denied: return "Declined"
        case .refused: return "Not done"
        }
    }
}

extension HeldChangeRow {
    init(_ record: CoreAPIV1.ActionApprovalRecord) {
        let count = record.card.targetCount > 0 ? record.card.targetCount : HeldChangeWords.messageIDs(record.action).count
        let destination = record.card.trash == true
            ? nil : HeldChangeWords.folderPath(record.destinationPath, stored: record.card.destination)
        let undo = record.result?.undo
        self.init(
            id: record.approvalID,
            requester: HeldChangeWords.requester(record),
            headline: HeldChangeWords.present(
                record.actionID, count: count, destination: destination, label: record.labelTitle?.nonEmptyApprovalValue),
            reason: HeldChangeWords.reason(record.reason),
            messageCount: count,
            destination: destination,
            movesToTrash: record.card.trash == true || record.actionID == "mail.trash",
            createdAt: Date(timeIntervalSince1970: record.createdAt),
            expiresAt: Date(timeIntervalSince1970: record.expiresAt),
            state: record.state,
            targets: (record.targets ?? []).map(HeldChangeTarget.init),
            isUnfinished: HeldChangeWords.isUnfinished(record),
            undoEntryID: undo?.undoEntryID,
            undoExpiresAt: undo.map { Date(timeIntervalSince1970: $0.expiresAt) }
        )
    }
}

/// One message a held change targets, as its card lists it: the subject and who sent it (the name, else the address).
/// Both are the sender's words, never markdown or links.
public struct HeldChangeTarget: Identifiable, Equatable, Sendable {
    public let id: String
    public let subject: String
    public let sender: String

    public init(id: String, subject: String, sender: String) {
        self.id = id
        self.subject = subject
        self.sender = sender
    }

    init(_ target: CoreAPIV1.ActionApprovalTarget) {
        self.init(
            id: target.messageID, subject: ApprovalStatusPresentation.subject(target.subject),
            sender: target.fromName?.nonEmptyApprovalValue ?? target.fromEmail
        )
    }
}

/// The words for a held change, the same on both apps: the action as a sentence, why it was held, why the core
/// refused it at approval, and how an answer ended.
enum HeldChangeWords {
    static func messages(_ count: Int) -> String { count == 1 ? "1 message" : "\(count) messages" }

    /// "Claude Desktop" (the grant's label), "Ask Mail" for the chat, else "Plainpost" (the app's own runner).
    static func requester(_ record: CoreAPIV1.ActionApprovalRecord) -> String {
        if let label = record.grantLabel?.nonEmptyApprovalValue { return label }
        if record.actor.surface == .agentChat { return "Ask Mail" }
        if record.actor.surface == .mcp { return "An agent" }
        return "Plainpost"
    }

    /// A move's whole destination: the core's path parts (split on the account's own delimiter) joined, "Archive /
    /// 2024 / v1.2 notes"; without them the destination as stored, unsplit (a "." or "/" may be part of a name).
    static func folderPath(_ components: [String]?, stored: String?) -> String? {
        if let components, !components.isEmpty {
            return components.enumerated().map { index, part in
                index == 0 && part.uppercased() == "INBOX" ? "Inbox" : part
            }.joined(separator: " / ")
        }
        guard let stored = stored?.nonEmptyApprovalValue else { return nil }
        return stored.uppercased() == "INBOX" ? "Inbox" : stored
    }

    /// Approved, but the run didn't finish: the core keeps no result until a retry of the answer runs it.
    static func isUnfinished(_ record: CoreAPIV1.ActionApprovalRecord) -> Bool {
        record.state == .approved && record.result == nil
    }

    /// What the change does, before it runs: "Mark 12 messages done". `label` is a label action's label title.
    static func present(_ actionID: String, count: Int, destination: String?, label: String? = nil) -> String {
        let n = messages(count)
        switch actionID {
        case "mail.mark_read": return "Mark \(n) read"
        case "mail.mark_unread": return "Mark \(n) unread"
        case "mail.flag": return "Star \(n)"
        case "mail.unflag": return "Unstar \(n)"
        case "mail.archive": return "Mark \(n) done"
        case "mail.unarchive": return "Mark \(n) not done"
        case "mail.move": return destination.map { "Move \(n) to “\($0)”" } ?? "Move \(n) to another folder"
        case "mail.trash": return "Move \(n) to Trash"
        case "mail.spam": return "Mark \(n) as spam"
        case "mail.not_spam": return "Mark \(n) as not spam"
        case "mail.label_add": return label.map { "Label \(n) “\($0)”" } ?? "Label \(n)"
        case "mail.label_remove": return label.map { "Remove “\($0)” from \(n)" } ?? "Remove a label from \(n)"
        default: return "Change \(n)"
        }
    }

    /// What the change did: "marked 12 messages done".
    static func past(_ actionID: String, count: Int, destination: String?, label: String? = nil) -> String {
        let n = messages(count)
        switch actionID {
        case "mail.mark_read": return "marked \(n) read"
        case "mail.mark_unread": return "marked \(n) unread"
        case "mail.flag": return "starred \(n)"
        case "mail.unflag": return "unstarred \(n)"
        case "mail.archive": return "marked \(n) done"
        case "mail.unarchive": return "marked \(n) not done"
        case "mail.move": return destination.map { "moved \(n) to “\($0)”" } ?? "moved \(n)"
        case "mail.trash": return "moved \(n) to Trash"
        case "mail.spam": return "marked \(n) as spam"
        case "mail.not_spam": return "marked \(n) as not spam"
        case "mail.label_add": return label.map { "labelled \(n) “\($0)”" } ?? "labelled \(n)"
        case "mail.label_remove": return label.map { "removed “\($0)” from \(n)" } ?? "removed a label from \(n)"
        default: return "changed \(n)"
        }
    }

    /// Why the core held it (actionpolicy's reason codes).
    static func reason(_ code: String?) -> String? {
        switch code {
        case "bulk_change": "It changes many messages at once."
        case "tainted_change", "tainted_bulk", "tainted_unscoped": "The agent read mail from outside before asking."
        case "trash": "It moves mail to Trash."
        case "unattended": "The agent asked while running on its own."
        case "send": "It sends mail."
        case "erase": "It deletes mail permanently."
        case "new_recipients": "It writes to people you haven't written to."
        case "confirm_always": "You asked to check every change it makes."
        default: nil
        }
    }

    /// Why the core refused it at approval, so nothing ran.
    static func refusal(_ code: String?) -> String {
        switch code {
        case "grant_revoked": "Not done. This agent's access was turned off after it asked."
        case "grant_expired": "Not done. This agent's access has ended."
        case "grant_not_yet_valid": "Not done. This agent's access hasn't started yet."
        case "grant_mailbox", "capability_not_granted", "not_permitted", "grant_required":
            "Not done. This agent isn't allowed to make this change any more."
        case "no_targets": "Not done. Those messages aren't here any more."
        case "source_changed": "Not done. The messages changed after the agent asked. Ask it again."
        default: "Not done. Plainpost couldn't make this change."
        }
    }

    static let expired = "This request expired. Nothing was changed."
    static let declined = "Declined. Nothing was changed."
    /// Approved, but the run stopped before it finished; the core runs it again on the same answer.
    static let unfinished = "Approved, but the change didn't finish. Approve it again to finish it."
    /// The core couldn't read the client's grant to decide the approval again (`store_unavailable`): nothing ran.
    static let grantUnreadable = "Couldn't check the client's approval. Try again."
    static let undone = "Undone."
    static let undoFailed = "Couldn't undo this change."

    /// How an answer ended, from the record the core answered with.
    static func outcome(_ record: CoreAPIV1.ActionApprovalRecord) -> ApprovalOutcome {
        switch record.state {
        case .approved:
            let row = HeldChangeRow(record)
            guard let result = record.result else {
                return ApprovalOutcome(message: unfinished, isFailure: true)
            }
            let failed = result.targets.filter { $0.outcome == .failed || $0.outcome == .notFound }.count
            let changed = result.targets.count - failed
            if result.targets.isEmpty || result.status == .failed || changed == 0 {
                return ApprovalOutcome(message: "Approved, but the messages couldn't be changed.", isFailure: true)
            }
            let words = past(record.actionID, count: changed, destination: row.destination,
                             label: record.labelTitle?.nonEmptyApprovalValue)
            let done = "Done: \(words)."
            return failed == 0
                ? ApprovalOutcome(message: done, isFailure: false)
                : ApprovalOutcome(message: "\(done) \(messages(failed)) couldn't be changed.", isFailure: true)
        case .refused: return ApprovalOutcome(message: refusal(record.refusal), isFailure: true)
        case .expired: return ApprovalOutcome(message: expired, isFailure: true)
        case .denied: return ApprovalOutcome(message: declined, isFailure: false)
        case .waiting: return ApprovalOutcome(message: "Still waiting.", isFailure: true)
        }
    }

    static func messageIDs(_ action: MailActionsV1.Action) -> [String] {
        switch action {
        case .mailMarkRead(let a): a.messageIDs
        case .mailMarkUnread(let a): a.messageIDs
        case .mailFlag(let a): a.messageIDs
        case .mailUnflag(let a): a.messageIDs
        case .mailArchive(let a): a.messageIDs
        case .mailUnarchive(let a): a.messageIDs
        case .mailMove(let a): a.messageIDs
        case .mailTrash(let a): a.messageIDs
        case .mailSpam(let a): a.messageIDs
        case .mailNotSpam(let a): a.messageIDs
        case .mailLabelAdd(let a): a.messageIDs
        case .mailLabelRemove(let a): a.messageIDs
        }
    }
}

/// The approval queue for held changes (agent-actions #71) on both apps: the changes the core holds for the person,
/// and their answer. No state machine here: the core holds, decides again at approval and runs; this lists what it
/// holds and forwards a person's answer (`human` on `ui`), then says how the core answered.
///
/// Without a store-first transport (`approvals` nil) it lists nothing and both apps hide it.
@MainActor
public final class HeldChangesModel: ObservableObject {
    /// Waiting changes and approved ones whose run didn't finish (to approve again), with those answered here since the
    /// list was opened (with how they ended), newest first.
    @Published public private(set) var rows: [HeldChangeRow] = []
    /// The change being answered: one at a time.
    @Published public private(set) var actingID: String?
    @Published public private(set) var outcomes: [String: ApprovalOutcome] = [:]
    /// Why the last refresh failed, until one succeeds.
    @Published public private(set) var refreshFailure: String?
    /// The last answer's message, announced to VoiceOver.
    @Published public private(set) var statusMessage: String? {
        didSet { ApprovalAnnouncement.post(statusMessage) }
    }

    private let approvals: CoreActionApprovals?
    private let now: () -> Date
    /// The records as last read that want an answer: those waiting, and those approved whose run didn't finish.
    private var waiting: [CoreAPIV1.ActionApprovalRecord] = []
    /// The undo entries of approved runs undone here.
    private var undoneEntries: Set<String> = []

    /// Undoes a core undo entry on the session's undo stack, as the person (`UndoLedger.undoAndWait`): whether it was
    /// taken back. Nil offers no Undo.
    public var undoEntry: (@MainActor (String) async -> Bool)?
    /// Records answered here, as the core answered: they stay listed with their outcome until the list is left.
    private var answered: [CoreAPIV1.ActionApprovalRecord] = []

    public init(approvals: CoreActionApprovals?, now: @escaping () -> Date = Date.init) {
        self.approvals = approvals
        self.now = now
    }

    /// The queue is there to read (a store-first transport).
    public var isAvailable: Bool { approvals != nil }
    /// Something to show.
    public var isShown: Bool { !rows.isEmpty }
    public var isWorking: Bool { actingID != nil }

    /// Changes waiting for an answer and not past their expiry at now: added to the send queue's count on the badges.
    public var pendingCount: Int { Self.pendingCount(rows, now: now()) }

    static func pendingCount(_ rows: [HeldChangeRow], now: Date) -> Int {
        rows.filter { $0.awaitsAnswer(now: now) }.count
    }

    public func outcome(for id: String) -> ApprovalOutcome? { outcomes[id] }

    /// Reads the waiting changes and the approved ones that didn't finish. Publishes only what changed, so a refresh on
    /// every journal write redraws nothing.
    public func refresh() async {
        guard let approvals, !Task.isCancelled else { return }
        do {
            // An approved change whose run didn't finish keeps no result: it is listed to approve again.
            let records = try approvals.approvals(states: [.waiting, .approved])
            guard !Task.isCancelled else { return }
            waiting = records.filter { $0.state == .waiting || HeldChangeWords.isUnfinished($0) }
            if refreshFailure != nil { refreshFailure = nil }
        } catch {
            guard !Task.isCancelled else { return }
            if refreshFailure != Self.refreshFailureMessage { refreshFailure = Self.refreshFailureMessage }
        }
        publishRows()
    }

    static let refreshFailureMessage = "Couldn't refresh held changes. The list may be out of date."
    static let busyMessage = "Another request is being handled."

    /// The list was left: changes answered here stop showing.
    public func forgetRecentActions() {
        guard !answered.isEmpty else { return }
        answered = []
        undoneEntries = []
        publishRows()
    }

    public func approve(_ id: String, by surface: CoreAPIV1.ActionActorSurface = .ui) async {
        await answer(id, approve: true, by: surface)
    }

    public func deny(_ id: String, by surface: CoreAPIV1.ActionActorSurface = .ui) async {
        await answer(id, approve: false, by: surface)
    }

    /// An approved change that didn't finish, approved again: the same answer, which the core runs again (decided again
    /// first, under the same key, so nothing is done twice).
    public func approveAgain(_ id: String, by surface: CoreAPIV1.ActionActorSurface = .ui) async {
        await answer(id, approve: true, by: surface)
    }

    /// The approved run answered here made an undo entry still open, and there's an undo stack to take it back on.
    public func canUndo(_ id: String) -> Bool {
        guard undoEntry != nil, let row = rows.first(where: { $0.id == id }), row.state == .approved,
              let entryID = row.undoEntryID, !undoneEntries.contains(entryID),
              answered.contains(where: { $0.approvalID == id }) else { return false }
        return row.undoExpiresAt.map { $0 > now() } ?? true
    }

    /// Takes the approved run back by its undo entry, as the person, on the session's undo stack.
    public func undo(_ id: String) async {
        guard canUndo(id), let undoEntry, let entryID = rows.first(where: { $0.id == id })?.undoEntryID else { return }
        guard actingID == nil else {
            statusMessage = Self.busyMessage
            return
        }
        actingID = id
        defer { actingID = nil }
        if await undoEntry(entryID) {
            undoneEntries.insert(entryID)
            setOutcome(id, ApprovalOutcome(message: HeldChangeWords.undone, isFailure: false))
        } else {
            setOutcome(id, ApprovalOutcome(message: HeldChangeWords.undoFailed, isFailure: true))
        }
    }

    private func answer(_ id: String, approve: Bool, by surface: CoreAPIV1.ActionActorSurface) async {
        guard let approvals else { return }
        guard actingID == nil else {
            statusMessage = Self.busyMessage
            return
        }
        actingID = id
        defer { actingID = nil }
        setOutcome(id, ApprovalOutcome(message: approve ? "Approving…" : "Declining…", isFailure: false))
        do {
            let record = try await approvals.answer(id, approve: approve, by: surface)
            answered.removeAll { $0.approvalID == record.approvalID }
            answered.insert(record, at: 0)
            setOutcome(id, HeldChangeWords.outcome(record))
        } catch let refusal as MailCoreRefusal where approve && refusal.code == .storeUnavailable {
            // The core couldn't read the client's grant to decide it again: nothing ran, the card stays.
            setOutcome(id, ApprovalOutcome(message: HeldChangeWords.grantUnreadable, isFailure: true))
        } catch {
            setOutcome(id, ApprovalOutcome(message: approve ? "Couldn't approve. Try again." : "Couldn't decline. Try again.",
                                           isFailure: true))
        }
        await refresh()
    }

    private func setOutcome(_ id: String, _ outcome: ApprovalOutcome) {
        outcomes[id] = outcome
        statusMessage = outcome.message
    }

    private func publishRows() {
        let answeredIDs = Set(answered.map(\.approvalID))
        let listed = waiting.filter { !answeredIDs.contains($0.approvalID) } + answered
        let next = listed.sorted { $0.createdAt > $1.createdAt }.map(HeldChangeRow.init)
        if next != rows { rows = next }
    }
}
