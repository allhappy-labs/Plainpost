import Foundation
import ParleyCore
import PlainpostProtocolTypes

/// One action as Ask Mail proposes it to the action contract (agent-actions design, sections 3.1 and 3.2). It names no
/// actor: whatever performs it (`AgentMailActions`) is Ask Mail's, in `runID`, and only that.
public struct AgentActionRequest: Sendable, Equatable {
    public let action: MailActionsV1.Action
    /// The turn's run, which the core binds a card's token to.
    public let runID: String
    /// The chat has read text other people wrote (`AgentToolContext.tainted`).
    public let tainted: Bool
    /// The messages the chat read or showed: a tainted change to any other asks.
    public let scopeMessageIDs: [String]
    /// The undo stack's title for these changes, as "Ask Mail: …".
    public let undoTitle: String
    /// One per call: the approval re-submits the same key, so the core's journal never takes the action twice.
    public let idempotencyKey: String

    public init(action: MailActionsV1.Action, runID: String, tainted: Bool, scopeMessageIDs: [String], undoTitle: String,
                idempotencyKey: String = UUID().uuidString.lowercased()) {
        self.action = action; self.runID = runID; self.tainted = tainted
        self.scopeMessageIDs = scopeMessageIDs; self.undoTitle = undoTitle; self.idempotencyKey = idempotencyKey
    }
}

/// What the core answered, and the undo stack's entry the host recorded the changes under.
public struct AgentActionOutcome: Sendable, Equatable {
    public var result: CoreAPIV1.ActionResult
    /// The entry Undo takes the changes back with (the core's own, or the host's for a label change); nil when
    /// nothing can be put back.
    public var undoEntryID: String?
    public init(result: CoreAPIV1.ActionResult, undoEntryID: String? = nil) {
        self.result = result; self.undoEntryID = undoEntryID
    }
}

/// Ask Mail's port into the action contract (agent-actions design, section 3.2): `PerformAction` on the core, which
/// validates, decides the policy once, records the inverse and executes. An implementation builds Ask Mail's actor
/// (`agent` on `agent_chat`, the request's run) and no other: nothing the agent proposes is decided as a person's.
/// The card's token stays inside the executor; the model never sees it.
public protocol AgentMailActions: Sendable {
    func perform(_ request: AgentActionRequest) async throws -> AgentActionOutcome
    /// Re-submits `request` with the person's answer to its card; a card the core no longer honours comes back as a
    /// fresh one to show.
    func approve(_ request: AgentActionRequest, token: String, selection: [String]?) async throws -> AgentActionOutcome
}

/// What the app shows and checks around a contract tool: the mail rows a card and a step list, a label's name,
/// whether the mailbox takes changes now, and the refresh once a change is in.
public protocol ContractToolHost: Sendable {
    /// False while the mailbox is read-only (offline lease, cached read-only runtime).
    func allowsMutations() async -> Bool
    /// Every message a card proposes to change, as rows; nil when none can be read.
    func cardBlock(_ messageIDs: [String]) async -> ParleyBlock?
    /// The messages a step changed, as its details show them; nil for none.
    func stepDetail(_ messageIDs: [String]) async -> ParleyBlock?
    /// A label's name in the account of `messageID`.
    func labelTitle(_ labelID: String, messageID: String?) async -> String?
    /// A change is in: the mailbox shows it.
    func actionsSettled() async
}

/// Ask Mail's mailbox and label tools: one per catalogue entry the core executes (agent-actions design, section 3.2).
/// The descriptor's name and the action come from the catalogue, the words from `ContractToolPresentation`. Running
/// one is a `PerformAction` through `AgentMailActions`; the core decides whether a person answers a card first, from
/// the chat's taint and the messages it read or showed, and the executor shows that card and re-submits the answer.
public struct ContractAgentTool: AgentTool {
    public let entry: MailActionsV1.ActionCatalogEntry
    let presentation: ContractToolPresentation
    let actions: (any AgentMailActions)?
    let host: any ContractToolHost
    /// The Mac's Ask Mail: a card's messages show in the mail list for review instead of on the card.
    let reviewsInList: Bool

