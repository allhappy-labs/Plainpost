import Foundation
import PlainpostAgent
import PlainpostCore
import PlainpostCoreTestSupport
import PlainpostDB
import PlainpostProtocolTypes
@testable import PlainpostUI

/// An in-memory mail backend for agent tool tests. Shared by every Ask Mail tool test.
@MainActor
final class FakeMailAgentBackend: MailAgentBackend {
    var messages: [MessageID: MessageSummary] = [:]
    var searchHits: [MessageID] = []
    var lastSearch: MailSearchRequest?
    var opened: [MessageID] = []
    /// Search hits that are in the index but no longer loadable as messages.
    var searchOnlyIDs: [MessageID: MessageSummary] = [:]

    /// Every search request, in order.
    var searches: [MailSearchRequest] = []

    /// Pages like the real search: `limit` hits at a time, the cursor holding where the next page starts.
    func search(_ request: MailSearchRequest) async throws -> MailSearchResponse {
        lastSearch = request
        searches.append(request)
        let all = searchHits.compactMap { messages[$0] ?? searchOnlyIDs[$0] }
        let start = request.cursor.flatMap { Int($0.rawValue) } ?? 0
        let end = min(all.count, start + request.limit)
        return try MailSearchResponse.testMessages(Array(all[min(start, end)..<end]), query: request.query,
                                                   nextCursor: end < all.count ? MailSearchCursor(rawValue: String(end)) : nil)
    }
    func message(_ id: MessageID) async throws -> MessageSummary? { messages[id] }
    func thread(conversationKey: String, accountID: AccountID?) async throws -> [MessageSummary] {
        messages.values.filter { MailThreading.listGroupKey(for: $0) == conversationKey }.sorted { ($0.sentAt ?? .distantPast) < ($1.sentAt ?? .distantPast) }
    }
    /// The account of each message; a message not listed here belongs to "acct".
    var accountOfMessage: [MessageID: AccountID?] = [:]
    var accountList: [Account] = []
    func accountID(for messageID: MessageID) -> AccountID? { accountOfMessage[messageID] ?? AccountID("acct") }
    func accounts() -> [Account] { accountList }
    var voice = MailAgentWriterVoice.none
    func writerVoice() -> MailAgentWriterVoice { voice }
    /// The account's folders, as list_mailboxes reads them.
    var mailboxList: [Mailbox] = []
    func mailboxes(accountID: AccountID?) throws -> [Mailbox] { mailboxList }
    func labels(accountID: AccountID?) throws -> [MailLabelDefinition] { [] }
    func summarize(_ messageID: MessageID) async throws -> String { "Summary of \(messageID.rawValue)" }
    func open(_ messageID: MessageID) async { opened.append(messageID) }
    /// Messages the chat's reader marked read on opening.
    var markedOpened: [MessageID] = []
    /// Held open by a test to make a call slow: it returns when the test lets it.
    var presentationGate: (() async -> Void)?
    var markOpenedGate: (() async -> Void)?
    var performGate: (() async -> Void)?
    func presentationTarget(for id: MessageID) async -> PresentedSource? {
        await presentationGate?()
        guard let message = messages[id], !message.isDeleted else { return nil }
        return PresentedSource(messageID: id.rawValue, mailboxPath: message.mailboxPath)
    }
    func sourceThread(for id: MessageID) async -> ThreadDetailModel? {
        guard let message = messages[id] else { return nil }
        return ThreadDetailModel(
            subject: message.subject, participants: [], summaryStatus: "", actionItems: [], availableActions: [],
            messages: [ThreadMessageModel(id: id.rawValue, sender: message.from.rawValue,
                                          senderDisplayName: message.fromDisplayName, body: .plainText(message.body))]
        )
    }
    func markOpened(_ id: MessageID) async {
        await markOpenedGate?()
        markedOpened.append(id)
        if let message = messages[id] { messages[id] = message.with(isSeen: true) }
    }

    var performed: [(InboxMailAction, String, String?)] = []
    var failing: Set<String> = []
    var mutationsAllowed = true
    var labelChanges: [(String, String, Bool)] = []
    /// How many times a batch of mailbox actions settled.
    var settledBatches = 0
    /// After an action, where the fake says the message now lives.
    var pathAfter: [InboxMailAction: String] = [.archive: "[Gmail]/All Mail", .delete: "[Gmail]/Trash"]

