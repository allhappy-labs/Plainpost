import ParleyCore
@testable import PlainpostAgent
import XCTest

private let longA = "msg_rfc_6ce272510804ebbfc31681d0cc31aec430217fd393c5903fbc096795b1e88833"
private let longB = "msg_rfc_0b9a77e1c4d2f35a6e8b9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b7c8d9e0f"
private let longScope = "msg_rfc_ffff0000aaaa1111bbbb2222cccc3333dddd4444eeee5555ffff6666aaaa7777"

/// Finds two messages with long IDs, as search_mail does.
private struct LongIDSearchTool: AgentTool {
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "search", title: "Searching", description: "", parameters: ["type": "object"])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        AgentToolOutput(content: ["results": [["message_id": .string(longA), "subject": "Order"],
                                              ["message_id": .string(longB), "note": .string("Reply to \(longA)")]]],
                        summary: "2 results", introducedIDs: [longA, longB])
    }
}

/// Records the IDs it was given and requires each to be known, as show_messages does.
private actor SeenIDs { var ids: [String] = []; func add(_ more: [String]) { ids += more } }
private struct ShowTool: AgentTool {
    let seen: SeenIDs
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "show", title: "Showing", description: "",
                            parameters: ["type": "object", "properties": ["message_ids": ["type": "array", "items": ["type": "string"]],
                                                                          "title": ["type": "string"]],
                                         "required": ["message_ids"]])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        guard let ids = arguments["message_ids"]?.array?.compactMap(\.string) else {
            throw AgentToolError.invalidArguments("message_ids is required.")
        }
        try context.requireKnown(ids)
        await seen.add(ids)
        return AgentToolOutput(content: ["shown": .array(ids.map(AgentJSON.string))], summary: "\(ids.count) shown")
    }
}

/// Plays fixed steps and keeps every message list it was sent.
private actor PromptLog { var system: [String] = []; func add(_ text: String) { system.append(text) } }
private struct PromptRecordingModel: AgentModel {
    let log: PromptLog
    let steps: [ScriptedModel.Step]
    var displayName: String { "Recording" }
    func respond(messages: [AgentMessage], tools: [AgentToolDescriptor], onText: @escaping @Sendable (String) async -> Void,
                 executeTool: @escaping @Sendable (AgentToolCall) async -> String) async throws -> [AgentMessage] {
        if case let .system(text)? = messages.first { await log.add(text) }
        return try await ScriptedModel(steps: steps).respond(messages: messages, tools: tools, onText: onText, executeTool: executeTool)
    }
}

final class AgentIDAliasTests: XCTestCase {
    private func toolResults(_ conversation: AgentConversation) async -> [String: String] {
        var results: [String: String] = [:]
        for case let .tool(id, _, content) in await conversation.history { results[id] = content }
        return results
    }