    /// The tools of `catalog`: every entry the core executes that changes mail and has words here. `actions` nil
    /// (no core route) keeps the tools, which then refuse, so the model's tool list doesn't change with the mailbox.
    public static func make(catalog: [MailActionsV1.ActionCatalogEntry] = MailActionsV1.catalog,
                            actions: (any AgentMailActions)?, host: any ContractToolHost,
                            reviewsInList: Bool = false) -> [ContractAgentTool] {
        catalog.compactMap { entry in
            guard entry.effect == .core, entry.capability != .read, entry.targets.kind == .messages,
                  let presentation = ContractToolPresentation.of(entry.id) else { return nil }
            return ContractAgentTool(entry: entry, presentation: presentation, actions: actions, host: host,
                                     reviewsInList: reviewsInList)
        }
    }

    public var descriptor: AgentToolDescriptor {
        var properties: [String: AgentJSON] = ["message_ids": ["type": "array", "items": ["type": "string"]]]
        for parameter in presentation.parameters {
            properties[parameter.argument] = ["type": "string", "description": .string(parameter.description)]
        }
        return AgentToolDescriptor(
            name: entry.toolName, title: presentation.title, doneTitle: presentation.doneTitle,
            failedTitle: presentation.failedTitle, systemImage: presentation.systemImage,
            description: "\(presentation.description) IDs must come from earlier results. The user can undo it.",
            parameters: ["type": "object", "properties": .object(properties),
                         "required": .array((["message_ids"] + presentation.parameters.map(\.argument)).map(AgentJSON.string))],
            readsUntrusted: entry.readsUntrusted
        )
    }

