import Foundation
import ParleyCore
import PlainpostAI
import PlainpostCore
import PlainpostProtocolTypes

/// Builds the system prompt; `alias` gives the short ID the model knows a real ID by.
public typealias AgentSystemPrompt = @Sendable (_ alias: (String) -> String) -> String

/// Builds the message of data that follows the system prompt: text other people wrote (a
/// conversation's subject, a list's senders), kept out of the system prompt so it carries no
/// instruction weight. Nil when there is none. It starts with `AgentConversation.contextOpening`.
public typealias AgentContextMessage = @Sendable (_ alias: (String) -> String) -> String?

/// A turn that failed: the card to show for it, whether trying again may work, and whether
/// the turn had already run tools. Those calls and their results stay in the history, so
/// another try should carry on from them rather than ask the question again.
public struct AgentTurnFailure: Sendable, Equatable {
    public var error: ParleyError
    public var isTransient: Bool
    public var ranTools: Bool
    public init(error: ParleyError, isTransient: Bool, ranTools: Bool = false) {
        self.error = error; self.isTransient = isTransient; self.ranTools = ranTools
    }
}

/// The undo offers of one chat. A chat can go through several model conversations (another
/// provider, a retry, a reply carried on after the app was away): they share one registry,
/// so an offer stays good until it is used or expires, whichever conversation made it.
///
/// An offer names an entry of the app's undo stack; the chat's host undoes it there, as the
/// person who pressed Undo (agent-actions design, O2 A).
public actor AgentUndoRegistry {
    private var offers: [String: AgentUndo] = [:]
    private let now: @Sendable () -> Date

    public init(now: @escaping @Sendable () -> Date = Date.init) { self.now = now }

    /// Keeps `undo` until its entry expires and returns the offer to show.
    public func offer(_ undo: AgentUndo) -> ParleyUndo {
        let current = now()
        offers = offers.filter { $0.value.expiresAt >= current }
        let id = "undo-\(UUID().uuidString)"
        offers[id] = undo
        return ParleyUndo(id: id, label: undo.label, expiresAt: undo.expiresAt)
    }

    /// Takes an offer once: the stack entry to undo, or nil when it was already used, has expired, or never existed.
    public func take(_ id: String) -> AgentUndo? {
        guard let offered = offers.removeValue(forKey: id), now() <= offered.expiresAt else { return nil }
        return offered
    }
}