    /// When true, `perform` reports where a message went but the store (`messages`) still
    /// shows the old folder, as a Sync Node does until its mirror syncs.
    var storeLags = false
    /// When true, a delete erases instead of moving to Trash.
    var erases = false
    /// The labels each message has.
    var labelsOn: [MessageID: Set<String>] = [:]

    func allowsMutations() -> Bool { mutationsAllowed }
    /// When true, the first change cancels the task running the tool, as Stop does mid-batch.
    var stopsAfterFirstChange = false
    private func stopIfAsked() {
        guard stopsAfterFirstChange else { return }
        stopsAfterFirstChange = false
        withUnsafeCurrentTask { $0?.cancel() }
    }
    func perform(_ action: InboxMailAction, messageID: MessageID, shownIn: String?) async throws -> InboxMailActionResult {
        await performGate?()
        if failing.contains(messageID.rawValue) { throw PlainpostError.validationFailed("Server offline") }
        performed.append((action, messageID.rawValue, shownIn))
        let erased = erases && action == .delete
        var destination: String?
        if case let .move(path) = action { destination = path } else { destination = pathAfter[action] }
        if erased { destination = nil }
        if !storeLags, var message = messages[messageID] {
            switch action {
            case .markRead: message = message.with(isSeen: true)
            case .markUnread: message = message.with(isSeen: false)
            case .flag: message = message.flagged(true)
            case .unflag: message = message.flagged(false)
            default: if let destination { message = message.with(mailboxPath: destination) }
            }
            messages[messageID] = message
        }
        stopIfAsked()
        return InboxMailActionResult(messageID: messageID, action: action, mailboxPath: destination, deleted: erased)
    }
    func actionsSettled() { settledBatches += 1 }

    /// Ask Mail's contract port: scripted, applying each change through `perform` and `applyLabel` here.
    lazy var contract = FakeAgentMailActions(backend: self)
    /// False: no core route, as a preview has.
    var hasContract = true
    /// A real port (over a real core) in place of the scripted one.
    var contractPort: (any AgentMailActions)?
    func agentMailActions() -> (any AgentMailActions)? { hasContract ? (contractPort ?? contract) : nil }
    func actionCatalog() -> [MailActionsV1.ActionCatalogEntry] { MailActionsV1.catalog }

    func applyLabel(_ labelID: String, to messageID: MessageID, selected: Bool) async throws {
        if failing.contains(messageID.rawValue) { throw PlainpostError.validationFailed("Server offline") }
        labelChanges.append((labelID, messageID.rawValue, selected))
        if selected { labelsOn[messageID, default: []].insert(labelID) } else { labelsOn[messageID]?.remove(labelID) }
        stopIfAsked()
    }

    var drafts: [String: MailAgentDraft] = [:]
    var sent: [String] = []
    var openedDrafts: [String] = []
    func createReplyDraft(to messageID: MessageID, body: String) async throws -> MailAgentDraft {
        let draft = MailAgentDraft(id: "drf_\(drafts.count + 1)", to: ["a@example.com"], subject: "Re: S \(messageID.rawValue)", body: body)
        drafts[draft.id] = draft; return draft
    }
    func createDraft(to: String, subject: String, body: String) async throws -> MailAgentDraft {
        let draft = MailAgentDraft(id: "drf_\(drafts.count + 1)", to: [to], subject: subject, body: body)
        drafts[draft.id] = draft; return draft
    }
    func updateDraft(_ draftID: String, body: String) async throws -> MailAgentDraft {
        guard var draft = drafts[draftID] else { throw AgentToolError.failed("No draft") }
        draft.body = body; drafts[draftID] = draft; return draft
    }
    func sendDraft(_ draftID: String) async throws { sent.append(draftID) }
    func draft(_ id: String) -> MailAgentDraft? { drafts[id] }
    func openDraft(_ draftID: String) async { openedDrafts.append(draftID) }

