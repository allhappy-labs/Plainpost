import Foundation
import PlainpostCore
import PlainpostProtocolTypes
@testable import PlainpostUI

/// A core's store-first journal and undo stack for the shared tests (client-runtime A5): it records each change an
/// action made under its intent, answers Undo (cancel while the windows are open, inverse after), CancelMailIntent and
/// the stack and journal reads, as core-api-v1 says.
@MainActor
final class FakeMailIntentCore: MailIntentTransport {
    enum State: Equatable { case pending, left, cancelled, inverted }

    struct Change {
        let operationID: String
        let messageID: String
        let action: InboxMailAction
        let intent: MailIntentRequest
        let entryID: String?
        var state: State
    }

    private(set) var changes: [Change] = []
    /// Each target of a person's `PerformAction` (agent-actions slice 9), in order: what the core did to it. The
    /// tests' A5-shaped backends answer it (`MessageActionController.init(performIntent:)`); nil records each as done.
    var perTarget: (@MainActor (InboxMailAction, String, String?, MailIntentRequest?) async -> InboxMailActionOutcome)?
    /// The `PerformAction`s the person's actions sent, in order.
    private(set) var performs: [CoreAPIV1.PerformAction] = []
    /// The undo entry the `PerformAction` being answered joins its changes to (one per action).
    private var performEntryID: String?
    private(set) var entries: [CoreAPIV1.UndoEntry] = []
    /// Whether the changes' windows are still open: Undo then cancels; after, it inverts and cancel is refused.
    var windowsOpen = true
    /// The journal's state for a change, as `MailIntents` answers (default pending while open, confirmed after).
    var intentStates: [String: CoreAPIV1.MailIntentState] = [:]
    /// Refuses every `PerformAction` with this (a stale `expectedSources` generation, #75).
    var performRefusal: MailCoreRefusal?
    /// Each account's source generation now: a `PerformAction` naming another for one of them is refused whole,
    /// `store_refused` (`generationConflict`), nothing run, as the core does (#75).
    var sourceGenerations: [String: Int64] = [:]
    /// Refuses every Undo with this.
    var undoRefusal: MailCoreRefusal?
    private(set) var undoRequests: [String] = []
    /// Who each Undo named as its actor.
    private(set) var undoActors: [CoreAPIV1.ActionActor] = []
    private(set) var cancelRequests: [String] = []
    private(set) var stackReads = 0
    /// How many times the journal's rows were read (`MailIntents`).
    private(set) var intentReads = 0
    var now = Date(timeIntervalSince1970: 1_800_000_000)

    var cancelled: [String] { changes.filter { $0.state == .cancelled }.map(\.messageID) }
    var inverted: [String] { changes.filter { $0.state == .inverted }.map(\.messageID) }

    /// Journals `intent`'s change and answers as the core does: `result` with the change's receipt.
    func record(_ action: InboxMailAction, _ messageID: String, _ intent: MailIntentRequest?, result: InboxMailActionResult)
        -> InboxMailActionResult {
        guard let intent else { return result }
        let entryID = intent.undoTitle.map { _ in performEntryID ?? "entry-\(entries.count + 1)" }
        changes.append(Change(
            operationID: intent.operationID, messageID: messageID, action: action, intent: intent, entryID: entryID,
            state: .pending
        ))
        if let entryID, let title = intent.undoTitle {
            if let index = entries.firstIndex(where: { $0.id == entryID }) {
                entries[index].operationIDs.append(intent.operationID)
            } else {
                entries.insert(CoreAPIV1.UndoEntry(
                    id: entryID, title: title, state: .open, createdAt: now.timeIntervalSince1970,
                    expiresAt: now.addingTimeInterval(600).timeIntervalSince1970, operationIDs: [intent.operationID]
                ), at: 0)
            }
        }
        return InboxMailActionResult(
            messageID: result.messageID, action: result.action, seen: result.seen, mailboxPath: result.mailboxPath,
            deleted: result.deleted, deleteOutcome: result.deleteOutcome, alreadyArchived: result.alreadyArchived,
            intent: MailIntentReceipt(
                operationID: intent.operationID, undoEntryID: entryID,
                leavesAt: intent.undoWindow > .zero ? now.addingTimeInterval(Self.seconds(intent.undoWindow)) : nil,
                settled: false
            )
        )
    }