    public func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        guard case let .finished(output) = try await start(arguments, context: context) else {
            throw AgentToolError(code: "needs_confirmation", message: "This change needs the user's approval in the chat.")
        }
        return output
    }

    public func start(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolStep {
        let ids = Self.messageIDs(arguments)
        guard !ids.isEmpty else { throw AgentToolError.invalidArguments("message_ids is required.") }
        if let max = entry.targets.max, ids.count > max {
            throw AgentToolError.invalidArguments("At most \(max) messages at once.")
        }
        try context.requireKnown(ids)
        try context.requireInScope(ids)
        guard let actions, await host.allowsMutations() else {
            throw AgentToolError(code: "read_only", message: "This mailbox is read-only right now.")
        }
        let request = AgentActionRequest(
            action: try action(arguments, messageIDs: ids), runID: context.runID, tainted: context.tainted,
            scopeMessageIDs: Array(context.knownIDs.sorted().prefix(Self.scopeLimit)),
            undoTitle: "Ask Mail: \(presentation.doneTitle)"
        )
        return try await step(try await actions.perform(request), request: request, actions: actions, proposed: ids, arguments: arguments)
    }

    /// The most read or shown messages a request names (core-api's bound).
    static let scopeLimit = 5_000

    /// The `message_ids` argument, each message once in the order given (the contract refuses a repeat).
    static func messageIDs(_ arguments: AgentJSON) -> [String] {
        var ids: [String] = []
        for id in (arguments["message_ids"]?.array ?? []).compactMap(\.string) where !ids.contains(id) { ids.append(id) }
        return ids
    }

    /// The contract's action: `kind` is the entry's ID, the arguments under their contract names. The generated
    /// decoder checks the members; the core checks the bounds.
    func action(_ arguments: AgentJSON, messageIDs: [String]) throws -> MailActionsV1.Action {
        var object: [String: Any] = ["kind": entry.id, "messageIDs": messageIDs]
        for parameter in presentation.parameters {
            guard let value = arguments[parameter.argument]?.string, !value.isEmpty else {
                throw AgentToolError.invalidArguments("\(parameter.argument) is required.")
            }
            object[parameter.member] = value
        }
        do {
            return try JSONDecoder().decode(MailActionsV1.Action.self, from: JSONSerialization.data(withJSONObject: object))
        } catch {
            throw AgentToolError.invalidArguments("These arguments don't make a \(entry.toolName) action.")
        }
    }

    /// The core's answer as the executor's next step: a card to show, or the finished change.
    private func step(_ outcome: AgentActionOutcome, request: AgentActionRequest, actions: any AgentMailActions,
                      proposed: [String], arguments: AgentJSON) async throws -> AgentToolStep {
        let result = outcome.result
        if result.status == .needsConfirmation, let facts = result.card, let token = result.confirmationToken {
            let card = await card(facts, reason: result.reason, proposed: proposed)
            return .confirm(card) { approval in
                let selection: [String]? = if case let .narrowed(selected, _) = approval { selected } else { nil }
                let answer = try await actions.approve(request, token: token, selection: selection)
                return try await step(answer, request: request, actions: actions, proposed: proposed, arguments: arguments)
            }
        }
        return .finished(try await output(outcome, proposed: proposed, arguments: arguments))
    }

    /// The card from the core's facts: how many, whether they go to Trash, and why it asks when the chat read other
    /// people's mail.
    private func card(_ facts: CoreAPIV1.ActionCard, reason: String?, proposed: [String]) async -> ParleyConfirmation {
        let isDelete = entry.id == "mail.trash" || facts.trash == true
        let words = isDelete ? ContractToolPresentation.trash : presentation
        var detail: [String] = []
        if isDelete { detail.append("You can find them in Trash.") }
        if reason == "tainted_bulk" || reason == "tainted_unscoped" {
            detail.append("Ask Mail read mail from other people in this chat, so it checks with you first.")
        }
        var card = ParleyConfirmation(
            id: "confirm-\(entry.toolName)-\(UUID().uuidString.prefix(6))",
            title: words.confirmTitle(things: Self.count(facts.targetCount)),
            detail: detail.joined(separator: " "),
            approveTitle: isDelete ? "Delete" : reviewsInList ? words.reviewTitle : "Continue",
            cancelTitle: "Cancel",
            isDestructive: isDelete,
            reviewMessageIDs: proposed,
            // Under review the mail list shows the messages; otherwise the card lists them.
            detailBlock: reviewsInList ? nil : await host.cardBlock(proposed)
        )
        card.countedTitle = ParleyCountedTitle(one: words.confirmTitle(things: "1 message"),
                                               other: words.confirmTitle(things: "%d messages"))
        return card
    }

    /// What the model reads back, the step's row, its details and the undo offer.
    private func output(_ outcome: AgentActionOutcome, proposed: [String], arguments: AgentJSON) async throws -> AgentToolOutput {
        let result = outcome.result
        switch result.status {
        case .denied:
            throw AgentToolError(code: "not_allowed", message: "Ask Mail isn't allowed to make this change (\(result.reason ?? "denied")).")
        case .failed:
            let reasons = Set(result.targets.compactMap(\.failure))
            throw AgentToolError.failed(reasons.isEmpty ? "The change didn't go through." : reasons.sorted().joined(separator: " "))
        case .needsConfirmation:
            throw AgentToolError.failed("The change wasn't confirmed.")
        case .waitingForApproval:
            // Held for a person's answer in the approval queue (#71): nothing changed yet.
            throw AgentToolError(code: "waiting_for_approval", message: "The change is waiting for approval in Plainpost's approval queue; nothing changed yet.")
        case .done, .queued, .partial:
            break
        }
        let changed = result.targets.filter { $0.outcome == .done || $0.outcome == .queued }
        let failed: [AgentJSON] = result.targets.filter { $0.outcome == .failed || $0.outcome == .notFound }.map { target in
            ["message_id": .string(target.id), "reason": .string(target.failure ?? "Message not found.")]
        }
        let skipped = Set(result.undo?.skippedAccountIDs ?? [])
        let notUndoable = result.undo == nil
            ? changed.map(\.id)
            : changed.filter { $0.accountID.map(skipped.contains) ?? false }.map(\.id)
        let asked = result.targets.isEmpty ? proposed.count : result.targets.count
        let summary = presentation.summary(changed: changed.count, of: asked)
        var detail = ""
        if let labelID = arguments["label_id"]?.string, presentation.parameters.contains(where: { $0.member == "labelID" }) {
            // The details show the messages in place of the IDs, so they name the label too.
            detail = "label: \(await host.labelTitle(labelID, messageID: proposed.first) ?? labelID)"
        }
        await host.actionsSettled()
        var content: [String: AgentJSON] = ["done": .array(changed.map { .string($0.id) }), "failed": .array(failed),
                                            "not_undoable": .array(notUndoable.map(AgentJSON.string))]
        if result.status == .queued { content["queued"] = true }
        let undo = outcome.undoEntryID.flatMap { entryID -> AgentUndo? in
            guard !changed.isEmpty, let plan = result.undo else { return nil }
            return AgentUndo(label: summary, entryID: entryID, expiresAt: Date(timeIntervalSince1970: plan.expiresAt))
        }
        return AgentToolOutput(
            content: .object(content), summary: summary, detail: detail, undo: undo,
            detailBlock: await host.stepDetail(changed.map(\.id)), untrusted: result.untrusted
        )
    }

    static func count(_ n: Int) -> String { n == 1 ? "1 message" : "\(n) messages" }
}