    var events: [AskMailCalendarItem] = []
    var reminders: [AskMailReminderItem] = []
    func addEvent(_ item: AskMailCalendarItem) async throws { events.append(item) }
    var route = AskMailEventRoute.appleCalendar
    var expectedRoutes: [AskMailEventRoute] = []
    func eventRoute() async -> AskMailEventRoute { route }
    func addEvent(_ item: AskMailCalendarItem, expecting expected: AskMailEventRoute) async throws {
        expectedRoutes.append(expected)
        if expected != route { throw AskMailCalendarError.routeChanged }
        events.append(item)
    }
    func addReminder(_ item: AskMailReminderItem) async throws { reminders.append(item) }
}

extension MessageSummary {
    /// The same summary with `isSeen` changed; every other field copied.
    func with(isSeen: Bool) -> MessageSummary { rebuilt(isSeen: isSeen, mailboxPath: mailboxPath) }
    /// The same summary in another folder; every other field copied.
    func with(mailboxPath: String) -> MessageSummary { rebuilt(isSeen: isSeen, mailboxPath: mailboxPath) }

    private func rebuilt(isSeen: Bool, mailboxPath: String) -> MessageSummary {
        MessageSummary(
            id: id, threadID: threadID, from: from, fromDisplayName: fromDisplayName, subject: subject,
            preview: preview, smartCategory: smartCategory, labels: labels, isSeen: isSeen,
            mailboxPath: mailboxPath, isDeleted: isDeleted, body: body, bodyHTML: bodyHTML, sentAt: sentAt,
            rfcMessageID: rfcMessageID, inReplyTo: inReplyTo, references: references, replyTo: replyTo,
            to: to, cc: cc, attachments: attachments
        ).flagged(isFlagged)
    }
}

extension MailSearchResponse {
    /// A real message-mode response whose hits come from `messages`, all in account "acct".
    static func testMessages(_ messages: [MessageSummary], query: String,
                             nextCursor: MailSearchCursor? = nil) throws -> MailSearchResponse {
        let accountID = AccountID("acct")
        let hits: [MailSearchHit] = try messages.map { message in
            .message(MailMessageSearchHit(
                stableID: MailSearchStableIdentity.message(accountID: accountID, messageID: message.id),
                messageID: message.id,
                threadID: message.threadID ?? ThreadID(message.id.rawValue),
                accountID: accountID,
                sender: message.from,
                senderDisplayName: message.fromDisplayName,
                recipients: message.to + message.cc,
                subject: message.subject,
                sentAt: message.sentAt,
                snippet: try MailSearchSnippet(text: message.preview, highlights: []),
                isUnread: !message.isSeen,
                isFlagged: message.isFlagged,
                isDelegated: false,
                mailboxIDs: [MailboxID(message.mailboxPath)],
                hasAttachments: !message.attachments.isEmpty,
                hasDocuments: false
            ))
        }
        return MailSearchResponse(
            parsedQuery: try TestCoreGrammar.searchQueryParser().parse(query),
            mode: .messages,
            scope: .init(),
            hits: hits,
            nextCursor: nextCursor,
            indexRevision: "test"
        )
    }
}

/// Ask Mail's action contract for the fake backend: every request is kept, each change is applied to the fake's mail
/// through its `perform` and `applyLabel` (so `performed` and `labelChanges` read as before), and a card is asked for
/// when `asks` names a reason (by default a trash, or more than 25 messages). The core's own policy is tested against a
/// real core (`AskMailContractTests`).
@MainActor
final class FakeAgentMailActions: AgentMailActions {
    private weak var backend: FakeMailAgentBackend?
    private(set) var performed: [AgentActionRequest] = []
    private(set) var approvals: [(token: String, selection: [String]?)] = []
    /// The policy reason a request is asked for, or nil to run it.
    var asks: (AgentActionRequest) -> String? = { request in
        if case .mailTrash = request.action { return "trash" }
        return FakeAgentMailActions.messageIDs(of: request.action).count > 25 ? "bulk_change" : nil
    }
    private var cards = 0

    init(backend: FakeMailAgentBackend) { self.backend = backend }

