import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes

/// A person's mail action, from any surface of either app (a swipe, the bars, a key, ⌘K, a menu, the iPhone's Command,
/// the source reader, an Ask Mail answer card's button): one `PerformAction` on the core as the person (agent-actions
/// slice 9, design 3.4), over the session's store-first transport. The core decides it, journals every target and
/// shows it in one write, and with `undoTitle` puts the whole action on its undo stack as one entry (the A5 route made
/// one entry per message). An erase isn't a contract action: it stays provider first (D8), on the handler.
struct PersonMailActions: Sendable {
    let actions: CoreMailActions
    /// The account and source generation the list read a message under (`InboxMailActionHandling.personActionSource`),
    /// sent as the call's `expectedSources` so the core refuses an action whose account switched source since (#75).
    /// A message it throws for (no list read its account) fails alone; nil sends no generations.
    var source: (@Sendable (String) throws -> PersonActionSource?)?

    /// The most targets one `PerformAction` takes (mail-actions-v1's `maxItems`); a larger action is several calls.
    static let maximumTargets = MailActionsV1.archiveMessageIDsMaxItems

    /// What a person's action did: each message's outcome, the core entries Undo takes it back by, and the changes'
    /// journal rows.
    struct Outcome: Sendable {
        var outcomes: [String: InboxMailActionOutcome] = [:]
        var undoEntryIDs: [String] = []
    }

    /// The contract action `action` is on `messageIDs`; nil for an erase. Not done (`isNotDone`) is Unarchive: the
    /// core moves each message back to its own account's Inbox. Spam and Not Spam name no folder: the core resolves
    /// each account's Junk or Inbox.
    static func contractAction(
        _ action: InboxMailAction, messageIDs: [String], shownIn: String?, isNotDone: Bool = false
    ) -> MailActionsV1.Action? {
        if isNotDone { return .mailUnarchive(.init(messageIDs: messageIDs)) }
        switch action {
        case .markRead: return .mailMarkRead(.init(messageIDs: messageIDs))
        case .markUnread: return .mailMarkUnread(.init(messageIDs: messageIDs))
        case .flag: return .mailFlag(.init(messageIDs: messageIDs))
        case .unflag: return .mailUnflag(.init(messageIDs: messageIDs))
        case .archive: return .mailArchive(.init(messageIDs: messageIDs, shownIn: shownIn))
        case .delete: return .mailTrash(.init(messageIDs: messageIDs, shownIn: shownIn))
        case .move(let destination): return .mailMove(.init(messageIDs: messageIDs, destination: destination, shownIn: shownIn))
        case .markAsJunk: return .mailSpam(.init(messageIDs: messageIDs, shownIn: shownIn))
        case .markNotJunk: return .mailNotSpam(.init(messageIDs: messageIDs, shownIn: shownIn))
        case .deletePermanently: return nil
        }
    }

    /// Performs `action` on `messageIDs` (in this order: the core changes them in it) as the person at `surface`. With
    /// `undoTitle` it goes on the undo stack as one entry per call; `undoWindow` holds it on the device until it is
    /// over. A message the core refused, or couldn't find, fails on its own.
    func perform(
        _ action: InboxMailAction, messageIDs: [String], shownIn: String?, isNotDone: Bool = false,
        surface: CoreAPIV1.ActionActorSurface = .ui, undoWindow: Duration = .zero, undoTitle: String? = nil,
        settled: @MainActor ([String]) -> Void = { _ in }
    ) async -> Outcome {
        var outcome = Outcome()
        guard !messageIDs.isEmpty else { return outcome }
        var read: [String] = []
        var generations: [String: PersonActionSource] = [:]
        for id in messageIDs {
            do {
                if let known = try source?(id) { generations[id] = known }
                read.append(id)
            } catch {
                outcome.outcomes[id] = .failed(for: error, action: "person-action-source")
            }
        }
        if read.count < messageIDs.count { await settled(messageIDs.filter { !read.contains($0) }) }
        for call in Self.calls(read, sources: generations) {
            let chunk = call.messageIDs
            guard let contract = Self.contractAction(action, messageIDs: chunk, shownIn: shownIn, isNotDone: isNotDone) else {
                for id in chunk { outcome.outcomes[id] = .failed(message: MailActionFailure.genericMessage) }
                continue
            }
            let request = CoreMailActions.Request(
                contract, actor: .person(surface), attended: true,
                undoWindow: undoWindow > .zero ? undoWindow : nil, undoTitle: undoTitle,
                expectedSources: call.expectedSources
            )
            do {
                let result = try await actions.perform(request)
                if let entryID = result.undo?.undoEntryID, !outcome.undoEntryIDs.contains(entryID) {
                    outcome.undoEntryIDs.append(entryID)
                }
                outcome.outcomes.merge(Self.outcomes(of: result, action: action, messageIDs: chunk)) { _, new in new }
            } catch let refusal as MailCoreRefusal {
                let failure = InboxMailActionOutcome.failed(for: refusal.actionError, action: "person-action")
                for id in chunk { outcome.outcomes[id] = failure }
            } catch {
                let failure = InboxMailActionOutcome.failed(for: error, action: "person-action")
                for id in chunk { outcome.outcomes[id] = failure }
            }
            await settled(chunk)
        }
        return outcome
    }

