import Foundation
@testable import PlainpostAgent
import PlainpostAI
import PlainpostCore
import XCTest

/// Server-sent event lines for `events`, each named by its type.
func sseLines(_ events: [[String: Any]]) -> [String] {
    events.flatMap { event -> [String] in
        let data = String(decoding: try! JSONSerialization.data(withJSONObject: event), as: UTF8.self)
        return ["event: \(event["type"] as? String ?? "message")", "data: \(data)", ""]
    }
}

final class AnthropicChatModelTests: XCTestCase {
    override func setUp() { super.setUp(); SSEStub.reset() }

    private func model(_ modelID: String = "claude-opus-5-5") -> AnthropicChatModel {
        let config = URLSessionConfiguration.ephemeral
        config.protocolClasses = [SSEStub.self]
        return AnthropicChatModel(configuration: RemoteAIConfiguration(apiKey: "sk-ant", modelID: modelID),
                                  session: URLSession(configuration: config))
    }

    private let search = AgentToolDescriptor(name: "search_mail", title: "Searching mail", description: "Search.",
                                             parameters: .object(["type": .string("object")]))

    /// A reply that thinks, says a word, then calls two tools in parallel, their inputs
    /// streamed in fragments.
    private static var toolRound: [[String: Any]] { [
        ["type": "message_start", "message": ["id": "msg_1", "role": "assistant", "content": []]],
        ["type": "content_block_start", "index": 0, "content_block": ["type": "thinking", "thinking": ""]],
        ["type": "content_block_delta", "index": 0, "delta": ["type": "thinking_delta", "thinking": "Look it up."]],
        ["type": "content_block_delta", "index": 0, "delta": ["type": "signature_delta", "signature": "SIG1"]],
        ["type": "content_block_stop", "index": 0],
        ["type": "content_block_start", "index": 1, "content_block": ["type": "text", "text": ""]],
        ["type": "content_block_delta", "index": 1, "delta": ["type": "text_delta", "text": "Checking."]],
        ["type": "content_block_stop", "index": 1],
        ["type": "content_block_start", "index": 2, "content_block": ["type": "tool_use", "id": "toolu_a", "name": "search_mail", "input": [:]]],
        ["type": "content_block_delta", "index": 2, "delta": ["type": "input_json_delta", "partial_json": "{\"query\": \"inv"]],
        ["type": "content_block_delta", "index": 2, "delta": ["type": "input_json_delta", "partial_json": "oice\"}"]],
        ["type": "content_block_stop", "index": 2],
        ["type": "content_block_start", "index": 3, "content_block": ["type": "tool_use", "id": "toolu_b", "name": "search_mail", "input": [:]]],
        ["type": "content_block_delta", "index": 3, "delta": ["type": "input_json_delta", "partial_json": "{\"query\":\"receipt\"}"]],
        ["type": "content_block_stop", "index": 3],
        ["type": "message_delta", "delta": ["stop_reason": "tool_use"]],
        ["type": "message_stop"],
    ] }

    private static func answer(_ text: String, stop: String = "end_turn") -> [[String: Any]] {
        [
            ["type": "message_start", "message": ["id": "msg_2", "role": "assistant", "content": []]],
            ["type": "content_block_start", "index": 0, "content_block": ["type": "text", "text": ""]],
            ["type": "content_block_delta", "index": 0, "delta": ["type": "text_delta", "text": text]],
            ["type": "content_block_stop", "index": 0],
            ["type": "message_delta", "delta": ["stop_reason": stop]],
            ["type": "message_stop"],
        ]
    }

