import ParleyCore
@testable import PlainpostAgent
import PlainpostAI
import PlainpostCore
import XCTest

/// Plays back fixed model turns; each step either says text or calls tools then continues.
struct ScriptedModel: AgentModel {
    enum Step: Sendable { case say(String), call([AgentToolCall]), fail(Error & Sendable), waitForCancel }
    let steps: [Step]
    var displayName: String { "Scripted" }

    func respond(messages: [AgentMessage], tools: [AgentToolDescriptor],
                 onText: @escaping @Sendable (String) async -> Void,
                 executeTool: @escaping @Sendable (AgentToolCall) async -> String) async throws -> [AgentMessage] {
        var added: [AgentMessage] = []
        for step in steps {
            switch step {
            case let .say(text):
                await onText(text); added.append(.assistant(text: text, toolCalls: []))
            case let .call(calls):
                added.append(.assistant(text: "", toolCalls: calls))
                for call in calls { added.append(.tool(callID: call.id, name: call.name, content: await executeTool(call))) }
            case let .fail(error): throw error
            case .waitForCancel:
                await onText("Partial")
                try await Task.sleep(for: .seconds(30))
            }
        }
        return added
    }
}

struct EchoIDsTool: AgentTool {
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "find", title: "Finding", description: "", parameters: ["type": "object"])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        AgentToolOutput(content: ["ids": ["m1", "m2"]], summary: "2 found", introducedIDs: ["m1", "m2"])
    }
}

struct LabelledTool: AgentTool {
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "labelled", title: "Searching mail", doneTitle: "Searched mail", failedTitle: "Couldn't search mail",
                            systemImage: "magnifyingglass", description: "", parameters: ["type": "object"])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        AgentToolOutput(content: [:], summary: "0 results")
    }
}

/// Reads a message and gives its step a details block; `showsStep` false makes it quiet.
struct DetailTool: AgentTool {
    var showsStep = true
    static let block = ParleyBlock(id: "b1", kind: "mail.messages", payload: Data(#"{"rows":[{"id":"real-7"}]}"#.utf8))
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: showsStep ? "read" : "quiet", title: "Reading", description: "", parameters: ["type": "object"], showsStep: showsStep)
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        AgentToolOutput(content: ["body": "Hello"], summary: "Read", detailBlock: Self.block)
    }
}

/// Asks before it runs.
struct AskingTool: AgentTool {
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "ask", title: "Sending", description: "", parameters: ["type": "object"])
    }
    func confirmation(for arguments: AgentJSON, context: AgentToolContext) async -> ParleyConfirmation? {
        ParleyConfirmation(id: "c", title: "Send?", detail: "", approveTitle: "Send", cancelTitle: "Cancel", isDestructive: false)
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        AgentToolOutput(content: [:], summary: "Sent")
    }
}

/// Changes `message_ids` after a review card that lists them; remembers what it ran with.
struct ReviewTool: AgentTool {
    actor Runs { var ids: [[String]] = []; func add(_ ids: [String]) { self.ids.append(ids) } }
    let runs = Runs()
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "archive", title: "Archiving", description: "", parameters: ["type": "object"])
    }
    func confirmation(for arguments: AgentJSON, context: AgentToolContext) async -> ParleyConfirmation? {
        ParleyConfirmation(id: "r", title: "Archive?", detail: "", approveTitle: "Archive", cancelTitle: "Cancel", isDestructive: false,
                           reviewMessageIDs: (arguments["message_ids"]?.array ?? []).compactMap(\.string))
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        await runs.add((arguments["message_ids"]?.array ?? []).compactMap(\.string))
        return AgentToolOutput(content: ["archived": true], summary: "Archived")
    }
}

struct OpenTool: AgentTool {
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "open", title: "Opening", description: "", parameters: ["type": "object"])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        let id = arguments["id"]?.string ?? ""
        try context.requireKnown([id])
        return AgentToolOutput(content: ["opened": .string(id)], summary: "Opened")
    }
}

/// Opens a message that must be known and in scope.
struct ScopedOpenTool: AgentTool {
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "scoped_open", title: "Opening", description: "", parameters: ["type": "object"])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        let id = arguments["id"]?.string ?? ""
        try context.requireKnown([id])
        try context.requireInScope([id])
        return AgentToolOutput(content: ["opened": .string(id)], summary: "Opened")
    }
}

struct SlowTool: AgentTool {
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "slow", title: "Waiting", description: "", parameters: ["type": "object"])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        try await Task.sleep(for: .seconds(30))
        return AgentToolOutput(content: [:], summary: "Done")
    }
}

/// Counts its runs.
actor RunCounter {
    private(set) var runs = 0
    func run() -> Int { runs += 1; return runs }
}

/// Offers its change's undo-stack entry, `entry-<run>`, open for ten minutes from `clock` (for ever without one).
struct UndoableTool: AgentTool {
    let counter: RunCounter
    var clock: TestClock?
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "change", title: "Changing", description: "", parameters: ["type": "object"])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        let run = await counter.run()
        return AgentToolOutput(content: ["changed": true], summary: "Changed",
                               undo: AgentUndo(label: "Changed", entryID: "entry-\(run)",
                                               expiresAt: clock?.now.addingTimeInterval(600) ?? .distantFuture))
    }
}