    /// An entry made elsewhere (another window, Ask Mail, MCP), on the stack only.
    func addForeignEntry(id: String, title: String, createdAt: Date, operationID: String) {
        entries.insert(CoreAPIV1.UndoEntry(
            id: id, title: title, state: .open, createdAt: createdAt.timeIntervalSince1970,
            expiresAt: createdAt.addingTimeInterval(600).timeIntervalSince1970, operationIDs: [operationID]
        ), at: 0)
    }

    nonisolated func submit(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        if case .performAction(let perform) = request { return try await self.perform(perform) }
        return try await MainActor.run { try self.handle(request) }
    }

    /// A person's action as the core answers it: each target through `perTarget` (journaled by `record`), all of them
    /// on one undo entry when it has a title.
    private func perform(_ perform: CoreAPIV1.PerformAction) async throws -> CoreAPIV1.Result {
        performs.append(perform)
        if let performRefusal { throw performRefusal }
        if (perform.expectedSources ?? []).contains(where: { source in
            sourceGenerations[source.accountID].map { $0 != source.generation } ?? false
        }) {
            throw MailCoreRefusal(code: .storeRefused, message: "The account changed how it syncs.")
        }
        let (action, ids, shownIn) = Self.inbox(perform.action)
        let entryID = perform.undoTitle.map { _ in "entry-\(entries.count + 1)" }
        performEntryID = entryID
        defer { performEntryID = nil }
        var targets: [CoreAPIV1.ActionTargetResult] = []
        var leavesAt: Double?
        for id in ids {
            let intent = MailIntentRequest(
                undoWindow: .milliseconds(perform.undoWindowMs ?? 0), undoTitle: perform.undoTitle
            )
            let outcome = await perTarget?(action, id, shownIn, intent)
                ?? .succeeded(record(action, id, intent, result: .init(messageID: MessageID(id), action: action)))
            switch outcome {
            case .succeeded(let result):
                if let at = result.intent?.leavesAt { leavesAt = at.timeIntervalSince1970 }
                targets.append(.init(
                    id: id, outcome: result.intent?.settled == true ? .done : .queued, accountID: "acct",
                    operationID: result.intent?.operationID ?? intent.operationID, mailboxPath: result.mailboxPath
                ))
            case .failed(let message, _):
                targets.append(.init(id: id, outcome: .failed, failure: message))
            }
        }
        let changed = targets.contains { $0.outcome != .failed }
        let joined = entryID.flatMap { id in entries.contains { $0.id == id } ? id : nil }
        return .actionResult(.init(
            actionID: "action-\(performs.count)", status: !changed ? .failed : targets.contains { $0.outcome == .failed } ? .partial : .queued,
            verdict: .allow, targets: targets,
            undo: changed ? .init(kind: .inverse, actions: [], expiresAt: now.addingTimeInterval(600).timeIntervalSince1970, undoEntryID: joined) : nil,
            leavesAt: leavesAt, untrusted: false
        ))
    }

    /// The A5 action a contract action is, as the tests' backends read it.
    static func inbox(_ action: MailActionsV1.Action) -> (InboxMailAction, [String], String?) {
        switch action {
        case .mailMarkRead(let a): (.markRead, a.messageIDs, nil)
        case .mailMarkUnread(let a): (.markUnread, a.messageIDs, nil)
        case .mailFlag(let a): (.flag, a.messageIDs, nil)
        case .mailUnflag(let a): (.unflag, a.messageIDs, nil)
        case .mailArchive(let a): (.archive, a.messageIDs, a.shownIn)
        case .mailUnarchive(let a): (.move(to: "INBOX"), a.messageIDs, nil)
        case .mailMove(let a): (.move(to: a.destination), a.messageIDs, a.shownIn)
        case .mailTrash(let a): (.delete, a.messageIDs, a.shownIn)
        case .mailSpam(let a): (.markAsJunk(junkPath: "Junk"), a.messageIDs, a.shownIn)
        case .mailNotSpam(let a): (.markNotJunk(inboxPath: "INBOX"), a.messageIDs, a.shownIn)
        case .mailLabelAdd, .mailLabelRemove: preconditionFailure("labels don't go through the action controller")
        }
    }