    /// The model reads `m1`/`m2` and writes them back; the tool gets the real IDs.
    func testTheModelSeesAliasesAndToolsSeeRealIDs() async {
        let seen = SeenIDs()
        let conversation = AgentConversation(
            model: ScriptedModel(steps: [
                .call([AgentToolCall(id: "c1", name: "search", argumentsJSON: "{}")]),
                .call([AgentToolCall(id: "c2", name: "show", argumentsJSON: #"{"message_ids":["m1","M2 "]}"#)]),
                .say("Here they are."),
            ]),
            tools: [LongIDSearchTool(), ShowTool(seen: seen)], systemPrompt: "S", scope: nil)
        await conversation.send("Find orders", emit: { _ in }, confirm: { _ in true })

        let toolGot = await seen.ids
        XCTAssertEqual(toolGot, [longA, longB])
        let results = await toolResults(conversation)
        XCTAssertEqual(results["c1"], #"{"results":[{"message_id":"m1","subject":"Order"},{"message_id":"m2","note":"Reply to m1"}]}"#)
        XCTAssertEqual(results["c2"], #"{"shown":["m1","m2"]}"#)
        for content in results.values { XCTAssertFalse(content.contains("msg_rfc_"), content) }
        let known = await conversation.knownIDs
        XCTAssertEqual(known, [longA, longB], "known IDs stay the real ones")
    }

    func testARealIDTheModelCopiedStillWorks() async {
        let seen = SeenIDs()
        let conversation = AgentConversation(
            model: ScriptedModel(steps: [
                .call([AgentToolCall(id: "c1", name: "search", argumentsJSON: "{}")]),
                .call([AgentToolCall(id: "c2", name: "show", argumentsJSON: #"{"message_ids":[""# + longB + #""]}"#)]),
            ]),
            tools: [LongIDSearchTool(), ShowTool(seen: seen)], systemPrompt: "S", scope: nil)
        await conversation.send("Go", emit: { _ in }, confirm: { _ in true })
        let toolGot = await seen.ids
        XCTAssertEqual(toolGot, [longB])
    }

    /// A mistyped alias is refused with the bad value named and the known aliases listed.
    func testAMistypedAliasGetsAHintListingTheKnownAliases() async throws {
        let conversation = AgentConversation(
            model: ScriptedModel(steps: [
                .call([AgentToolCall(id: "c1", name: "search", argumentsJSON: "{}")]),
                .call([AgentToolCall(id: "c2", name: "show", argumentsJSON: #"{"message_ids":["m7"]}"#)]),
            ]),
            tools: [LongIDSearchTool(), ShowTool(seen: SeenIDs())], systemPrompt: "S", scope: nil)
        await conversation.send("Go", emit: { _ in }, confirm: { _ in true })
        let results = await toolResults(conversation)
        let result = try XCTUnwrap(results["c2"])
        let error = try AgentJSON.parse(result)
        XCTAssertEqual(error["error"], "unknown_id")
        XCTAssertTrue(error["message"]?.string?.contains("m7") == true, result)
        XCTAssertEqual(error["hint"], "Use one of these IDs or search again: m2, m1.")
    }

    func testEveryToolErrorCarriesARecoveryHint() async throws {
        let readOnly = FailingTool(error: AgentToolError(code: "read_only", message: "This mailbox is read-only right now."))
        let outside = FailingTool(name: "outside", error: .outOfScope([longA]))
        let conversation = AgentConversation(
            model: ScriptedModel(steps: [
                .call([AgentToolCall(id: "c1", name: "search", argumentsJSON: "{}"),
                       AgentToolCall(id: "c2", name: "nope", argumentsJSON: "{}"),
                       AgentToolCall(id: "c3", name: "show", argumentsJSON: "{oops"),
                       AgentToolCall(id: "c4", name: "show", argumentsJSON: #"{"message_ids":"m1"}"#),
                       AgentToolCall(id: "c5", name: "fail", argumentsJSON: "{}"),
                       AgentToolCall(id: "c6", name: "outside", argumentsJSON: "{}")]),
            ]),
            tools: [LongIDSearchTool(), ShowTool(seen: SeenIDs()), readOnly, outside], systemPrompt: "S", scope: nil)
        await conversation.send("Go", emit: { _ in }, confirm: { _ in true })
        let results = await toolResults(conversation)
        func hint(_ id: String) throws -> String { try XCTUnwrap(AgentJSON.parse(results[id] ?? "")["hint"]?.string, "\(id): \(results[id] ?? "")") }
        XCTAssertEqual(try hint("c2"), "Use one of these tools: fail, outside, search, show.")
        XCTAssertEqual(try hint("c3"), "Send a JSON object: message_ids (array of strings, required), title (string).")
        XCTAssertEqual(try hint("c4"), "Send a JSON object: message_ids (array of strings, required), title (string).")
        XCTAssertEqual(try hint("c5"), "You can't change mail right now. Tell the user.")
        XCTAssertEqual(try hint("c6"), "Only messages in this conversation can be used here.")
        XCTAssertTrue(results["c6"]?.contains("m1") == true && results["c6"]?.contains("msg_rfc_") == false, results["c6"] ?? "")
    }

    /// The scope's messages get aliases the system prompt lists, before any tool runs.
    func testTheSystemPromptListsScopeAliases() async throws {
        let log = PromptLog()
        let scope = AgentScope(key: "k", title: "T", messageIDs: [longScope])
        let conversation = AgentConversation(model: PromptRecordingModel(log: log, steps: [.say("ok")]), tools: [],
                                             systemPrompt: { alias in "Scope: \(alias(longScope))" }, scope: scope)
        await conversation.send("Hi", emit: { _ in }, confirm: { _ in true })
        let prompts = await log.system
        XCTAssertEqual(prompts, ["Scope: m1"])
    }

    /// A reopened or carried-on chat keeps the aliases its history used; this conversation's own
    /// scope IDs get aliases that don't clash with them.
    func testAliasesPersistThroughSavedStateAndCarryOver() async throws {
        let first = AgentConversation(
            model: ScriptedModel(steps: [.call([AgentToolCall(id: "c1", name: "search", argumentsJSON: "{}")])]),
            tools: [LongIDSearchTool()], systemPrompt: "S", scope: nil)
        await first.send("Go", emit: { _ in }, confirm: { _ in true })
        let saved = await first.savedState
        XCTAssertEqual(saved.aliases.alias(for: longA), "m1")
        XCTAssertEqual(saved.aliases.alias(for: longB), "m2")

        // Saved to disk and decoded again.
        let decoded = try JSONDecoder().decode(AgentIDAliases.self, from: JSONEncoder().encode(saved.aliases))
        XCTAssertEqual(decoded, saved.aliases)

        // Reopened: same aliases.
        let seen = SeenIDs()
        let reopened = AgentConversation(
            model: ScriptedModel(steps: [.call([AgentToolCall(id: "c2", name: "show", argumentsJSON: #"{"message_ids":["m2"]}"#)])]),
            tools: [ShowTool(seen: seen)], systemPrompt: "S", scope: nil,
            history: saved.history, knownIDs: saved.knownIDs, aliases: decoded)
        await reopened.send("Show the second", emit: { _ in }, confirm: { _ in true })
        let reopenedGot = await seen.ids
        XCTAssertEqual(reopenedGot, [longB])

        // Carried on into a conversation scoped to another message: the earlier aliases win.
        let log = PromptLog()
        let carried = AgentConversation(
            model: PromptRecordingModel(log: log, steps: [.call([AgentToolCall(id: "c3", name: "show", argumentsJSON: #"{"message_ids":["m1","m3"]}"#)])]),
            tools: [ShowTool(seen: seen)], systemPrompt: { alias in "Scope: \(alias(longScope))" },
            scope: AgentScope(key: "k", title: "T", messageIDs: [longScope]))
        await carried.carryOver(history: saved.history, knownIDs: saved.knownIDs, aliases: saved.aliases)
        await carried.send("Show both", emit: { _ in }, confirm: { _ in true })
        let prompts = await log.system
        XCTAssertEqual(prompts, ["Scope: m3"])
        let carriedGot = await seen.ids
        XCTAssertEqual(carriedGot, [longB, longA, longScope])
        let carriedState = await carried.savedState
        XCTAssertEqual(carriedState.aliases.alias(for: longA), "m1")
        XCTAssertEqual(carriedState.aliases.alias(for: longScope), "m3")
    }

    /// A chat saved before aliases existed has long IDs in its history; the model sees them as aliases.
    func testHistorySavedWithRealIDsReachesTheModelAsAliases() async {
        let log = MessageLog()
        let call = AgentToolCall(id: "c0", name: "show", argumentsJSON: #"{"message_ids":[""# + longA + #""]}"#)
        let saved: [AgentMessage] = [
            .user("Find it"),
            .assistant(text: "", toolCalls: [call]),
            .tool(callID: "c0", name: "show", content: #"{"shown":[""# + longA + #""]}"#),
            .assistant(text: "Here.", toolCalls: []),
        ]
        let conversation = AgentConversation(model: MessageRecordingModel(log: log), tools: [], systemPrompt: "S", scope: nil,
                                             history: saved, knownIDs: [longA])
        await conversation.send("Again", emit: { _ in }, confirm: { _ in true })
        let carried = AgentConversation(model: MessageRecordingModel(log: log), tools: [], systemPrompt: "S", scope: nil)
        await carried.carryOver(history: saved, knownIDs: [longA])
        await carried.send("Again", emit: { _ in }, confirm: { _ in true })

        let sent = await log.sent
        XCTAssertEqual(sent.count, 2)
        for messages in sent {
            XCTAssertFalse("\(messages)".contains("msg_rfc_"), "\(messages)")
            XCTAssertTrue(messages.contains(.tool(callID: "c0", name: "show", content: #"{"shown":["m1"]}"#)), "\(messages)")
            XCTAssertTrue(messages.contains(.assistant(text: "", toolCalls: [AgentToolCall(id: "c0", name: "show", argumentsJSON: #"{"message_ids":["m1"]}"#)])))
        }
    }

    /// Only ID arguments are read as aliases: a title or query that happens to say "m1" stays as written.
    func testOnlyIDArgumentsAreResolved() {
        var aliases = AgentIDAliases()
        aliases.assign([longA])
        let resolved = aliases.resolved(["message_ids": ["m1"], "message_id": "m1", "id": "m1", "title": "m1",
                                         "query": "m1", "body": "m1", "subjects": ["m1"]])
        XCTAssertEqual(resolved, ["message_ids": [.string(longA)], "message_id": .string(longA), "id": .string(longA),
                                  "title": "m1", "query": "m1", "body": "m1", "subjects": ["m1"]])
    }

    func testUpdatingTheScopeGivesNewMessagesAliases() async {
        let conversation = AgentConversation(model: ScriptedModel(steps: []), tools: [], systemPrompt: "S",
                                             scope: AgentScope(key: "k", title: "T", messageIDs: [longA]))
        await conversation.updateScope(AgentScope(key: "k", title: "T", messageIDs: [longA, longB]))
        let first = await conversation.alias(for: longA)
        let second = await conversation.alias(for: longB)
        XCTAssertEqual(first, "m1")
        XCTAssertEqual(second, "m2")
    }
}

/// Keeps every message list it is sent, then answers.
private actor MessageLog { var sent: [[AgentMessage]] = []; func add(_ messages: [AgentMessage]) { sent.append(messages) } }
private struct MessageRecordingModel: AgentModel {
    let log: MessageLog
    var displayName: String { "Recording" }
    func respond(messages: [AgentMessage], tools: [AgentToolDescriptor], onText: @escaping @Sendable (String) async -> Void,
                 executeTool: @escaping @Sendable (AgentToolCall) async -> String) async throws -> [AgentMessage] {
        await log.add(messages)
        return [.assistant(text: "ok", toolCalls: [])]
    }
}

/// Always fails with `error`.
private struct FailingTool: AgentTool {
    var name = "fail"
    let error: AgentToolError
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: name, title: "Failing", description: "", parameters: ["type": "object"])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput { throw error }
}