/// A clock the test moves forward.
final class TestClock: @unchecked Sendable {
    private let lock = NSLock()
    private var current = Date(timeIntervalSince1970: 1_000_000)
    var now: Date { lock.withLock { current } }
    func advance(_ seconds: TimeInterval) { lock.withLock { current += seconds } }
}

actor EventLog {
    private(set) var events: [ParleyEvent] = []
    func add(_ event: ParleyEvent) { events.append(event) }
    /// Polls until an event matches, for up to about two seconds.
    func waitFor(_ matches: @Sendable (ParleyEvent) -> Bool) async -> Bool {
        for _ in 0..<200 {
            if events.contains(where: matches) { return true }
            try? await Task.sleep(for: .milliseconds(10))
        }
        return false
    }
    var transcript: ParleyTranscript { var t = ParleyTranscript(); events.forEach { t.apply($0) }; return t }
}

final class AgentConversationTests: XCTestCase {
    private func run(_ model: ScriptedModel, tools: [any AgentTool] = [EchoIDsTool(), OpenTool()], text: String = "Hey") async -> (EventLog, AgentConversation) {
        let log = EventLog()
        let conversation = AgentConversation(model: model, tools: tools, systemPrompt: "S", scope: nil)
        await conversation.send(text, emit: { await log.add($0) }, confirm: { _ in true })
        return (log, conversation)
    }