/// The words of a contract tool, by action ID: Swift presentation keyed by the contract (agent-actions design,
/// section 3.4), never a second list of what can be done. An entry with no words here gets no tool.
struct ContractToolPresentation: Sendable, Equatable {
    /// An argument the model sends under `argument` and the contract names `member`.
    struct Parameter: Sendable, Equatable {
        let argument: String
        let member: String
        let description: String
    }

    let description: String
    let title: String
    let doneTitle: String
    let failedTitle: String
    let systemImage: String
    /// The summary's verb and what follows the count: "Marked 3 Done".
    let verb: String
    let past: String
    /// Whether the summary counts in words ("Labeled 3 messages").
    var countsMessages = false
    /// A review card's button; the mail list's banner says the same.
    let reviewTitle: String
    /// The card's question, `%@` the count in words.
    let confirm: String
    var parameters: [Parameter] = []

    func confirmTitle(things: String) -> String { confirm.replacingOccurrences(of: "%@", with: things) }

    func summary(changed: Int, of asked: Int) -> String {
        let suffix = past.isEmpty ? "" : " " + past
        if countsMessages {
            return changed == asked ? "\(verb) \(ContractAgentTool.count(changed))" : "\(verb) \(changed) of \(ContractAgentTool.count(asked))"
        }
        return changed == asked ? "\(verb) \(changed)\(suffix)" : "\(verb) \(changed) of \(asked)\(suffix)"
    }

    /// A move the core found lands in Trash reads as a delete.
    static var trash: ContractToolPresentation { of("mail.trash")! }