    func perform(_ request: AgentActionRequest) async throws -> AgentActionOutcome {
        performed.append(request)
        let ids = Self.messageIDs(of: request.action)
        if let reason = asks(request) {
            cards += 1
            let isTrash = if case .mailTrash = request.action { true } else { reason == "trash" }
            return AgentActionOutcome(result: CoreAPIV1.ActionResult(
                actionID: Self.id(of: request.action), status: .needsConfirmation, verdict: .confirm, reason: reason,
                card: .init(targetCount: ids.count, trash: isTrash), confirmationToken: "tok-\(cards)", targets: [], untrusted: false))
        }
        return await apply(request, ids: ids)
    }

    func approve(_ request: AgentActionRequest, token: String, selection: [String]?) async throws -> AgentActionOutcome {
        approvals.append((token, selection))
        return await apply(request, ids: selection ?? Self.messageIDs(of: request.action))
    }

    private func apply(_ request: AgentActionRequest, ids: [String]) async -> AgentActionOutcome {
        var targets: [CoreAPIV1.ActionTargetResult] = []
        for id in ids {
            do {
                var path: String?
                switch request.action {
                case let .mailLabelAdd(label): try await backend?.applyLabel(label.labelID, to: MessageID(id), selected: true)
                case let .mailLabelRemove(label): try await backend?.applyLabel(label.labelID, to: MessageID(id), selected: false)
                default:
                    path = try await backend?.perform(Self.inboxAction(request.action), messageID: MessageID(id), shownIn: nil).mailboxPath
                }
                targets.append(.init(id: id, outcome: .done, accountID: "acct", mailboxPath: path))
            } catch {
                targets.append(.init(id: id, outcome: .failed, accountID: "acct", failure: MailAgentFakeFailure.reason(error)))
            }
        }
        let changed = targets.contains { $0.outcome == .done }
        let status: CoreAPIV1.ActionResultStatus = !changed ? .failed : targets.allSatisfy { $0.outcome == .done } ? .done : .partial
        let result = CoreAPIV1.ActionResult(
            actionID: Self.id(of: request.action), status: status, verdict: .allow, targets: targets,
            undo: changed ? .init(kind: .inverse, actions: [], expiresAt: Date().addingTimeInterval(600).timeIntervalSince1970,
                                  undoEntryID: "entry-\(performed.count)") : nil,
            untrusted: false)
        return AgentActionOutcome(result: result, undoEntryID: changed ? "entry-\(performed.count)" : nil)
    }

    static func messageIDs(of action: MailActionsV1.Action) -> [String] {
        switch action {
        case let .mailMarkRead(a): a.messageIDs
        case let .mailMarkUnread(a): a.messageIDs
        case let .mailFlag(a): a.messageIDs
        case let .mailUnflag(a): a.messageIDs
        case let .mailArchive(a): a.messageIDs
        case let .mailUnarchive(a): a.messageIDs
        case let .mailMove(a): a.messageIDs
        case let .mailTrash(a): a.messageIDs
        case let .mailSpam(a): a.messageIDs
        case let .mailNotSpam(a): a.messageIDs
        case let .mailLabelAdd(a): a.messageIDs
        case let .mailLabelRemove(a): a.messageIDs
        }
    }

    static func id(of action: MailActionsV1.Action) -> String {
        (try? JSONSerialization.jsonObject(with: JSONEncoder().encode(action)) as? [String: Any])?["kind"] as? String ?? ""
    }

    /// The mailbox action a contract action is on the fake.
    static func inboxAction(_ action: MailActionsV1.Action) -> InboxMailAction {
        switch action {
        case .mailMarkRead: .markRead
        case .mailMarkUnread: .markUnread
        case .mailFlag: .flag
        case .mailUnflag: .unflag
        case .mailArchive: .archive
        case .mailUnarchive, .mailNotSpam: .move(to: "INBOX")
        case let .mailMove(move): .move(to: move.destination)
        case .mailTrash: .delete
        case .mailSpam: .move(to: "Junk")
        case .mailLabelAdd, .mailLabelRemove: .markRead
        }
    }
}

enum MailAgentFakeFailure {
    static func reason(_ error: Error) -> String {
        switch error {
        case PlainpostError.validationFailed(let message): message
        default: error.localizedDescription
        }
    }
}