    func testUpdatingTheScopeAdmitsItsNewMessages() async {
        let conversation = AgentConversation(model: ScriptedModel(steps: []), tools: [ScopedOpenTool()], systemPrompt: "S",
                                             scope: AgentScope(key: "k", title: "T", messageIDs: ["m1"]))
        let call = AgentToolCall(id: "c1", name: "scoped_open", argumentsJSON: #"{"id":"m2"}"#)
        let refused = await conversation.execute(call, emit: { _ in }, confirm: { _ in true })
        XCTAssertTrue(refused.contains("unknown_id"), refused)

        await conversation.updateScope(AgentScope(key: "k", title: "T", messageIDs: ["m1", "m2"]))

        let opened = await conversation.execute(call, emit: { _ in }, confirm: { _ in true })
        XCTAssertTrue(opened.contains("m2") && !opened.contains("error"), opened)
        let known = await conversation.knownIDs
        XCTAssertEqual(known, ["m1", "m2"])
    }

    func testGreetingIsAnsweredWithoutTools() async {
        let (log, conversation) = await run(ScriptedModel(steps: [.say("Hi! How can I help with your mail?")]))
        let transcript = await log.transcript
        XCTAssertTrue(transcript.items.contains { if case let .assistant(_, text, false) = $0 { text == "Hi! How can I help with your mail?" } else { false } })
        XCTAssertFalse(transcript.isResponding)
        let history = await conversation.history
        XCTAssertEqual(history.first, .user("Hey"))
    }

    func testToolRowsAndProvenance() async {
        let (log, conversation) = await run(ScriptedModel(steps: [
            .call([AgentToolCall(id: "c1", name: "find", argumentsJSON: "{}")]),
            .call([AgentToolCall(id: "c2", name: "open", argumentsJSON: #"{"id":"m1"}"#),
                   AgentToolCall(id: "c3", name: "open", argumentsJSON: #"{"id":"m9"}"#)]),
            .say("Done"),
        ]))
        let events = await log.events
        // Rows have the conversation's own IDs; find each by what it was called with.
        func row(_ name: String, _ arguments: String) -> String? {
            events.lazy.compactMap { if case let .toolStarted(call) = $0, call.name == name, call.argumentsJSON == arguments { call.id } else { nil } }.first
        }
        let find = row("find", "{}"), openKnown = row("open", #"{"id":"m1"}"#), openUnknown = row("open", #"{"id":"m9"}"#)
        XCTAssertTrue(events.contains(.toolFinished(id: find ?? "", state: .succeeded(summary: "2 found", detail: ""))))
        XCTAssertTrue(events.contains(.toolFinished(id: openKnown ?? "", state: .succeeded(summary: "Opened", detail: ""))))
        XCTAssertTrue(events.contains { if case let .toolFinished(id, .failed) = $0 { id == openUnknown } else { false } })
        let history = await conversation.history
        XCTAssertTrue(history.contains { if case let .tool("c3", _, content) = $0 { content.contains("unknown_id") } else { false } })
        let known = await conversation.knownIDs
        XCTAssertEqual(known, ["m1", "m2"])
    }

    /// Text after a tool round is its own segment below the tool rows, not glued onto the text before.
    func testTextAfterAToolStartsANewSegmentBelowTheToolRows() async {
        let (log, _) = await run(ScriptedModel(steps: [
            .say("Let me check."),
            .call([AgentToolCall(id: "c1", name: "find", argumentsJSON: "{}")]),
            .say("Found two."),
            .say(" Both are new."),
        ]))
        let transcript = await log.transcript
        let shape: [String] = transcript.items.map {
            switch $0 {
            case let .assistant(_, text, _): "text: \(text)"
            case let .tool(call, _): "tool: \(call.name)"
            case .user: "user"
            default: "other"
            }
        }
        XCTAssertEqual(shape, ["user", "text: Let me check.", "tool: find", "text: Found two. Both are new."])
    }

    /// A call that shows no row (an unknown tool) doesn't split the text around it.
    func testTextStaysOneSegmentWhenNoToolRowWasShown() async {
        let (log, _) = await run(ScriptedModel(steps: [
            .say("Let me"),
            .call([AgentToolCall(id: "c1", name: "nope", argumentsJSON: "{}")]),
            .say(" check."),
        ]))
        let texts = await log.transcript.items.compactMap { if case let .assistant(_, text, _) = $0 { text } else { nil } }
        XCTAssertEqual(texts, ["Let me check."])
    }

    /// The row gets the tool's icon and its done and failed titles.
    func testToolRowsCarryTheToolsIconAndTitles() async throws {
        let (log, _) = await run(ScriptedModel(steps: [.call([AgentToolCall(id: "c1", name: "labelled", argumentsJSON: "{}")])]),
                                 tools: [LabelledTool()])
        let started = await log.events.compactMap { if case let .toolStarted(call) = $0 { call } else { nil } }
        let call = try XCTUnwrap(started.first)
        XCTAssertEqual(call.systemImage, "magnifyingglass")
        XCTAssertEqual(call.title, "Searching mail")
        XCTAssertEqual(call.doneTitle, "Searched mail")
        XCTAssertEqual(call.failedTitle, "Couldn't search mail")
    }

    /// A step's details block goes to its row once it worked; the model reads back only the
    /// tool's content. A quiet tool shows no row, so no block either.
    func testADetailBlockReachesTheRowButNotTheModel() async throws {
        let (log, conversation) = await run(ScriptedModel(steps: [
            .call([AgentToolCall(id: "c1", name: "read", argumentsJSON: "{}"), AgentToolCall(id: "c2", name: "quiet", argumentsJSON: "{}")]),
        ]), tools: [DetailTool(), DetailTool(showsStep: false)])
        let events = await log.events
        let rowID = try XCTUnwrap(events.lazy.compactMap { if case let .toolStarted(call) = $0 { call.id } else { nil } }.first)
        let finished = try XCTUnwrap(events.firstIndex(of: .toolFinished(id: rowID, state: .succeeded(summary: "Read", detail: ""))))
        let detail = try XCTUnwrap(events.firstIndex(of: .toolDetail(id: rowID, block: DetailTool.block)))
        XCTAssertLessThan(finished, detail)
        XCTAssertEqual(events.filter { if case .toolDetail = $0 { true } else { false } }.count, 1)
        let transcript = await log.transcript
        XCTAssertTrue(transcript.items.contains { if case let .tool(call, _) = $0 { call.detailBlock == DetailTool.block } else { false } })
        let results = await conversation.history.compactMap { if case let .tool(_, _, content) = $0 { content } else { nil } }
        XCTAssertEqual(results, [#"{"body":"Hello"}"#, #"{"body":"Hello"}"#])
    }

    /// Declining a step reads as cancelled, not as a failure.
    func testADeclinedStepIsCancelledNotFailed() async {
        let log = EventLog()
        let conversation = AgentConversation(model: ScriptedModel(steps: [.call([AgentToolCall(id: "c1", name: "ask", argumentsJSON: "{}")])]),
                                             tools: [AskingTool()], systemPrompt: "S", scope: nil)
        await conversation.send("Go", emit: { await log.add($0) }, confirm: { _ in false })
        let transcript = await log.transcript
        XCTAssertTrue(transcript.items.contains { if case let .tool(call, .cancelled(message)) = $0 { call.name == "ask" && message == "Cancelled" } else { false } })
    }

    /// A card the user wrote over instead of answering runs nothing, and the model hears that
    /// the next message says what to do instead.
    func testACardRepliedToRunsNothingAndSaysSo() async {
        let log = EventLog()
        let conversation = AgentConversation(model: ScriptedModel(steps: [.call([AgentToolCall(id: "c1", name: "ask", argumentsJSON: "{}")])]),
                                             tools: [AskingTool()], systemPrompt: "S", scope: nil)
        await conversation.send("Go", emit: { await log.add($0) }, confirm: { _ in .replied })
        let transcript = await log.transcript
        XCTAssertTrue(transcript.items.contains { if case .confirmation(_, .cancelled) = $0 { true } else { false } })
        let result = await conversation.history.compactMap { if case let .tool("c1", _, content) = $0 { content } else { nil } }.first
        XCTAssertTrue(result?.contains("instead of approving") ?? false, result ?? "no result")
        XCTAssertTrue(result?.contains(#""cancelled":true"#) ?? false, result ?? "no result")
    }

    func testUnknownToolAndBadArgumentsReturnErrorsToTheModel() async {
        let (_, conversation) = await run(ScriptedModel(steps: [
            .call([AgentToolCall(id: "c1", name: "nope", argumentsJSON: "{}"),
                   AgentToolCall(id: "c2", name: "find", argumentsJSON: "{not json")]),
            .say("Sorry"),
        ]))
        let history = await conversation.history
        XCTAssertTrue(history.contains { if case let .tool("c1", _, c) = $0 { c.contains("unknown_tool") } else { false } })
        XCTAssertTrue(history.contains { if case let .tool("c2", _, c) = $0 { c.contains("invalid_arguments") } else { false } })
    }

    /// A turn may make 50 tool calls, enough to page through a few hundred messages and act on
    /// them; the cap only stops a model that loops.
    func testToolCallCapStopsFurtherTools() async {
        let calls = (1...52).map { AgentToolCall(id: "c\($0)", name: "find", argumentsJSON: "{}") }
        let (_, conversation) = await run(ScriptedModel(steps: [.call(calls), .say("ok")]))
        let history = await conversation.history
        let limited = history.filter { if case let .tool(_, _, c) = $0 { c.contains("tool_limit") } else { false } }
        XCTAssertEqual(limited.count, 2)
    }

    func testProviderErrorBecomesAnErrorCardWithItsReason() async {
        let (log, _) = await run(ScriptedModel(steps: [.fail(RemoteAIError(.openRouter, .requestFailed(status: 401, message: "bad")))]))
        let transcript = await log.transcript
        guard case let .error(error)? = transcript.items.last else { return XCTFail("no error card") }
        XCTAssertEqual(error.title, AIProviderFailure.unauthorized.message(for: .openRouter))
        XCTAssertEqual(error.actions.map(\.id), ["settings", "retry"])
    }

    // MARK: - A host that handles failures itself

    private actor Failures {
        private(set) var all: [AgentTurnFailure] = []
        func add(_ failure: AgentTurnFailure) { all.append(failure) }
    }

    private func failure(from error: Error & Sendable) async -> (AgentTurnFailure?, ParleyTranscript) {
        let log = EventLog()
        let failures = Failures()
        let conversation = AgentConversation(model: ScriptedModel(steps: [.fail(error)]), tools: [], systemPrompt: "S", scope: nil)
        await conversation.send("Go", emit: { await log.add($0) }, confirm: { _ in true }, onFailure: { await failures.add($0) })
        return (await failures.all.first, await log.transcript)
    }

    /// A lost connection or a provider outage may work on another try; a rejected key won't.
    func testAFailureSaysWhetherItIsTransient() async {
        let (unreachable, _) = await failure(from: RemoteAIError(.openRouter, .unreachable))
        XCTAssertEqual(unreachable?.isTransient, true)
        XCTAssertEqual(unreachable?.error.title, AIProviderFailure.unreachable.message(for: .openRouter))
        let (upstream, _) = await failure(from: RemoteAIError(.openRouter, .requestFailed(status: 502, message: "bad gateway")))
        XCTAssertEqual(upstream?.isTransient, true)
        let (unauthorized, _) = await failure(from: RemoteAIError(.openRouter, .requestFailed(status: 401, message: "bad")))
        XCTAssertEqual(unauthorized?.isTransient, false)
        let (declined, _) = await failure(from: AIProviderError.guardrailViolation)
        XCTAssertEqual(declined?.isTransient, false)
    }

    /// A failure after a tool ran says so: the host then carries on instead of asking again.
    func testAFailureSaysWhetherToolsAlreadyRan() async {
        let (none, _) = await failure(from: RemoteAIError(.openRouter, .unreachable))
        XCTAssertEqual(none?.ranTools, false)
        let failures = Failures()
        let call = AgentToolCall(id: "c1", name: "find", argumentsJSON: "{}")
        let conversation = AgentConversation(model: ScriptedModel(steps: [.call([call]), .fail(RemoteAIError(.openRouter, .unreachable))]),
                                             tools: [EchoIDsTool()], systemPrompt: "S", scope: nil)
        await conversation.send("Go", emit: { _ in }, confirm: { _ in true }, onFailure: { await failures.add($0) })
        let ran = await failures.all.first
        XCTAssertEqual(ran?.ranTools, true)
    }

    /// The host that takes failures decides what to show: the conversation adds no error card.
    func testAHandledFailureShowsNoErrorCard() async {
        let (failure, transcript) = await failure(from: RemoteAIError(.openRouter, .unreachable))
        XCTAssertNotNil(failure)
        XCTAssertFalse(transcript.items.contains { if case .error = $0 { true } else { false } })
    }

    /// A turn that carries on from a failed one asks the same question without showing it twice.
    func testATurnCanRunWithoutShowingTheQuestionAgain() async {
        let log = EventLog()
        let conversation = AgentConversation(model: ScriptedModel(steps: [.say("Hi")]), tools: [], systemPrompt: "S", scope: nil)
        await conversation.send("Go", showsUserMessage: false, emit: { await log.add($0) }, confirm: { _ in true })
        let transcript = await log.transcript
        XCTAssertFalse(transcript.items.contains { if case .user = $0 { true } else { false } })
        let history = await conversation.history
        XCTAssertEqual(history.first, .user("Go"), "the model still gets the question")
    }

    func testStopKeepsPartialTextWithoutError() async {
        let log = EventLog()
        let conversation = AgentConversation(model: ScriptedModel(steps: [.waitForCancel]), tools: [], systemPrompt: "S", scope: nil)
        let task = Task { await conversation.send("Go", emit: { await log.add($0) }, confirm: { _ in true }) }
        let sawPartial = await log.waitFor { if case .textDelta(_, "Partial") = $0 { true } else { false } }
        XCTAssertTrue(sawPartial)
        task.cancel()
        await task.value
        let transcript = await log.transcript
        XCTAssertFalse(transcript.isResponding)
        XCTAssertFalse(transcript.items.contains { if case .error = $0 { true } else { false } })
        XCTAssertTrue(transcript.items.contains { if case let .assistant(_, text, false) = $0 { text == "Partial" } else { false } })
    }

    func testStopDuringARunningToolMarksItStopped() async {
        let log = EventLog()
        let model = ScriptedModel(steps: [.call([AgentToolCall(id: "s1", name: "slow", argumentsJSON: "{}")])])
        let conversation = AgentConversation(model: model, tools: [SlowTool()], systemPrompt: "S", scope: nil)
        let task = Task { await conversation.send("Go", emit: { await log.add($0) }, confirm: { _ in true }) }
        let started = await log.waitFor { if case let .toolStarted(call) = $0 { call.name == "slow" } else { false } }
        XCTAssertTrue(started)
        task.cancel()
        await task.value
        let transcript = await log.transcript
        XCTAssertFalse(transcript.isResponding)
        XCTAssertFalse(transcript.items.contains { if case .error = $0 { true } else { false } })
        XCTAssertTrue(transcript.items.contains { if case let .tool(call, .cancelled(message)) = $0 { call.name == "slow" && message == "Stopped" } else { false } })
        let history = await conversation.history
        XCTAssertTrue(history.contains { if case let .tool("s1", _, c) = $0 { c.contains("cancelled") } else { false } })
    }

    // MARK: - A failed or stopped turn keeps what it did

    func testAFailedTurnKeepsTheToolCallsItRan() async {
        let counter = RunCounter()
        let call = AgentToolCall(id: "c1", name: "change", argumentsJSON: "{}")
        let (_, conversation) = await run(ScriptedModel(steps: [.call([call]), .fail(RemoteAIError(.openRouter, .emptyResponse))]),
                                          tools: [UndoableTool(counter: counter)])
        let history = await conversation.history
        XCTAssertEqual(history.first, .user("Hey"))
        XCTAssertTrue(history.contains(.assistant(text: "", toolCalls: [call])), "\(history)")
        XCTAssertTrue(history.contains { if case let .tool("c1", "change", content) = $0 { content.contains("changed") } else { false } })
    }

    func testAStoppedTurnKeepsTheToolCallsItRan() async {
        let counter = RunCounter()
        let log = EventLog()
        let call = AgentToolCall(id: "c1", name: "change", argumentsJSON: "{}")
        let conversation = AgentConversation(model: ScriptedModel(steps: [.call([call]), .waitForCancel]),
                                             tools: [UndoableTool(counter: counter)], systemPrompt: "S", scope: nil)
        let task = Task { await conversation.send("Go", emit: { await log.add($0) }, confirm: { _ in true }) }
        _ = await log.waitFor { if case .textDelta(_, "Partial") = $0 { true } else { false } }
        task.cancel()
        await task.value
        let history = await conversation.history
        XCTAssertTrue(history.contains(.assistant(text: "", toolCalls: [call])), "\(history)")
        XCTAssertTrue(history.contains { if case .tool("c1", _, _) = $0 { true } else { false } })
        XCTAssertEqual(history.last, .assistant(text: "Partial", toolCalls: []))
    }

    /// The next turn's model sees the tool already ran, so a model that skips tools already in
    /// its history runs nothing twice.
    func testTheNextTurnSeesWhatAFailedTurnDid() async {
        let counter = RunCounter()
        let call = AgentToolCall(id: "c1", name: "change", argumentsJSON: "{}")
        let conversation = AgentConversation(model: SkipsDoneToolsModel(call: call), tools: [UndoableTool(counter: counter)],
                                             systemPrompt: "S", scope: nil)
        await conversation.send("Change it", emit: { _ in }, confirm: { _ in true })
        await conversation.send("Change it", emit: { _ in }, confirm: { _ in true })
        let runs = await counter.runs
        XCTAssertEqual(runs, 1)
    }

    // MARK: - Stop

    func testACallAfterStopRunsNothing() async {
        let counter = RunCounter()
        let conversation = AgentConversation(model: ScriptedModel(steps: []), tools: [UndoableTool(counter: counter)],
                                             systemPrompt: "S", scope: nil)
        let task = Task {
            withUnsafeCurrentTask { $0?.cancel() }
            return await conversation.execute(AgentToolCall(id: "c1", name: "change", argumentsJSON: "{}"),
                                              emit: { _ in }, confirm: { _ in true })
        }
        let result = await task.value
        XCTAssertTrue(result.contains("cancelled"), result)
        let runs = await counter.runs
        XCTAssertEqual(runs, 0)
    }

    // MARK: - Undo

    /// An offer lasts as long as its undo-stack entry, and names the entry for the host to undo as the person.
    func testUndoExpiresWithItsEntry() async throws {
        let counter = RunCounter()
        let clock = TestClock()
        let log = EventLog()
        let conversation = AgentConversation(model: ScriptedModel(steps: [.call([AgentToolCall(id: "c1", name: "change", argumentsJSON: "{}")])]),
                                             tools: [UndoableTool(counter: counter, clock: clock)], systemPrompt: "S", scope: nil,
                                             now: { clock.now })
        await conversation.send("Go", emit: { await log.add($0) }, confirm: { _ in true })
        let offered = await log.events.compactMap { if case let .undoOffered(undo) = $0 { undo } else { nil } }
        let undo = try XCTUnwrap(offered.first)
        XCTAssertEqual(undo.expiresAt, clock.now.addingTimeInterval(600))
        clock.advance(601)
        let taken = await conversation.takeUndo(undo.id)
        XCTAssertNil(taken)
    }

    /// A chat's conversations share its undo offers: one made by an earlier conversation is
    /// still good through a later one, once.
    func testAnUndoOutlivesTheConversationThatOfferedIt() async throws {
        let counter = RunCounter()
        let log = EventLog()
        let offers = AgentUndoRegistry()
        let call = AgentToolCall(id: "c1", name: "change", argumentsJSON: "{}")
        let first = AgentConversation(model: ScriptedModel(steps: [.call([call])]), tools: [UndoableTool(counter: counter)],
                                      systemPrompt: "S", scope: nil, undos: offers)
        await first.send("Go", emit: { await log.add($0) }, confirm: { _ in true })
        let offered = await log.events.compactMap { if case let .undoOffered(undo) = $0 { undo } else { nil } }
        let undo = try XCTUnwrap(offered.first)
        let second = AgentConversation(model: ScriptedModel(steps: []), tools: [], systemPrompt: "S", scope: nil, undos: offers)
        let taken = await second.takeUndo(undo.id)
        XCTAssertEqual(taken?.entryID, "entry-1")
        let again = await first.takeUndo(undo.id)
        XCTAssertNil(again, "used once")
    }

    /// Models reuse call IDs (OpenRouter's fallback is call_0 every turn): rows and undos
    /// still get their own IDs, so a later turn never replaces an earlier undo.
    func testRepeatedCallIDsGetTheirOwnRowsAndUndos() async throws {
        let counter = RunCounter()
        let log = EventLog()
        let call = AgentToolCall(id: "call_0", name: "change", argumentsJSON: "{}")
        let conversation = AgentConversation(model: ScriptedModel(steps: [.call([call])]), tools: [UndoableTool(counter: counter)],
                                             systemPrompt: "S", scope: nil)
        await conversation.send("One", emit: { await log.add($0) }, confirm: { _ in true })
        await conversation.send("Two", emit: { await log.add($0) }, confirm: { _ in true })
        let events = await log.events
        let rows = events.compactMap { if case let .toolStarted(call) = $0 { call.id } else { nil } }
        XCTAssertEqual(rows.count, 2)
        XCTAssertEqual(Set(rows).count, 2)
        let undos = events.compactMap { if case let .undoOffered(undo) = $0 { undo.id } else { nil } }
        XCTAssertEqual(Set(undos).count, 2)
        let first = await conversation.takeUndo(undos[0])
        let second = await conversation.takeUndo(undos[1])
        XCTAssertEqual([first?.entryID, second?.entryID], ["entry-1", "entry-2"])
        let history = await conversation.history
        XCTAssertTrue(history.contains { if case .tool("call_0", _, _) = $0 { true } else { false } }, "the model's own ID stays in history")
    }
}

/// Calls `call` unless its result is already in the history, then fails the first turn.
struct SkipsDoneToolsModel: AgentModel {
    let call: AgentToolCall
    var displayName: String { "Skips" }
    func respond(messages: [AgentMessage], tools: [AgentToolDescriptor], onText: @escaping @Sendable (String) async -> Void,
                 executeTool: @escaping @Sendable (AgentToolCall) async -> String) async throws -> [AgentMessage] {
        let done = messages.contains { if case let .tool(id, _, _) = $0 { id == call.id } else { false } }
        guard !done else {
            await onText("Already done.")
            return [.assistant(text: "Already done.", toolCalls: [])]
        }
        _ = await executeTool(call)
        throw RemoteAIError(.openRouter, .emptyResponse)
    }
}

/// Runs without a step row, like suggest_followups.
struct QuietTool: AgentTool {
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "quiet", title: "Suggesting", description: "", parameters: ["type": "object"], showsStep: false)
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        AgentToolOutput(content: ["shown": 2], summary: "2 shown")
    }
}

extension AgentConversationTests {
    /// A quiet tool runs and the model reads its result, but the chat shows no step for it and
    /// the text around it stays one reply.
    func testAQuietToolShowsNoStepAndSplitsNoText() async {
        let (log, conversation) = await run(ScriptedModel(steps: [
            .say("Here you go."),
            .call([AgentToolCall(id: "c1", name: "quiet", argumentsJSON: "{}")]),
            .say(" Anything else?"),
        ]), tools: [QuietTool()])
        let events = await log.events
        XCTAssertFalse(events.contains { if case .toolStarted = $0 { true } else { false } }, "\(events)")
        XCTAssertFalse(events.contains { if case .toolFinished = $0 { true } else { false } }, "\(events)")
        let texts = await log.transcript.items.compactMap { if case let .assistant(_, text, _) = $0 { text } else { nil } }
        XCTAssertEqual(texts, ["Here you go. Anything else?"])
        let history = await conversation.history
        XCTAssertTrue(history.contains { if case let .tool("c1", "quiet", content) = $0 { content == #"{"shown":2}"# } else { false } },
                      "\(history)")
    }

    /// A quiet tool doesn't use up the turn's tool calls: the work before it already did.
    func testAQuietToolIsNotCountedAgainstTheToolLimit() async {
        let log = EventLog()
        let conversation = AgentConversation(model: ScriptedModel(steps: [
            .call([AgentToolCall(id: "c1", name: "find", argumentsJSON: "{}")]),
            .call([AgentToolCall(id: "c2", name: "quiet", argumentsJSON: "{}")]),
        ]), tools: [EchoIDsTool(), QuietTool()], systemPrompt: "S", scope: nil, maxToolCalls: 1)
        await conversation.send("Hey", emit: { await log.add($0) }, confirm: { _ in true })
        let history = await conversation.history
        XCTAssertTrue(history.contains { if case let .tool("c2", "quiet", content) = $0 { !content.contains("tool_limit") } else { false } },
                      "\(history)")
    }

    func testToolsShowTheirStepUnlessTheySayOtherwise() {
        XCTAssertTrue(LabelledTool().descriptor.showsStep)
        XCTAssertFalse(QuietTool().descriptor.showsStep)
    }
}

/// Introduces two messages with long real IDs, so the model knows them as m1 and m2.
struct TwoMessagesTool: AgentTool {
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "find_two", title: "Finding", description: "", parameters: ["type": "object"])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        AgentToolOutput(content: ["ids": ["msg_receipt", "msg_alert"]], summary: "2 found", introducedIDs: ["msg_receipt", "msg_alert"])
    }
}

extension AgentConversationTests {
    private static let testCitations = AgentCitations(
        cite: { number, id in "<\(number):\(id)>" },
        sources: { ids in ParleyBlock(id: "sources", kind: "sources", payload: Data(ids.joined(separator: ",").utf8)) }
    )

    /// The model names messages by alias; the reader gets numbered citations, each message
    /// keeping its number through the reply, and the cited messages listed after it. A mention
    /// split across chunks still becomes one citation; one the chat doesn't know stays as written.
    func testMentionsOfMessagesBecomeNumberedCitationsAndSources() async throws {
        let log = EventLog()
        let conversation = AgentConversation(model: ScriptedModel(steps: [
            .call([AgentToolCall(id: "c1", name: "find_two", argumentsJSON: "{}")]),
            .say("A receipt (m1, m"),
            .say("2) and m"),
            .say("1 again [m2]. Not m9."),
        ]), tools: [TwoMessagesTool()], systemPrompt: "S", scope: nil, citations: Self.testCitations)
        await conversation.send("Hey", emit: { await log.add($0) }, confirm: { _ in true })
        let texts = await log.transcript.items.compactMap { if case let .assistant(_, text, _) = $0 { text } else { nil } }
        XCTAssertEqual(texts, ["A receipt <1:msg_receipt><2:msg_alert> and <1:msg_receipt> again <2:msg_alert>. Not m9."])
        let events = await log.events
        let sources = try XCTUnwrap(events.firstIndex { if case let .block(block) = $0 { block.kind == "sources" } else { false } })
        let finished = try XCTUnwrap(events.firstIndex(of: .turnFinished))
        XCTAssertLessThan(sources, finished)
        if case let .block(block) = events[sources] { XCTAssertEqual(String(decoding: block.payload, as: UTF8.self), "msg_receipt,msg_alert") }
        // The model's own history keeps the aliases it wrote.
        let history = await conversation.history
        XCTAssertTrue(history.contains { if case let .assistant(text, _) = $0 { text.contains("(m1, m") } else { false } })
    }

    /// No citations without mentions, and no sources list either.
    func testAReplyWithoutMentionsListsNoSources() async {
        let log = EventLog()
        let conversation = AgentConversation(model: ScriptedModel(steps: [.say("Hello there, I'm here.")]), tools: [],
                                             systemPrompt: "S", scope: nil, citations: Self.testCitations)
        await conversation.send("Hey", emit: { await log.add($0) }, confirm: { _ in true })
        let texts = await log.transcript.items.compactMap { if case let .assistant(_, text, _) = $0 { text } else { nil } }
        XCTAssertEqual(texts, ["Hello there, I'm here."])
        let blocks = await log.events.filter { if case .block = $0 { true } else { false } }
        XCTAssertTrue(blocks.isEmpty)
    }

    /// A chunk that ends on the citation's opening bracket: the bracket waits for the alias,
    /// so the reader sees one citation, not "[" and "]" around it.
    func testABracketThatEndsAChunkBecomesPartOfItsCitation() async {
        let log = EventLog()
        let conversation = AgentConversation(model: ScriptedModel(steps: [
            .call([AgentToolCall(id: "c1", name: "find_two", argumentsJSON: "{}")]),
            .say("Shipped, tracking from the next day ["),
            .say("m1] ["),
            .say("m2]."),
        ]), tools: [TwoMessagesTool()], systemPrompt: "S", scope: nil, citations: Self.testCitations)
        await conversation.send("Hey", emit: { await log.add($0) }, confirm: { _ in true })
        let texts = await log.transcript.items.compactMap { if case let .assistant(_, text, _) = $0 { text } else { nil } }
        XCTAssertEqual(texts, ["Shipped, tracking from the next day <1:msg_receipt> <2:msg_alert>."])
    }

    func testOnlyAMentionThatMayStillGrowIsHeldBack() {
        XCTAssertEqual(AgentCitations.settledLength(of: "See ["), 4)
        XCTAssertEqual(AgentCitations.settledLength(of: "See m1"), 4)
        XCTAssertEqual(AgentCitations.settledLength(of: "See (m1, m2"), 4)
        XCTAssertEqual(AgentCitations.settledLength(of: "See [m"), 4)
        XCTAssertEqual(AgentCitations.settledLength(of: "From them"), 9, "a word ending in m is no mention")
        XCTAssertEqual(AgentCitations.settledLength(of: "See m1 now"), 10)
        XCTAssertEqual(AgentCitations.settledLength(of: "Read (and reply"), 15)
    }

    // MARK: Approving part of a review

    private func review(_ ids: String, answer: AgentConfirmationAnswer) async -> (result: String, ran: [[String]], events: [ParleyEvent]) {
        let tool = ReviewTool()
        let log = EventLog()
        let conversation = AgentConversation(model: ScriptedModel(steps: []), tools: [tool], systemPrompt: "S", scope: nil,
                                             knownIDs: ["m1", "m2", "m3"])
        let call = AgentToolCall(id: "c1", name: "archive", argumentsJSON: #"{"message_ids":\#(ids)}"#)
        let result = await conversation.execute(call, emit: { await log.add($0) }, confirm: { _ in answer })
        return (result, await tool.runs.ids, await log.events)
    }

    func testApprovedSubsetRunsOnlyTheTickedIDs() async throws {
        let (result, ran, _) = await review(#"["m1","m2","m3"]"#, answer: .approved(selection: ["m3", "m1"]))
        XCTAssertEqual(ran, [["m1", "m3"]])
        let json = try AgentJSON.parse(result)
        XCTAssertEqual(json["approved_count"], 2)
        XCTAssertEqual(json["proposed_count"], 3)
        XCTAssertEqual(json["left_out"], ["m2"])
    }

    func testSelectionWithForeignIDRunsNothing() async {
        let (result, ran, events) = await review(#"["m1","m2"]"#, answer: .approved(selection: ["m1", "x9"]))
        XCTAssertEqual(ran, [])
        XCTAssertTrue(result.contains("cancelled"), result)
        XCTAssertTrue(events.contains(.confirmationResolved(id: "r", approved: false)))
    }

    func testEmptySelectionRunsNothing() async {
        let (result, ran, _) = await review(#"["m1","m2"]"#, answer: .approved(selection: []))
        XCTAssertEqual(ran, [])
        XCTAssertTrue(result.contains("cancelled"), result)
    }

    func testDuplicateIDsInProposalCountOnce() async throws {
        let (result, ran, _) = await review(#"["m1","m1","m2"]"#, answer: .approved(selection: ["m1", "m2"]))
        XCTAssertEqual(ran, [["m1", "m2"]])
        let json = try AgentJSON.parse(result)
        XCTAssertEqual(json["proposed_count"], 2)
        XCTAssertEqual(json["left_out"], [])
    }

    func testPlainApprovalKeepsArguments() async throws {
        let (result, ran, events) = await review(#"["m1","m2"]"#, answer: true)
        XCTAssertEqual(ran, [["m1", "m2"]])
        XCTAssertNil(try AgentJSON.parse(result)["approved_count"])
        XCTAssertTrue(events.contains(.confirmationResolved(id: "r", approved: true)))
    }

    /// A model that stops after a tool result, without a word, fails the turn: the chat shows
    /// an error with Retry instead of ending in silence.
    func testATurnThatEndsOnAToolResultFails() async {
        let log = EventLog()
        let conversation = AgentConversation(model: ScriptedModel(steps: [.call([AgentToolCall(id: "c1", name: "find", argumentsJSON: "{}")])]),
                                             tools: [EchoIDsTool()], systemPrompt: "S", scope: nil)
        await conversation.send("Clean up?", emit: { await log.add($0) }, confirm: { _ in true })
        let events = await log.events
        XCTAssertTrue(events.contains { if case .failed = $0 { true } else { false } }, "\(events)")
        XCTAssertFalse(events.contains(.turnFinished))
    }
}