    /// Each message's outcome in `result`. A person is never asked (the policy allows a person's changes), so a card
    /// or a denial fails the whole call with its reason.
    static func outcomes(
        of result: CoreAPIV1.ActionResult, action: InboxMailAction, messageIDs: [String]
    ) -> [String: InboxMailActionOutcome] {
        var outcomes: [String: InboxMailActionOutcome] = [:]
        switch result.status {
        case .needsConfirmation, .denied, .waitingForApproval:
            for id in messageIDs { outcomes[id] = .failed(message: MailActionFailure.genericMessage) }
            return outcomes
        case .done, .queued, .partial, .failed:
            break
        }
        let leavesAt = result.leavesAt.map { Date(timeIntervalSince1970: $0) }
        for target in result.targets {
            switch target.outcome {
            case .done, .queued:
                outcomes[target.id] = .succeeded(InboxMailActionResult(
                    messageID: MessageID(target.id), action: action,
                    seen: action == .markRead ? true : action == .markUnread ? false : nil,
                    // Where it went once the provider or the Node confirmed it; a Trash is a move, never an erase.
                    mailboxPath: target.mailboxPath ?? action.moveDestination,
                    intent: target.operationID.map {
                        MailIntentReceipt(
                            operationID: $0, undoEntryID: result.undo?.undoEntryID, leavesAt: leavesAt,
                            settled: target.outcome == .done
                        )
                    }
                ))
            case .failed:
                outcomes[target.id] = Self.failure(of: target)
            case .notFound:
                outcomes[target.id] = .failed(message: Self.notFoundMessage, kind: .accountSourceChanged)
            }
        }
        // A target the core didn't answer for (it never does) fails rather than passing unseen.
        for id in messageIDs where outcomes[id] == nil { outcomes[id] = .failed(message: MailActionFailure.genericMessage) }
        return outcomes
    }

    static let notFoundMessage = "This message isn’t in this mailbox any more."

    /// A failed target's outcome from its core error code (#75): a refusal the person reads (`mail_refused`, a missing
    /// folder) left the message as it was, so its row is patched back without reading the list again; a source that
    /// moved on (`store_refused`) reloads it; a target without a code (an older core) reloads as before.
    static func failure(of target: CoreAPIV1.ActionTargetResult) -> InboxMailActionOutcome {
        let text = target.failure ?? MailActionFailure.genericMessage
        guard let code = target.failureCode else { return .failed(message: text, kind: .listOutOfDate) }
        return .failed(for: MailCoreRefusal(code: code, message: text).actionError, action: "person-action-target")
    }

    /// One `PerformAction` of a person's action: its messages, in the action's order, and the generation of the one
    /// account they were read under (nil: none known, unfenced).
    struct Call: Equatable, Sendable {
        var messageIDs: [String]
        var expectedSources: [String: Int64]?
    }

    /// `messageIDs` as calls: one per account and generation it was read at, in the order each first appears, each at
    /// most `maximumTargets`. The core refuses a whole call whose generation moved on (#75), so a batch read across a
    /// Direct↔Node switch (the iPhone reads each message at its own generation) has only the stale messages refused
    /// and the others run, as the per-message check before it did. Messages no generation is known for go unfenced.
    static func calls(_ messageIDs: [String], sources: [String: PersonActionSource]) -> [Call] {
        var order: [PersonActionSource?] = []
        var groups: [PersonActionSource?: [String]] = [:]
        for id in messageIDs {
            let key = sources[id]
            if groups[key] == nil { order.append(key) }
            groups[key, default: []].append(id)
        }
        return order.flatMap { key -> [Call] in
            let ids = groups[key] ?? []
            let fence = key.map { [$0.accountID: $0.generation] }
            return stride(from: 0, to: ids.count, by: maximumTargets).map {
                Call(messageIDs: Array(ids[$0..<min($0 + maximumTargets, ids.count)]), expectedSources: fence)
            }
        }
    }

    /// A label on (`add`) or off one message, the person's: `mail.label_add` or `mail.label_remove`. The core keeps no
    /// undo entry for a label (#46): the label menu's own ledger entry undoes it. Throws the core's refusal, or the
    /// target's failure.
    func setLabel(_ labelID: String, on messageID: String, add: Bool) async throws {
        let action: MailActionsV1.Action = add
            ? .mailLabelAdd(.init(messageIDs: [messageID], labelID: labelID))
            : .mailLabelRemove(.init(messageIDs: [messageID], labelID: labelID))
        let result: CoreAPIV1.ActionResult
        do {
            result = try await actions.perform(.init(action, actor: .person(.ui)))
        } catch let refusal as MailCoreRefusal {
            throw refusal.actionError
        }
        guard result.changedMessageIDs.contains(messageID) else {
            throw PlainpostError.validationFailed(result.targets.first?.failure ?? MailActionFailure.genericMessage)
        }
    }
}

extension MailIntentTransport {
    /// A person's mail actions over this transport (`PersonMailActions`).
    var personActions: PersonMailActions { PersonMailActions(actions: mailActions, source: nil) }
}

/// The account a person's action targets and the source generation the list read it at (#75).
public struct PersonActionSource: Sendable, Hashable {
    public let accountID: String
    public let generation: Int64

    public init(accountID: String, generation: Int64) {
        self.accountID = accountID
        self.generation = generation
    }
}