    nonisolated func read(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result {
        try MainActor.assumeIsolated { try self.handleRead(request) }
    }

    private func handle(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result {
        switch request {
        case .undo(let undo):
            undoRequests.append(undo.entryID)
            undoActors.append(undo.actor)
            if let undoRefusal { throw undoRefusal }
            guard let index = entries.firstIndex(where: { $0.id == undo.entryID }) else {
                throw MailCoreRefusal(code: .notFound, message: "no entry")
            }
            guard entries[index].state == .open else { throw MailCoreRefusal(code: .alreadyUndone, message: "undone") }
            var steps: [CoreAPIV1.UndoStep] = []
            for operationID in entries[index].operationIDs {
                guard let change = changes.firstIndex(where: { $0.operationID == operationID }) else { continue }
                if windowsOpen, changes[change].state == .pending {
                    changes[change].state = .cancelled
                    steps.append(.init(operationID: operationID, undoneBy: .cancel))
                } else {
                    changes[change].state = .inverted
                    steps.append(.init(operationID: operationID, undoneBy: .inverse, inverseOperationID: "inverse-\(operationID)"))
                }
            }
            entries[index].state = .undone
            return .undoResult(.init(entryID: undo.entryID, steps: steps))
        case .cancelMailIntent(let cancel):
            cancelRequests.append(cancel.operationID)
            guard windowsOpen, let index = changes.firstIndex(where: { $0.operationID == cancel.operationID }),
                  changes[index].state == .pending else {
                throw MailCoreRefusal(code: .notCancellable, message: "not cancellable")
            }
            changes[index].state = .cancelled
            return .mailIntentDispatch(.init(operationID: cancel.operationID, state: .failed, outcome: .cancelled))
        default:
            throw MailCoreRefusal(code: .unsupportedRequest, message: "fake")
        }
    }

    private func handleRead(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result {
        switch request {
        case .undoStack:
            stackReads += 1
            return .undoStackResult(.init(entries: entries))
        case .mailIntents(let query):
            intentReads += 1
            let rows = (query.operationIDs ?? []).compactMap { id -> CoreAPIV1.MailIntentRecord? in
                guard let change = changes.first(where: { $0.operationID == id }) else { return nil }
                let state = intentStates[id] ?? (change.state == .cancelled ? .failed : windowsOpen ? .pending : .confirmed)
                return CoreAPIV1.MailIntentRecord(
                    operationID: id, accountID: "acct", kind: .archive, state: state, messageID: change.messageID,
                    createdAt: 0, updatedAt: 0, idempotencyKey: id, deferralCount: 0, sendLaterCarriesMarkdown: false,
                    withdrawal: change.state == .cancelled ? .cancelled : nil
                )
            }
            return .mailIntentsResult(.init(intents: rows))
        default:
            throw MailCoreRefusal(code: .unsupportedRequest, message: "fake")
        }
    }

    static func seconds(_ duration: Duration) -> TimeInterval {
        let (seconds, attoseconds) = duration.components
        return TimeInterval(seconds) + TimeInterval(attoseconds) / 1e18
    }
}

extension MessageRowModel {
    /// A plain row for the projection tests.
    static func preview(id: String) -> MessageRowModel {
        MessageRowModel(id: id, sender: "\(id)@example.com", subject: "Subject \(id)", preview: "Preview",
                        category: .personal, categoryLabel: "Personal", isUnread: false, isPinned: false,
                        dateLabel: "10:00", actions: [])
    }
}

extension InboxViewModel {
    @MainActor static func preview(rows: [MessageRowModel]) -> InboxViewModel {
        let preview = InboxViewModel.designPreview()
        return InboxViewModel(chrome: preview.chrome, sidebarItems: preview.sidebarItems,
                              classicRows: rows, selectedThread: preview.selectedThread, aiIndexStatus: preview.aiIndexStatus,
                              accountIdentity: preview.accountIdentity)
    }
}

extension MessageActionController {
    /// The tests' A5-shaped controller: `performIntent` answers each target of the person's `PerformAction` (through
    /// `intents`, the fake core) and every call the controller makes on the handler itself (an erase; a backend
    /// without the person's route).
    convenience init(
        mailbox: MailboxController,
        refreshBus: MailboxRefreshBus,
        commitDelay: MailCommitDelay,
        performIntent: @escaping @MainActor (InboxMailAction, String, String?, MailIntentRequest?) async -> InboxMailActionOutcome,
        intents: FakeMailIntentCore?,
        reproject: @escaping @MainActor () -> Void,
        reportFailure: @escaping @MainActor (String) -> Void
    ) {
        intents?.perTarget = performIntent
        self.init(
            mailbox: mailbox, refreshBus: refreshBus, commitDelay: commitDelay,
            performInMailbox: { await performIntent($0, $1, $2, nil) }, intents: intents,
            reproject: reproject, reportFailure: reportFailure
        )
    }
}
