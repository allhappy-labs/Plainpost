import Foundation
import PlainpostCore
import PlainpostProtocolTypes
import PlainpostServiceIPC

/// The person at the terminal's mail changes (agent-actions slice 8; design sections 3.4 and 14): `mail mark-read`,
/// `mark-unread`, `archive`, `delete`, `label add`/`remove` and `smart-inbox batch` are each a `PerformAction` to
/// Plainpost Service's writer core as `{origin: human, surface: cli}`, attended and clean, unsigned and naming no grant
/// (`PlainpostCoreRequestPolicy.cliPersonActor`). The core decides the policy and routes Direct or Node; nothing here
/// decides what the person may do. No undo title: a terminal command puts nothing on the app's undo stack (the CLI
/// has no Undo), and no undo window: the change leaves at once.
struct CLIPersonActions: Sendable {
    let channel: (any PlainpostCoreRequestChannel)?

    /// The core's answer, or why there is none.
    enum Outcome {
        case result(CoreAPIV1.ActionResult)
        /// Nothing reached the core, or the core refused the request itself: a CLI error code and its words.
        case refused(code: String, message: String)
        /// The channel failed (the service locked, unreachable, or refusing the client).
        case channel(any Error)
    }

    static let actor = PlainpostCoreRequestPolicy.cliPersonActor

    /// The most targets one request carries (the catalogue's bound for the action; the core checks it again).
    static func maximumTargets(of kind: String) -> Int {
        MailActionsV1.catalog.first { $0.id == kind }?.targets.max ?? 500
    }

    func perform(_ action: MailActionsV1.Action) async -> Outcome {
        guard let channel else {
            return .refused(code: "SERVICE_UNAVAILABLE", message: PlainpostCLIRunnerMessages.serviceUnreachable)
        }
        let request = CoreAPIV1.PerformAction(
            action: action, actor: Self.actor,
            // The person typed the command: there, and acting on what they chose, not on what a model read.
            context: .init(attended: true, tainted: false),
            idempotencyKey: UUID().uuidString.lowercased())
        let response: CoreAPIV1.ResponseEnvelope
        do {
            let envelope = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: .performAction(request)))
            response = try JSONDecoder().decode(
                CoreAPIV1.ResponseEnvelope.self, from: try await channel.performCoreRequest(envelope, submit: true))
        } catch {
            return .channel(error)
        }
        guard response.ok, case .actionResult(let result)? = response.result else {
            return Self.coreRefusal(response.error)
        }
        return .result(result)
    }

    /// A core error before the action ran.
    static func coreRefusal(_ error: CoreAPIV1.CoreError?) -> Outcome {
        guard let error else {
            return .refused(code: "SERVICE_UNAVAILABLE", message: "PlainpostService returned an unexpected mail action result.")
        }
        switch error.code {
        case .invalidRequest, .unsupportedRequest: return .refused(code: "VALIDATION_FAILED", message: error.message)
        case .forbidden: return .refused(code: "PERMISSION_DENIED", message: error.message)
        case .notFound: return .refused(code: "MESSAGE_NOT_FOUND", message: "Message not found.")
        default: return .refused(code: "OPERATION_FAILED", message: error.message)
        }
    }

    /// The refusal a result that changed nothing reads as, or nil when something changed (done, queued, partial).
    static func refusal(of result: CoreAPIV1.ActionResult) -> (code: String, message: String)? {
        switch result.status {
        case .done, .queued, .partial:
            return nil
        case .needsConfirmation:
            // The person's changes never ask (design 4.2); an erase, which would, isn't a CLI command.
            return ("PERMISSION_DENIED", "Plainpost asks to confirm this change: make it in Plainpost. Nothing was changed.")
        case .waitingForApproval:
            // Only an outside agent's change is held for approval (#71); a person's never is. Nothing ran.
            return ("PERMISSION_DENIED", "Plainpost is holding this change for approval: answer it in Plainpost. Nothing was changed yet.")
        case .denied:
            return ("PERMISSION_DENIED", "Plainpost didn't allow this change (\(result.reason ?? "denied")). Nothing was changed.")
        case .failed:
            if !result.targets.isEmpty, result.targets.allSatisfy({ $0.outcome == .notFound }) {
                return ("MESSAGE_NOT_FOUND", "Message not found.")
            }
            let failures = Set(result.targets.compactMap(\.failure)).sorted()
            return ("OPERATION_FAILED", failures.isEmpty ? "The change didn't go through." : failures.joined(separator: " "))
        }
    }

    static func targets(_ result: CoreAPIV1.ActionResult) -> [[String: Any]] {
        result.targets.map { target in
            var row: [String: Any] = ["id": target.id, "outcome": target.outcome.rawValue]
            if let mailboxPath = target.mailboxPath { row["mailbox"] = mailboxPath }
            if let failure = target.failure { row["failure"] = failure }
            return row
        }
    }
}

