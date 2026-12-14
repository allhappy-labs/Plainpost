import Foundation
import PlainpostProtocolTypes

/// The action contract's client (agent-actions slice 5, #27, #28; design `docs/plans/2026-11-19-agent-actions-design.md`,
/// sections 2, 3.1 and 3.2): `ActionCatalog` and `PerformAction` on the core, for both apps. The core validates, decides
/// the policy once (`core/policy/actionpolicy`), records the inverse, picks the Direct or the Node route and executes;
/// this client only carries the request and the answer, so a person's tap and Ask Mail go through one executor.
///
/// It reaches the core through two closures: `submit` on the writer (the iPhone's in-process core; the Mac service's
/// over the core channel, which admits `PerformAction` only as a person or Ask Mail) and `read` on a reader (the Mac
/// app's own reader core). A card's `confirmationToken` stays with the caller that asked: `approve` re-submits the
/// request it came with, and nothing here hands the token to a model.
public struct CoreMailActions: Sendable {
    public typealias Submit = @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.Result
    public typealias Read = @Sendable (CoreAPIV1.Request) throws -> CoreAPIV1.Result

    private let submitRequest: Submit
    private let readRequest: Read

    public init(submit: @escaping Submit, read: @escaping Read) {
        self.submitRequest = submit
        self.readRequest = read
    }

    /// Both halves on one core (the iPhone's writer, a test's core).
    public init(core: any CoreMailStoreReading) {
        let client = CoreReadClient(reader: core)
        self.init(submit: { try await client.submit($0) }, read: { try client.call($0) })
    }

    public enum Failure: Error, Equatable, Sendable {
        /// The core answered with another kind of result.
        case unexpectedResult
    }

    /// Who decided an action, as the core's policy reads it.
    public enum Actor: Sendable, Equatable {
        /// A person in the UI, or at a key or a shortcut.
        case person(CoreAPIV1.ActionActorSurface = .ui)
        /// Ask Mail, in the run `runID`.
        case askMail(runID: String)

        public var wire: CoreAPIV1.ActionActor {
            switch self {
            case .person(let surface): CoreAPIV1.ActionActor(origin: .human, surface: surface)
            case .askMail(let runID): CoreAPIV1.ActionActor(origin: .agent, runID: runID, surface: .agentChat)
            }
        }
    }

    /// One action as submitted. Keep it to approve its card: the approval re-submits the same action, actor and
    /// `idempotencyKey`, so the core's journal never takes it twice.
    public struct Request: Sendable, Equatable {
        public let action: MailActionsV1.Action
        public let actor: Actor
        /// A person is there to answer a card now.
        public let attended: Bool
        /// The run has read third-party mail (an earlier result's `untrusted`).
        public let tainted: Bool
        /// The messages the run read or showed.
        public let scopeMessageIDs: [String]?
        /// The changes leave once it is over (0…600 s); nil leaves at once.
        public let undoWindow: Duration?
        /// Puts the action on the undo stack under this title (one entry for every target).
        public let undoTitle: String?
        public let idempotencyKey: String
        /// The source generation the caller read each target account at (#75): the core refuses the whole request
        /// (`store_refused`, generationConflict) when one of them moved on since, and nothing runs. Nil: unfenced.
        public let expectedSources: [String: Int64]?

        public init(
            _ action: MailActionsV1.Action, actor: Actor, attended: Bool = true, tainted: Bool = false,
            scopeMessageIDs: [String]? = nil, undoWindow: Duration? = nil, undoTitle: String? = nil,
            idempotencyKey: String = UUID().uuidString.lowercased(), expectedSources: [String: Int64]? = nil
        ) {
            self.expectedSources = expectedSources.flatMap { $0.isEmpty ? nil : $0 }
            self.action = action
            self.actor = actor
            self.attended = attended
            self.tainted = tainted
            self.scopeMessageIDs = scopeMessageIDs
            self.undoWindow = undoWindow
            self.undoTitle = undoTitle
            self.idempotencyKey = idempotencyKey
        }

        /// The window in whole milliseconds, within core-api's 0…600,000.
        var undoWindowMs: Int? {
            guard let undoWindow else { return nil }
            let (seconds, attoseconds) = undoWindow.components
            return Int(min(max(seconds * 1_000 + attoseconds / 1_000_000_000_000_000, 0), 600_000))
        }

        func wire(approval: CoreAPIV1.ActionApproval?) -> CoreAPIV1.PerformAction {
            CoreAPIV1.PerformAction(
                action: action, actor: actor.wire,
                context: .init(attended: attended, tainted: tainted, scopeMessageIDs: scopeMessageIDs),
                approval: approval, idempotencyKey: idempotencyKey, undoWindowMs: undoWindowMs, undoTitle: undoTitle,
                expectedSources: expectedSources?.sorted { $0.key < $1.key }.map {
                    CoreAPIV1.ExpectedMailSource(accountID: $0.key, generation: Int($0.value))
                })
        }
    }

    /// The catalogue and, for each of `accountIDs`, its route and what it can't do (a read, on the reader).
    public func catalog(accountIDs: [String] = []) throws -> CoreAPIV1.ActionCatalogResult {
        guard case .actionCatalogResult(let result) = try readRequest(.actionCatalog(.init(accountIDs: accountIDs.isEmpty ? nil : accountIDs))) else {
            throw Failure.unexpectedResult
        }
        return result
    }

    /// Performs `request` on the writer. A card comes back as `needsConfirmation` (nothing changed): show it, then
    /// `approve` with what the person kept.
    public func perform(_ request: Request) async throws -> CoreAPIV1.ActionResult {
        try await send(request.wire(approval: nil))
    }

    /// Re-submits `request` with the person's answer to its card: `token` is the card's, `selection` the targets they
    /// kept (nil: all).
    ///
    /// A card the core no longer honours (`needsProposingAgain`: its token is from before the core restarted, or past
    /// its 10 minutes, or was already spent) is proposed again, once: the answer is then a fresh card to show (or the
    /// policy's verdict as it stands now), never a denial to show as an error.
    public func approve(_ request: Request, token: String, selection: [String]? = nil) async throws -> CoreAPIV1.ActionResult {
        let answer = try await send(request.wire(approval: .init(confirmationToken: token, selection: selection)))
        guard answer.needsProposingAgain else { return answer }
        return try await perform(request)
    }

    private func send(_ perform: CoreAPIV1.PerformAction) async throws -> CoreAPIV1.ActionResult {
        guard case .actionResult(let result) = try await submitRequest(.performAction(perform)) else {
            throw Failure.unexpectedResult
        }
        return result
    }
}

public extension CoreAPIV1.ActionResult {
    /// The card's token when the core asks a person first.
    var pendingConfirmation: (card: CoreAPIV1.ActionCard, token: String)? {
        guard status == .needsConfirmation, let card, let confirmationToken else { return nil }
        return (card, confirmationToken)
    }

    /// The core refused a card's token (confirmation_invalid, confirmation_expired): the action has to be proposed
    /// again for a new card, which `CoreMailActions.approve` does.
    var needsProposingAgain: Bool {
        status == .denied && (reason == "confirmation_invalid" || reason == "confirmation_expired")
    }

    /// The targets that changed or are queued to.
    var changedMessageIDs: [String] {
        targets.filter { $0.outcome == .done || $0.outcome == .queued }.map(\.id)
    }
}
