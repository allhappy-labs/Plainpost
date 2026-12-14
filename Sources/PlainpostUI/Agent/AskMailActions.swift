import Foundation
import PlainpostAgent
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes

/// Ask Mail's port into the action contract (agent-actions slice 6), on both apps: `PerformAction` over the session's
/// store-first transport (the iPhone's in-process core; the Mac service's over the core channel, which admits it as
/// Ask Mail). Every request it sends is Ask Mail's, in the request's run: the agent's code reaches the core only
/// through `AgentMailActions`, which names no actor, so nothing it proposes is decided as a person's.
///
/// What changed goes on the session's one undo stack as Ask Mail's (O2 A): the core's own entry (titled by the
/// request), or, for a label change, which the core keeps no entry for, a host entry that performs the core's inverse.
/// Undo, from the chat, ⌘Z or the toast, is decided as the person who pressed it.
struct AskMailActions: AgentMailActions {
    let actions: CoreMailActions
    /// Records a change on the undo stack; returns its entry.
    let record: @MainActor @Sendable (CoreAPIV1.ActionResult, String) -> String?
    /// How long a change waits before it leaves. Nil, as Ask Mail's changes always have: they leave at once, and Undo
    /// inverts them.
    var undoWindow: Duration?

    func perform(_ request: AgentActionRequest) async throws -> AgentActionOutcome {
        try await outcome(of: { try await actions.perform(Self.wire(request, undoWindow: undoWindow)) }, request: request)
    }

    func approve(_ request: AgentActionRequest, token: String, selection: [String]?) async throws -> AgentActionOutcome {
        try await outcome(of: {
            try await actions.approve(Self.wire(request, undoWindow: undoWindow), token: token, selection: selection)
        }, request: request)
    }

    /// The contract's request: always Ask Mail's actor, with a person in the chat to answer a card now.
    static func wire(_ request: AgentActionRequest, undoWindow: Duration? = nil) -> CoreMailActions.Request {
        CoreMailActions.Request(
            request.action, actor: .askMail(runID: request.runID), attended: true, tainted: request.tainted,
            scopeMessageIDs: request.scopeMessageIDs.isEmpty ? nil : request.scopeMessageIDs,
            undoWindow: undoWindow, undoTitle: request.undoTitle, idempotencyKey: request.idempotencyKey
        )
    }

    private func outcome(
        of send: () async throws -> CoreAPIV1.ActionResult, request: AgentActionRequest
    ) async throws -> AgentActionOutcome {
        let result: CoreAPIV1.ActionResult
        do {
            result = try await send()
        } catch let refusal as MailCoreRefusal {
            throw Self.toolError(refusal)
        }
        return AgentActionOutcome(result: result, undoEntryID: await record(result, request.undoTitle))
    }

    /// The core's refusal in words the model can repeat.
    static func toolError(_ refusal: MailCoreRefusal) -> AgentToolError {
        switch refusal.code {
        case .notFound: .failed("Those messages aren't in this mailbox any more.")
        default: .failed(refusal.message.isEmpty ? MailActionFailure.genericMessage : refusal.message)
        }
    }

    /// The catalogue as the core offers it, in the generated type the tools are built from; this build's own when the
    /// core can't be read.
    static func catalog(_ actions: CoreMailActions?) -> [MailActionsV1.ActionCatalogEntry] {
        guard let entries = try? actions?.catalog().entries,
              let data = try? JSONEncoder().encode(entries),
              let decoded = try? JSONDecoder().decode([MailActionsV1.ActionCatalogEntry].self, from: data) else {
            return MailActionsV1.catalog
        }
        return decoded
    }
}

extension UndoLedger {
    /// Puts Ask Mail's change on the stack (O2 A) and returns the entry the chat's Undo takes back: the core's own entry
    /// (read into the stack now, so ⌘Z sees it), or a host entry performing the core's inverse for a change the core
    /// keeps none for (labels). Nil when nothing changed or nothing would be put back.
    func recordAskMail(_ result: CoreAPIV1.ActionResult, title: String) -> String? {
        guard !result.changedMessageIDs.isEmpty, let plan = result.undo else { return nil }
        if let entryID = plan.undoEntryID {
            refresh()
            return entryID
        }
        guard !plan.actions.isEmpty, let transport else { return nil }
        let inverses = plan.actions
        let actions = transport.mailActions
        return registerHost(HostAction(
            kind: .labels, expiresAt: Date(timeIntervalSince1970: plan.expiresAt),
            undo: {
                // Whoever pressed Undo puts it back, as a person (agent-actions design 3.1).
                var undone = false
                for inverse in inverses {
                    let answer = try? await actions.perform(.init(inverse, actor: .person(.ui)))
                    if let answer, !answer.changedMessageIDs.isEmpty { undone = true }
                }
                return undone
            }
        ), title: title)
    }
}