    static func of(_ id: String) -> ContractToolPresentation? {
        switch id {
        case "mail.mark_read":
            .init(description: "Mark the given messages read.", title: "Marking read", doneTitle: "Marked read",
                  failedTitle: "Couldn't mark read", systemImage: "envelope.open", verb: "Marked", past: "read",
                  reviewTitle: "Mark as read", confirm: "Mark %@ read?")
        case "mail.mark_unread":
            .init(description: "Mark the given messages unread.", title: "Marking unread", doneTitle: "Marked unread",
                  failedTitle: "Couldn't mark unread", systemImage: "envelope.badge", verb: "Marked", past: "unread",
                  reviewTitle: "Mark as unread", confirm: "Mark %@ unread?")
        case "mail.flag":
            .init(description: "Flag the given messages.", title: "Flagging", doneTitle: "Flagged",
                  failedTitle: "Couldn't flag", systemImage: "flag", verb: "Flagged", past: "",
                  reviewTitle: "Flag", confirm: "Flag %@?")
        case "mail.unflag":
            .init(description: "Remove the flags from the given messages.", title: "Removing flags", doneTitle: "Removed flags",
                  failedTitle: "Couldn't remove flags", systemImage: "flag.slash", verb: "Unflagged", past: "",
                  reviewTitle: "Remove flags", confirm: "Remove flags from %@?")
        case "mail.archive":
            .init(description: "Mark the given messages Done: they leave the Inbox for the archive.", title: "Marking Done",
                  doneTitle: "Marked Done", failedTitle: "Couldn't mark Done", systemImage: "checkmark.circle",
                  verb: "Marked", past: "Done", reviewTitle: "Mark Done", confirm: "Mark %@ Done?")
        case "mail.unarchive":
            .init(description: "Move the given messages back to the Inbox (not Done).", title: "Moving to Inbox",
                  doneTitle: "Moved to Inbox", failedTitle: "Couldn't move to Inbox", systemImage: "tray.and.arrow.down",
                  verb: "Moved", past: "to Inbox", reviewTitle: "Move to Inbox", confirm: "Move %@ to the Inbox?")
        case "mail.move":
            .init(description: "Move the given messages to a folder.", title: "Moving", doneTitle: "Moved",
                  failedTitle: "Couldn't move", systemImage: "folder", verb: "Moved", past: "",
                  reviewTitle: "Move", confirm: "Move %@?",
                  parameters: [.init(argument: "mailbox", member: "destination", description: "Folder path from list_mailboxes")])
        case "mail.trash":
            .init(description: "Move the given messages to Trash.", title: "Moving to Trash", doneTitle: "Moved to Trash",
                  failedTitle: "Couldn't move to Trash", systemImage: "trash", verb: "Moved", past: "to Trash",
                  reviewTitle: "Delete", confirm: "Delete %@?")
        case "mail.spam":
            .init(description: "Mark the given messages as junk: they move to the Junk folder.", title: "Marking as junk",
                  doneTitle: "Marked as junk", failedTitle: "Couldn't mark as junk", systemImage: "xmark.bin",
                  verb: "Moved", past: "to Junk", reviewTitle: "Mark as junk", confirm: "Mark %@ as junk?")
        case "mail.not_spam":
            .init(description: "Mark the given messages as not junk: they move back to the Inbox.", title: "Marking not junk",
                  doneTitle: "Marked not junk", failedTitle: "Couldn't mark not junk", systemImage: "tray.and.arrow.up",
                  verb: "Moved", past: "to Inbox", reviewTitle: "Not junk", confirm: "Mark %@ not junk?")
        case "mail.label_add":
            .init(description: "Add a label to messages. label_id comes from list_labels.", title: "Adding label",
                  doneTitle: "Added label", failedTitle: "Couldn't add the label", systemImage: "tag",
                  verb: "Labeled", past: "", countsMessages: true, reviewTitle: "Add label", confirm: "Label %@?",
                  parameters: [.init(argument: "label_id", member: "labelID", description: "Label ID from list_labels")])
        case "mail.label_remove":
            .init(description: "Remove a label from messages. label_id comes from list_labels.", title: "Removing label",
                  doneTitle: "Removed label", failedTitle: "Couldn't remove the label", systemImage: "tag.slash",
                  verb: "Unlabeled", past: "", countsMessages: true, reviewTitle: "Remove label", confirm: "Unlabel %@?",
                  parameters: [.init(argument: "label_id", member: "labelID", description: "Label ID from list_labels")])
        default:
            nil
        }
    }
}