/// A Smart Inbox batch as the person's actions (agent-actions slice 8): the messages read first (one `mail.mark_read`
/// over the unread ones), then Done (one `mail.archive` per mailbox they're listed from, on that copy), each in requests
/// of at most the catalogue's targets. The first request that changes nothing stops the batch: before any Done it
/// fails the batch, after one the reply says what was Done and what wasn't reached.
struct CLISmartInboxBatch {
    /// The most messages one batch changes (the service batch's bound, kept): a larger one is the app's to make.
    static let maximum = 1_024

    let matching: [MailboxListMessage]

    enum Outcome {
        case done(affected: [String], unprocessed: [String])
        case refused(code: String, message: String)
        case channel(any Error)
    }

    /// The account's Smart Inbox messages a batch of `category` acts on, in ID order.
    static func selection(
        _ messages: [MailboxListMessage], accountID: AccountID, category: SmartInboxBatchCategory
    ) -> [MailboxListMessage] {
        messages
            .filter {
                $0.accountID == accountID && !$0.isDeleted
                    && category.matches(smartCategory: $0.smartCategory, isSeen: $0.isSeen)
            }
            .sorted { $0.id.rawValue < $1.id.rawValue }
    }

    /// The requests, in order, each with the messages it marks Done (none for a read).
    var steps: [(action: MailActionsV1.Action, archives: [String])] {
        var steps: [(action: MailActionsV1.Action, archives: [String])] = []
        let unread = matching.filter { !$0.isSeen }.map(\.id.rawValue)
        for chunk in Self.chunks(unread, of: CLIPersonActions.maximumTargets(of: MailActionsV1.MarkRead.kind)) {
            steps.append((.mailMarkRead(.init(messageIDs: chunk)), []))
        }
        let byMailbox = Dictionary(grouping: matching, by: \.mailboxPath)
        for mailbox in byMailbox.keys.sorted() {
            let ids = byMailbox[mailbox, default: []].map(\.id.rawValue)
            for chunk in Self.chunks(ids, of: CLIPersonActions.maximumTargets(of: MailActionsV1.Archive.kind)) {
                steps.append((.mailArchive(.init(messageIDs: chunk, shownIn: mailbox)), chunk))
            }
        }
        return steps
    }

    func run(_ actions: CLIPersonActions) async -> Outcome {
        let steps = steps
        var affected: [String] = []
        var unprocessed: [String] = []
        for (index, step) in steps.enumerated() {
            let failure: Outcome
            switch await actions.perform(step.action) {
            case .result(let result):
                if let refusal = CLIPersonActions.refusal(of: result) {
                    failure = .refused(code: refusal.code, message: refusal.message)
                } else {
                    for target in result.targets where !step.archives.isEmpty {
                        if target.outcome == .done || target.outcome == .queued {
                            affected.append(target.id)
                        } else {
                            unprocessed.append(target.id)
                        }
                    }
                    continue
                }
            case .refused(let code, let message):
                failure = .refused(code: code, message: message)
            case .channel(let error):
                failure = .channel(error)
            }
            guard !affected.isEmpty else { return failure }
            return .done(affected: affected, unprocessed: unprocessed + steps[index...].flatMap(\.archives))
        }
        return .done(affected: affected, unprocessed: unprocessed)
    }

    /// The batch's reply: one that stopped part way lists the messages it didn't change and says it's partial.
    static func json(category: String, action: String, affected: [String], unprocessed: [String]) -> [String: Any] {
        var json: [String: Any] = [
            "service": "PlainpostService",
            "action": "smart_inbox_batch",
            "category": category,
            "requested_action": action,
            "message_ids": affected,
            "affected_count": affected.count,
        ]
        if !unprocessed.isEmpty {
            json["partial"] = true
            json["unprocessed_message_ids"] = unprocessed
            json["unprocessed_count"] = unprocessed.count
        }
        return json
    }

    static func chunks(_ ids: [String], of size: Int) -> [[String]] {
        let size = max(size, 1)
        return stride(from: 0, to: ids.count, by: size).map { Array(ids[$0..<min($0 + size, ids.count)]) }
    }
}