/// One chat with the agent. Runs every tool call through the same checks, keeps the history
/// and the IDs tools have shown, and reports progress as Parley events. The model sees short
/// aliases (`m1`, `m2`, …) in place of real IDs; tools only ever see real IDs.
public actor AgentConversation {
    private let model: any AgentModel
    private let tools: [String: any AgentTool]
    private var systemPrompt: AgentSystemPrompt
    private var contextMessage: AgentContextMessage?
    private var scope: AgentScope?
    private let maxToolCalls: Int
    private let citations: AgentCitations?
    private let now: @Sendable () -> Date
    /// The account a turn's model requests are for, given the chat's scope; nil when it spans several.
    private let accountScope: (@Sendable (AgentScope?) async -> AccountID?)?
    public private(set) var history: [AgentMessage]

    /// What a context message starts with, so a model that keeps only a window of the history
    /// can still tell it from the conversation.
    public static let contextOpening = "<mail_context>"
    public private(set) var knownIDs: Set<String>
    /// The alias of every known ID, kept with a saved chat so its history still reads right.
    public private(set) var aliases: AgentIDAliases
    /// What a saved chat keeps to carry on later: the history, the known IDs and their aliases, read together.
    public var savedState: (history: [AgentMessage], knownIDs: Set<String>, aliases: AgentIDAliases) { (history, knownIDs, aliases) }
    private let undos: AgentUndoRegistry
    /// The chat has read text other people wrote: a result of a tool that `readsUntrusted`, or an output marked
    /// `untrusted`. It never clears, since that text stays in the history the model reads; every later call carries
    /// it to the core's policy (agent-actions design, section 4.3).
    public private(set) var isTainted = false
    /// The turn's run: what its model requests record, and the actor every action it proposes is Ask Mail's in.
    private var runID = ""
    private var toolCallsThisTurn = 0
    /// The tool calls this turn ran and what they returned, kept in history even when the
    /// turn fails or is stopped, so a retry sees what was already done.
    private var ranThisTurn: [AgentMessage] = []
    private var turnNumber = 0

    public init(model: any AgentModel, tools: [any AgentTool], systemPrompt: @escaping AgentSystemPrompt,
                contextMessage: AgentContextMessage? = nil, scope: AgentScope?,
                history: [AgentMessage] = [], knownIDs: Set<String> = [], aliases: AgentIDAliases = AgentIDAliases(),
                maxToolCalls: Int = 50, undos: AgentUndoRegistry? = nil, citations: AgentCitations? = nil,
                accountScope: (@Sendable (AgentScope?) async -> AccountID?)? = nil,
                now: @escaping @Sendable () -> Date = Date.init) {
        self.model = model
        self.accountScope = accountScope
        self.citations = citations
        self.undos = undos ?? AgentUndoRegistry(now: now)
        self.tools = Dictionary(tools.map { ($0.descriptor.name, $0) }, uniquingKeysWith: { first, _ in first })
        self.systemPrompt = systemPrompt; self.contextMessage = contextMessage; self.scope = scope; self.history = history
        self.knownIDs = knownIDs.union(scope?.messageIDs ?? []); self.maxToolCalls = maxToolCalls; self.now = now
        self.aliases = aliases
        // Known IDs saved before aliases existed, then the scope's messages.
        self.aliases.assign(knownIDs.sorted())
        self.aliases.assign((scope?.messageIDs ?? []).sorted())
        // A chat saved before aliases existed still has real IDs in its history.
        self.history = self.aliases.aliased(history)
        self.isTainted = Self.taints(history, tools: self.tools)
    }

    /// Whether `history` holds a result of a tool that reads other people's text: a saved or carried-on chat keeps
    /// its taint.
    private static func taints(_ history: [AgentMessage], tools: [String: any AgentTool]) -> Bool {
        history.contains { message in
            guard case let .tool(_, name, _) = message else { return false }
            return tools[name]?.descriptor.readsUntrusted ?? false
        }
    }

    /// A conversation whose system prompt names no IDs.
    public init(model: any AgentModel, tools: [any AgentTool], systemPrompt: String, scope: AgentScope?,
                history: [AgentMessage] = [], knownIDs: Set<String> = [], aliases: AgentIDAliases = AgentIDAliases(),
                maxToolCalls: Int = 50, undos: AgentUndoRegistry? = nil, citations: AgentCitations? = nil,
                accountScope: (@Sendable (AgentScope?) async -> AccountID?)? = nil,
                now: @escaping @Sendable () -> Date = Date.init) {
        self.init(model: model, tools: tools, systemPrompt: { _ in systemPrompt }, scope: scope, history: history,
                  knownIDs: knownIDs, aliases: aliases, maxToolCalls: maxToolCalls, undos: undos, citations: citations,
                  accountScope: accountScope, now: now)
    }

    /// The alias the model knows `id` by, or nil for an ID this chat hasn't seen.
    public func alias(for id: String) -> String? { aliases.alias(for: id) }

    /// The same conversation with a changed message set (a message arrived, or one left):
    /// later tool calls check against `newScope`, and its messages count as known. A new
    /// `systemPrompt` replaces the one that listed the old messages.
    /// Nil leaves the chat about all mail; the messages it knew stay known.
    public func updateScope(_ newScope: AgentScope?, systemPrompt newPrompt: AgentSystemPrompt? = nil,
                            contextMessage newContext: AgentContextMessage? = nil) {
        scope = newScope
        knownIDs.formUnion(newScope?.messageIDs ?? [])
        aliases.assign((newScope?.messageIDs ?? []).sorted())
        if let newPrompt { systemPrompt = newPrompt }
        if let newContext { contextMessage = newContext }
    }

    /// Carries on from an earlier conversation of the same chat: its history comes first, and
    /// the IDs it showed stay known under the aliases it used. Call it before this
    /// conversation's first turn.
    public func carryOver(history earlier: [AgentMessage], knownIDs earlierIDs: Set<String>,
                          aliases earlierAliases: AgentIDAliases = AgentIDAliases()) {
        history = earlier + history
        knownIDs.formUnion(earlierIDs)
        aliases = aliases.carryingOn(from: earlierAliases)
        aliases.assign(earlierIDs.sorted())
        history = aliases.aliased(history)
        if Self.taints(earlier, tools: tools) { isTainted = true }
    }

    /// Lets the host tidy the history between turns, e.g. drop a message a stopped turn left
    /// unanswered at its end. Never call it while a turn runs.
    @discardableResult
    public func rewriteHistory<Result: Sendable>(_ change: @Sendable (inout [AgentMessage]) -> Result) -> Result {
        change(&history)
    }

    /// Runs one turn. `showsUserMessage` false asks `text` without emitting it, for a turn that
    /// carries on from one whose question the transcript already shows. A host that passes
    /// `onFailure` gets a failed turn there instead of as a `.failed` event, and decides what
    /// to show.
    public func send(_ text: String, showsUserMessage: Bool = true,
                     emit: @escaping @Sendable (ParleyEvent) async -> Void,
                     confirm: @escaping @Sendable (ParleyConfirmation) async -> AgentConfirmationAnswer,
                     onFailure: (@Sendable (AgentTurnFailure) async -> Void)? = nil) async {
        turnNumber += 1
        toolCallsThisTurn = 0
        ranThisTurn = []
        if showsUserMessage { await emit(.userMessage(id: "u\(turnNumber)-\(UUID().uuidString.prefix(8))", text: text)) }
        history.append(.user(text))
        let descriptors = tools.values.map(\.descriptor).sorted { $0.name < $1.name }
        let partial = TurnText(id: "a\(turnNumber)-\(UUID().uuidString.prefix(8))", citations: citations)
        let promptAliases = aliases
        let prompt = systemPrompt { promptAliases.alias(for: $0) ?? $0 }
        // Text other people wrote goes after the system prompt as data, as a user message.
        let context = contextMessage?({ promptAliases.alias(for: $0) ?? $0 }).map { [AgentMessage.user($0)] } ?? []
        // The turn is one agent run: every model request it makes records this run and account, and every action
        // it proposes is Ask Mail's in this run, as is every core request its tools make (a draft saved or sent:
        // CoreRequestActor, TF-14), so the core journals and logs them as Ask Mail's.
        runID = "run-\(UUID().uuidString)"
        let modelContext = ModelCallContext(accountID: await accountScope?(scope), runID: runID)
        let coreActor = CoreRequestActor.askMail(runID: runID)
        do {
            let added = try await CoreRequestActor.$current.withValue(coreActor) {
                try await ModelCallContext.$current.withValue(modelContext) { try await model.respond(
                messages: [.system(prompt)] + context + history,
                tools: descriptors,
                onText: { [weak self] chunk in
                    // Stopped (or replied to over a card): nothing more is said.
                    guard !Task.isCancelled else { return }
                    let aliases = await self?.aliases ?? AgentIDAliases()
                    if let piece = await partial.add(chunk, aliases: aliases) { await emit(.textDelta(id: piece.id, text: piece.text)) }
                },
                executeTool: { [weak self] call in
                    guard let self else { return Self.chatClosed.json.compactString }
                    // Text held back (a citation still being written) goes above this tool’s row.
                    if let piece = await partial.flush(aliases: await self.aliases) { await emit(.textDelta(id: piece.id, text: piece.text)) }
                    // Text after a tool row starts below it; a call that showed no row splits nothing.
                    let result = await self.execute(call, emit: { event in
                        if case .toolStarted = event { await partial.toolRan() }
                        await emit(event)
                    }, confirm: confirm)
                    await self.recordRan(call, result: result)
                    return result
                }
            ) }
            }
            // Stopped as the reply ended: what ran is kept, as when stopped mid-reply.
            try Task.checkCancellation()
            // A model that stopped on a tool result without a word never answered: that turn
            // fails, with Retry, instead of ending in silence. (An answer may end on a quiet
            // call, such as follow-ups, after its text.)
            if case .tool? = added.last, !added.contains(where: Self.saysSomething) { throw AgentModelError.emptyReply }
            if let piece = await partial.flush(aliases: aliases) { await emit(.textDelta(id: piece.id, text: piece.text)) }
            // The messages the reply cited, listed under it.
            let cited = await partial.citedIDs
            if let citations, !cited.isEmpty, let sources = await citations.sources(cited) { await emit(.block(sources)) }
            history.append(contentsOf: added)
            await emit(.turnFinished)
        } catch is CancellationError {
            history.append(contentsOf: ranThisTurn)
            if let piece = await partial.flush(aliases: aliases) { await emit(.textDelta(id: piece.id, text: piece.text)) }
            let text = await partial.text
            if !text.isEmpty { history.append(.assistant(text: text, toolCalls: [])) }
            await emit(.turnFinished)
        } catch {
            history.append(contentsOf: ranThisTurn)
            if Task.isCancelled { await emit(.turnFinished); return }
            let failure = AgentTurnFailure(error: Self.parleyError(for: error), isTransient: Self.isTransient(error),
                                           ranTools: !ranThisTurn.isEmpty)
            if let onFailure { await onFailure(failure) } else { await emit(.failed(failure.error)) }
        }
    }

    private static func saysSomething(_ message: AgentMessage) -> Bool {
        if case let .assistant(text, _) = message { !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty } else { false }
    }

    /// Whether the same request may work on another try with nothing changed: the network
    /// dropped or timed out, or the provider failed upstream.
    public static func isTransient(_ error: Error) -> Bool {
        guard let failure = (error as? RemoteAIError)?.failure else { return false }
        return failure == .unreachable || failure == .upstreamFailed
    }

    /// Each call as its own call-and-result pair, so a failed turn's history stays well formed.
    private func recordRan(_ call: AgentToolCall, result: String) {
        ranThisTurn.append(.assistant(text: "", toolCalls: [call]))
        ranThisTurn.append(.tool(callID: call.id, name: call.name, content: result))
    }

    /// What the model reads when the user wrote instead of answering a card.
    static let repliedInstead = "Nothing was changed: instead of approving, the user wrote a message, which comes next. "
        + "Follow it: if it corrects this change, propose the corrected change again."

    /// The approval `answer` gives `card`, or nil when nothing may run: declined, or a review
    /// selection that is empty or names a message the card didn't propose.
    static func approval(_ answer: AgentConfirmationAnswer, of card: ParleyConfirmation) -> AgentApproval? {
        guard case let .approved(selection) = answer else { return nil }
        guard let selection, let reviewed = card.reviewMessageIDs else { return .asProposed }
        var proposed: [String] = []
        for id in reviewed where !proposed.contains(id) { proposed.append(id) }
        let ticked = Set(selection)
        guard !ticked.isEmpty, ticked.isSubset(of: proposed) else { return nil }
        return .narrowed(selected: proposed.filter(ticked.contains), proposed: proposed)
    }

    /// Runs one model tool call and returns what the model reads back: the result or error with
    /// every known ID shown as its alias, within the result budget.
    func execute(_ call: AgentToolCall, emit: @escaping @Sendable (ParleyEvent) async -> Void,
                 confirm: @escaping @Sendable (ParleyConfirmation) async -> AgentConfirmationAnswer) async -> String {
        let result = await run(call, emit: emit, confirm: confirm)
        return Self.budgeted(aliases.aliased(result))
    }

    private func run(_ call: AgentToolCall, emit: @escaping @Sendable (ParleyEvent) async -> Void,
                     confirm: @escaping @Sendable (ParleyConfirmation) async -> AgentConfirmationAnswer) async -> AgentJSON {
        // Stopped: nothing more runs, whatever the tool does.
        guard !Task.isCancelled else { return Self.stopped }
        guard let tool = tools[call.name] else {
            return withHint(AgentToolError(code: "unknown_tool", message: "No tool named \(call.name)."), for: nil).json
        }
        let descriptor = tool.descriptor
        // A quiet tool (suggest_followups) shows no step and doesn't use up the turn's calls.
        if descriptor.showsStep {
            toolCallsThisTurn += 1
            guard toolCallsThisTurn <= maxToolCalls else {
                return withHint(AgentToolError(code: "tool_limit", message: "Tool limit reached for this turn. Answer with what you have."), for: tool).json
            }
        }
        let showsStep = descriptor.showsStep
        let step: @Sendable (ParleyEvent) async -> Void = { event in
            if showsStep { await emit(event) }
        }
        // The row's own ID: models repeat call IDs across turns (OpenRouter's fallback is call_0).
        let rowID = "tool-\(UUID().uuidString)"
        await step(.toolStarted(ParleyToolCall(id: rowID, name: call.name, title: descriptor.title, argumentsJSON: call.argumentsJSON,
                                               systemImage: descriptor.systemImage, doneTitle: descriptor.doneTitle,
                                               failedTitle: descriptor.failedTitle)))
        var arguments: AgentJSON
        do {
            arguments = aliases.resolved(try AgentJSON.parse(call.argumentsJSON))
        } catch {
            let failure = withHint(AgentToolError.invalidArguments("Arguments must be a JSON object."), for: tool)
            await step(.toolFinished(id: rowID, state: .failed(message: failure.message)))
            return failure.json
        }
        let context = AgentToolContext(knownIDs: knownIDs, scope: scope, runID: runID, tainted: isTainted)
        var review: [String: AgentJSON] = [:]
        do {
            var next = try await tool.start(arguments, context: context)
            var cards = 0
            var output: AgentToolOutput
            asking: while true {
                switch next {
                case let .finished(finished):
                    output = finished
                    break asking
                case let .confirm(card, resume):
                    // A card the core proposed again (its token went stale) is shown again, a few times at most.
                    cards += 1
                    guard cards <= Self.maxCards else {
                        throw AgentToolError.failed("The change couldn't be confirmed. Ask again to make it.")
                    }
                    await emit(.confirmationRequested(card))
                    let answer = await confirm(card)
                    let approval = Self.approval(answer, of: card)
                    await emit(.confirmationResolved(id: card.id, approved: approval != nil))
                    guard let approval else {
                        await step(.toolFinished(id: rowID, state: .cancelled(message: "Cancelled")))
                        return ["cancelled": true, "message": .string(answer == .replied ? Self.repliedInstead : "The user declined.")]
                    }
                    if case let .narrowed(selected, proposed) = approval {
                        // Only the messages left ticked change; the model hears which were left out.
                        review = ["approved_count": .number(Double(selected.count)), "proposed_count": .number(Double(proposed.count)),
                                  "left_out": .array(proposed.filter { !selected.contains($0) }.map(AgentJSON.string))]
                    }
                    next = try await resume(approval)
                }
            }
            if !review.isEmpty, case var .object(content) = output.content {
                content.merge(review) { $1 }
                output.content = .object(content)
            }
            // Text other people wrote is in the history now: every later call is tainted.
            if descriptor.readsUntrusted || output.untrusted { isTainted = true }
            knownIDs.formUnion(output.introducedIDs)
            aliases.assign(output.introducedIDs)
            await step(.toolFinished(id: rowID, state: .succeeded(summary: output.summary, detail: output.detail)))
            if let detailBlock = output.detailBlock { await step(.toolDetail(id: rowID, block: detailBlock)) }
            for block in output.blocks { await emit(.block(block)) }
            if let undo = output.undo {
                await emit(.undoOffered(await undos.offer(undo)))
            }
            return output.content
        } catch let error as AgentToolError {
            let failure = withHint(error, for: tool)
            await step(.toolFinished(id: rowID, state: .failed(message: aliases.aliased(failure.message))))
            return failure.json
        } catch {
            if Self.isCancellation(error) {
                await step(.toolFinished(id: rowID, state: .cancelled(message: "Stopped")))
                return Self.stopped
            }
            let message = Self.parleyError(for: error).title
            await step(.toolFinished(id: rowID, state: .failed(message: message)))
            return withHint(AgentToolError.failed(message), for: tool).json
        }
    }

    /// `error` with a hint telling the model how to recover, unless the tool gave its own.
    private func withHint(_ error: AgentToolError, for tool: (any AgentTool)?) -> AgentToolError {
        guard error.hint == nil else { return error }
        var error = error
        switch error.code {
        case "unknown_id":
            let recent = aliases.recent(10)
            error.hint = recent.isEmpty
                ? "Search again and use an ID it returns."
                : "Use one of these IDs or search again: \(recent.joined(separator: ", "))."
        case "out_of_scope": error.hint = "Only messages in this conversation can be used here."
        case "read_only": error.hint = "You can't change mail right now. Tell the user."
        case "invalid_arguments": error.hint = Self.argumentShape(tool?.descriptor.parameters)
        case "unknown_tool": error.hint = "Use one of these tools: \(tools.keys.sorted().joined(separator: ", "))."
        case "tool_limit": error.hint = "Answer the user now with what you have."
        default: error.hint = "Tell the user what went wrong, or try another way."
        }
        return error
    }

    /// The arguments a tool takes, from its JSON Schema, e.g.
    /// "Send a JSON object: message_ids (array of strings, required), title (string)."
    static func argumentShape(_ parameters: AgentJSON?) -> String {
        let properties = parameters?["properties"]?.object ?? [:]
        guard !properties.isEmpty else { return "Send a JSON object." }
        let required = Set((parameters?["required"]?.array ?? []).compactMap(\.string))
        func kind(_ schema: AgentJSON?) -> String {
            let type = schema?["type"]?.string ?? "value"
            guard type == "array" else { return type }
            let item = schema?["items"]?["type"]?.string ?? "value"
            return "array of \(item)s"
        }
        let fields = properties.keys.sorted().map { key in
            "\(key) (\(kind(properties[key]))\(required.contains(key) ? ", required" : ""))"
        }
        return "Send a JSON object: \(fields.joined(separator: ", "))."
    }

    static let chatClosed = AgentToolError(code: "failed", message: "Chat closed",
                                           hint: "The user closed the chat. Stop calling tools.")
    static let stopped: AgentJSON = ["cancelled": true, "message": "Stopped by the user."]
    /// The most cards one call shows: the first, and the core's fresh ones for a token that went stale meanwhile.
    static let maxCards = 3

    /// Takes an offered undo once: the undo stack's entry for the host to undo as the person, or nil when it was
    /// already used, has expired, or never existed.
    public func takeUndo(_ undoID: String) async -> AgentUndo? {
        await undos.take(undoID)
    }

    /// A tool that failed because the user tapped Stop, not because something broke.
    static func isCancellation(_ error: Error) -> Bool {
        error is CancellationError || (error as? URLError)?.code == .cancelled || Task.isCancelled
    }

    static func budgeted(_ content: AgentJSON, limit: Int = 8_000) -> String {
        let text = content.compactString
        guard text.count > limit else { return text }
        return AgentJSON.object(["truncated": true, "partial": .string(String(text.prefix(limit)))]).compactString
    }

    public static func parleyError(for error: Error) -> ParleyError {
        let id = "error-\(UUID().uuidString.prefix(8))"
        switch error {
        case let error as RemoteAIError:
            let failure = error.failure
            let actions = failure.isPermanent
                ? [ParleyAction(id: "settings", title: "Open AI settings"), ParleyAction(id: "retry", title: "Retry")]
                : [ParleyAction(id: "retry", title: "Retry")]
            return ParleyError(id: id, title: error.failureMessage, detail: "", actions: actions)
        case AgentModelError.emptyReply:
            return ParleyError(id: id, title: AIProviderFailure.emptyReply.message, detail: "",
                               actions: [ParleyAction(id: "retry", title: "Retry")])
        case AgentModelError.toolsUnsupported(let model):
            return ParleyError(id: id, title: "This model can’t use tools",
                               detail: "“\(model)” can’t search or act on mail. Choose a tool-capable model.",
                               actions: [ParleyAction(id: "settings", title: "Choose model")])
        case AgentModelError.contextTooLong:
            return ParleyError(id: id, title: "This chat is too long for the model", detail: "Start a new chat to continue.",
                               actions: [ParleyAction(id: "new-chat", title: "New chat")])
        case let error as AIProviderError where error == .guardrailViolation:
            return ParleyError(id: id, title: "The model declined this request", detail: "Try rephrasing it.",
                               actions: [ParleyAction(id: "retry", title: "Retry")])
        default:
            return ParleyError(id: id, title: "Something went wrong", detail: "",
                               actions: [ParleyAction(id: "retry", title: "Retry")])
        }
    }
}