    func testToolRoundSendsTheReplyBackUnchangedAndAllResultsInOneMessage() async throws {
        SSEStub.enqueue(status: 200, lines: sseLines(Self.toolRound))
        SSEStub.enqueue(status: 200, lines: sseLines(Self.answer("Two found.")))
        let streamed = TextCollector()

        let added = try await model().respond(
            messages: [.system("You are Ask Mail."), .user("Earlier?"), .assistant(text: "Earlier answer.", toolCalls: []), .user("Find invoices")],
            tools: [search], onText: { await streamed.add($0) },
            executeTool: { call in "{\"hits\":\"\(call.id)\"}" }
        )

        let text = await streamed.text
        XCTAssertEqual(text, "Checking.Two found.")
        XCTAssertEqual(added, [
            .assistant(text: "Checking.", toolCalls: [
                AgentToolCall(id: "toolu_a", name: "search_mail", argumentsJSON: #"{"query":"invoice"}"#),
                AgentToolCall(id: "toolu_b", name: "search_mail", argumentsJSON: #"{"query":"receipt"}"#),
            ]),
            .tool(callID: "toolu_a", name: "search_mail", content: #"{"hits":"toolu_a"}"#),
            .tool(callID: "toolu_b", name: "search_mail", content: #"{"hits":"toolu_b"}"#),
            .assistant(text: "Two found.", toolCalls: []),
        ])

        let first = try SSEStub.requests[0].sseJSONBody()
        XCTAssertEqual(SSEStub.requests[0].url?.absoluteString, "https://api.anthropic.com/v1/messages")
        XCTAssertEqual(SSEStub.requests[0].value(forHTTPHeaderField: "x-api-key"), "sk-ant")
        XCTAssertEqual(SSEStub.requests[0].value(forHTTPHeaderField: "anthropic-version"), "2026-10-21")
        // Prompt caching: a breakpoint closing the system prompt, and automatic caching of the tail.
        let system = try XCTUnwrap(first["system"] as? [[String: Any]])
        XCTAssertEqual(system.first?["text"] as? String, "You are Ask Mail.")
        XCTAssertEqual(system.first?["cache_control"] as? [String: String], ["type": "ephemeral"])
        XCTAssertEqual(first["cache_control"] as? [String: String], ["type": "ephemeral"])
        XCTAssertEqual(first["stream"] as? Bool, true)
        XCTAssertEqual(first["max_tokens"] as? Int, 64_000)
        XCTAssertEqual(first["fallbacks"] as? String, "default")
        XCTAssertEqual(first["tool_choice"] as? [String: String], ["type": "auto"])
        XCTAssertEqual((first["output_config"] as? [String: String])?["effort"], "medium")
        XCTAssertNil(first["temperature"]); XCTAssertNil(first["thinking"])
        let tools = try XCTUnwrap(first["tools"] as? [[String: Any]])
        XCTAssertEqual(tools.first?["name"] as? String, "search_mail")
        XCTAssertNotNil(tools.first?["input_schema"])

        let second = try SSEStub.requests[1].sseJSONBody()
        let firstMessages = try XCTUnwrap(first["messages"] as? [[String: Any]])
        let messages = try XCTUnwrap(second["messages"] as? [[String: Any]])
        // Append-only: the first request's messages are the second's prefix, byte for byte.
        XCTAssertEqual(try Self.canonical(Array(messages.prefix(firstMessages.count))), try Self.canonical(firstMessages))
        XCTAssertEqual(messages.count, firstMessages.count + 2)
        let echoed = try XCTUnwrap(messages[firstMessages.count]["content"] as? [[String: Any]])
        XCTAssertEqual(messages[firstMessages.count]["role"] as? String, "assistant")
        XCTAssertEqual(echoed.map { $0["type"] as? String }, ["thinking", "text", "tool_use", "tool_use"])
        XCTAssertEqual(echoed[0]["thinking"] as? String, "Look it up.")
        XCTAssertEqual(echoed[0]["signature"] as? String, "SIG1")
        XCTAssertEqual(echoed[2]["input"] as? [String: String], ["query": "invoice"])
        let results = try XCTUnwrap(messages.last?["content"] as? [[String: Any]])
        XCTAssertEqual(messages.last?["role"] as? String, "user")
        XCTAssertEqual(results.map { $0["tool_use_id"] as? String }, ["toolu_a", "toolu_b"])
        XCTAssertEqual(results.map { $0["type"] as? String }, ["tool_result", "tool_result"])
    }

    func testOutOfRoundsAddsTheClosingTextToTheToolResultsAndTurnsToolsOff() async throws {
        SSEStub.enqueue(status: 200, lines: sseLines(Self.toolRound))
        SSEStub.enqueue(status: 200, lines: sseLines(Self.answer("Here is what I found.")))
        let config = URLSessionConfiguration.ephemeral
        config.protocolClasses = [SSEStub.self]
        let chatModel = AnthropicChatModel(configuration: RemoteAIConfiguration(apiKey: "k", modelID: "claude-opus-5-5"),
                                           session: URLSession(configuration: config), maxRounds: 1)

        let added = try await chatModel.respond(messages: [.system("S"), .user("Find invoices")], tools: [search],
                                                onText: { _ in }, executeTool: { _ in "r" })

        XCTAssertEqual(added.last, .assistant(text: "Here is what I found.", toolCalls: []))
        XCTAssertEqual(SSEStub.requests.count, 2)
        let first = try SSEStub.requests[0].sseJSONBody()
        let closing = try SSEStub.requests[1].sseJSONBody()
        XCTAssertEqual(closing["tool_choice"] as? [String: String], ["type": "none"])
        XCTAssertNotNil(closing["tools"], "the tools stay declared, so the transcript stays valid")
        XCTAssertEqual(try Self.canonical(closing["system"] as Any), try Self.canonical(first["system"] as Any))
        let firstMessages = try XCTUnwrap(first["messages"] as? [[String: Any]])
        let messages = try XCTUnwrap(closing["messages"] as? [[String: Any]])
        XCTAssertEqual(try Self.canonical(Array(messages.prefix(firstMessages.count))), try Self.canonical(firstMessages))
        XCTAssertEqual(messages.count, firstMessages.count + 2, "assistant reply, then one user message")
        let last = try XCTUnwrap(messages.last?["content"] as? [[String: Any]])
        XCTAssertEqual(last.map { $0["type"] as? String }, ["tool_result", "tool_result", "text"])
        XCTAssertEqual(last.last?["text"] as? String, AgentToolLoop.answerNowPrompt)
    }

    func testEarlierTurnsBecomeAlternatingMessagesWithPairedToolBlocks() {
        let call = AgentToolCall(id: "c1", name: "search_mail", argumentsJSON: #"{"q":"x"}"#)
        let orphan = AgentToolCall(id: "c2", name: "search_mail", argumentsJSON: "{}")
        let messages = AnthropicChatModel.Turn.messages(for: [
            .system("S"), .assistant(text: "stray", toolCalls: []), .user("Q1"),
            .assistant(text: "", toolCalls: [call]), .tool(callID: "c1", name: "search_mail", content: "r"),
            .assistant(text: "A1", toolCalls: [orphan]), .user("Q2"),
        ])
        XCTAssertEqual(messages.map { $0["role"] as? String }, ["user", "assistant", "user", "assistant", "user"])
        let toolUse = (messages[1]["content"] as? [[String: Any]])?.first
        XCTAssertEqual(toolUse?["type"] as? String, "tool_use")
        XCTAssertEqual(toolUse?["input"] as? [String: String], ["q": "x"])
        // The unanswered call is left out; its message keeps its text.
        XCTAssertEqual((messages[3]["content"] as? [[String: Any]])?.map { $0["type"] as? String }, ["text"])
    }

    func testARefusalFailsTheTurnAsFlagged() async {
        SSEStub.enqueue(status: 200, lines: sseLines([
            ["type": "message_start", "message": ["id": "m"]],
            ["type": "message_delta", "delta": ["stop_reason": "refusal", "stop_details": ["type": "refusal", "category": "cyber"]]],
        ]))
        do {
            _ = try await model().respond(messages: [.user("x")], tools: [], onText: { _ in }, executeTool: { _ in "" })
            XCTFail("expected failure")
        } catch {
            XCTAssertEqual((error as? RemoteAIError)?.failure, .flagged)
        }
    }

    func testAToolCallCutOffAtTheTokenLimitNeverRuns() async {
        var events = Array(Self.toolRound.dropLast(2))
        events.append(["type": "message_delta", "delta": ["stop_reason": "max_tokens"]])
        SSEStub.enqueue(status: 200, lines: sseLines(events))
        let ran = TextCollector()
        do {
            _ = try await model().respond(messages: [.user("x")], tools: [search], onText: { _ in },
                                          executeTool: { _ in await ran.add("ran"); return "" })
            XCTFail("expected failure")
        } catch {
            XCTAssertEqual((error as? RemoteAIError)?.reason, .truncatedBeforeAnswer)
        }
        let didRun = await ran.text
        XCTAssertEqual(didRun, "")
    }

    func testOverloadedMidStreamAndHTTPErrorsAreTyped() async {
        SSEStub.enqueue(status: 200, lines: sseLines([
            ["type": "message_start", "message": ["id": "m"]],
            ["type": "error", "error": ["type": "overloaded_error", "message": "Overloaded"]],
        ]))
        SSEStub.enqueue(status: 401, lines: [#"{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}"#])
        SSEStub.enqueue(status: 400, lines: [#"{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 1200000 tokens > 1000000 maximum"}}"#])
        for expected in [AIProviderFailure.upstreamFailed, .unauthorized] {
            do {
                _ = try await model().respond(messages: [.user("x")], tools: [], onText: { _ in }, executeTool: { _ in "" })
                XCTFail("expected failure")
            } catch {
                XCTAssertEqual((error as? RemoteAIError)?.failure, expected)
            }
        }
        do {
            _ = try await model().respond(messages: [.user("x")], tools: [], onText: { _ in }, executeTool: { _ in "" })
            XCTFail("expected failure")
        } catch {
            XCTAssertEqual(error as? AgentModelError, .contextTooLong)
        }
    }

    func testAfterAServerSideFallbackOnlyTheNewModelsCallsRunAndGoBack() async throws {
        SSEStub.enqueue(status: 200, lines: sseLines([
            ["type": "message_start", "message": ["id": "m"]],
            ["type": "content_block_start", "index": 0, "content_block": ["type": "thinking", "thinking": ""]],
            ["type": "content_block_delta", "index": 0, "delta": ["type": "signature_delta", "signature": "OLD"]],
            ["type": "content_block_stop", "index": 0],
            ["type": "content_block_start", "index": 1, "content_block": ["type": "text", "text": ""]],
            ["type": "content_block_delta", "index": 1, "delta": ["type": "text_delta", "text": "Let me "]],
            ["type": "content_block_stop", "index": 1],
            ["type": "content_block_start", "index": 2, "content_block": ["type": "tool_use", "id": "toolu_old", "name": "search_mail", "input": [:]]],
            ["type": "content_block_stop", "index": 2],
            ["type": "content_block_start", "index": 3, "content_block": ["type": "fallback", "from": ["model": "claude-opus-5-5"], "to": ["model": "claude-opus-5"]]],
            ["type": "content_block_stop", "index": 3],
            ["type": "content_block_start", "index": 4, "content_block": ["type": "tool_use", "id": "toolu_new", "name": "search_mail", "input": [:]]],
            ["type": "content_block_delta", "index": 4, "delta": ["type": "input_json_delta", "partial_json": "{}"]],
            ["type": "content_block_stop", "index": 4],
            ["type": "message_delta", "delta": ["stop_reason": "tool_use"]],
        ]))
        SSEStub.enqueue(status: 200, lines: sseLines(Self.answer("Done.")))
        let added = try await model().respond(messages: [.user("x")], tools: [search], onText: { _ in }, executeTool: { _ in "r" })
        XCTAssertEqual(added.first, .assistant(text: "Let me ", toolCalls: [AgentToolCall(id: "toolu_new", name: "search_mail", argumentsJSON: "{}")]))
        let messages = try XCTUnwrap(try SSEStub.requests[1].sseJSONBody()["messages"] as? [[String: Any]])
        let echoed = try XCTUnwrap(messages[1]["content"] as? [[String: Any]])
        XCTAssertEqual(echoed.map { $0["type"] as? String }, ["text", "fallback", "tool_use"])
    }

    func testRemoteAgentModelPicksTheVendorsModelAndAskMailsModel() {
        let configuration = RemoteAIConfiguration(apiKey: "k", modelID: "", askMailModelID: "claude-sonnet-5-5")
        let anthropic = RemoteAgentModel.make(vendor: .anthropic, configuration: configuration)
        XCTAssertTrue(anthropic is AnthropicChatModel)
        XCTAssertEqual((anthropic as? AnthropicChatModel)?.configuration.modelID, "claude-sonnet-5-5")
        XCTAssertEqual(anthropic.displayName, "Anthropic")
        XCTAssertTrue(anthropic.identity.hasPrefix("anthropic:claude-sonnet-5-5:"))
        XCTAssertFalse(anthropic.identity.contains("k:"))
        XCTAssertTrue(RemoteAgentModel.make(vendor: .openAI, configuration: configuration) is OpenAIChatModel)
        XCTAssertTrue(RemoteAgentModel.make(vendor: .openRouter, configuration: configuration) is OpenRouterChatModel)
        XCTAssertEqual((RemoteAgentModel.make(vendor: .openAI, configuration: RemoteAIConfiguration(apiKey: "k", modelID: ""))
                        as? OpenAIChatModel)?.configuration.modelID, "gpt-6.1-terra")
    }

    static func canonical(_ value: Any) throws -> String {
        String(decoding: try JSONSerialization.data(withJSONObject: value, options: [.sortedKeys]), as: UTF8.self)
    }
}