/// The turn's text so far, and which assistant segment each piece belongs to: text after a
/// tool call starts a new segment, so it shows below that tool's row instead of above it.
/// With citations, the messages the text mentions show as numbered citations.
private actor TurnText {
    private(set) var text = ""
    private let id: String
    private var segment = 0
    private var toolRanSinceText = false
    private var citing: CitingText?

    init(id: String, citations: AgentCitations?) {
        self.id = id
        citing = citations.map(CitingText.init)
    }

    /// The part of `chunk` to show now and the segment it belongs to; nil when all of it is held back.
    func add(_ chunk: String, aliases: AgentIDAliases) -> (id: String, text: String)? {
        show(citing?.add(chunk, resolve: { aliases.id(for: $0) }) ?? chunk)
    }

    /// What was held back and turned out to be text, to show now.
    func flush(aliases: AgentIDAliases) -> (id: String, text: String)? {
        guard var citing else { return nil }
        let cited = citing.flush(resolve: { aliases.id(for: $0) })
        self.citing = citing
        return show(cited)
    }

    /// The messages this turn's text cited, in number order.
    var citedIDs: [String] { citing?.citedIDs ?? [] }

    func toolRan() { toolRanSinceText = true }

    private func show(_ visible: String) -> (id: String, text: String)? {
        guard !visible.isEmpty else { return nil }
        text += visible
        if toolRanSinceText { segment += 1; toolRanSinceText = false }
        return (segment == 0 ? id : "\(id)-\(segment)", visible)
    }
}
