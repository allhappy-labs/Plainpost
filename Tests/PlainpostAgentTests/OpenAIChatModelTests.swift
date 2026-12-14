import Foundation
@testable import PlainpostAgent
import PlainpostAI
import PlainpostCore
import XCTest

final class OpenAIChatModelTests: XCTestCase {
    override func setUp() { super.setUp(); SSEStub.reset() }

    private func model() -> OpenAIChatModel {
        let config = URLSessionConfiguration.ephemeral
        config.protocolClasses = [SSEStub.self]
        return OpenAIChatModel(configuration: RemoteAIConfiguration(apiKey: "sk-oa", modelID: "gpt-6.1-sol"),
                               session: URLSession(configuration: config))
    }

    private let search = AgentToolDescriptor(name: "search_mail", title: "Searching mail", description: "Search.",
                                             parameters: .object(["type": .string("object")]))

    private static var reasoning: [String: Any] { ["type": "reasoning", "id": "rs_1", "summary": [], "encrypted_content": "ENC"] }
    private static func call(_ id: String, _ arguments: String) -> [String: Any] {
        ["type": "function_call", "id": "fc_\(id)", "call_id": id, "name": "search_mail", "arguments": arguments, "status": "completed"]
    }

    private static var toolRound: [[String: Any]] { [
        ["type": "response.created", "response": ["status": "in_progress"]],
        ["type": "response.output_item.done", "output_index": 0, "item": reasoning],
        ["type": "response.output_item.added", "output_index": 1, "item": ["type": "function_call", "call_id": "call_a", "name": "search_mail", "arguments": ""]],
        ["type": "response.function_call_arguments.delta", "output_index": 1, "delta": "{\"query\":"],
        ["type": "response.output_item.done", "output_index": 1, "item": call("call_a", #"{"query":"invoice"}"#)],
        ["type": "response.output_item.done", "output_index": 2, "item": call("call_b", #"{"query":"receipt"}"#)],
        ["type": "response.completed", "response": ["status": "completed",
                                                    "output": [reasoning, call("call_a", #"{"query":"invoice"}"#), call("call_b", #"{"query":"receipt"}"#)]]],
    ] }

    private static func answer(_ text: String) -> [[String: Any]] {
        [
            ["type": "response.created", "response": ["status": "in_progress"]],
            ["type": "response.output_text.delta", "output_index": 0, "delta": text],
            ["type": "response.completed", "response": ["status": "completed", "output": [
                ["type": "message", "id": "msg_1", "role": "assistant", "content": [["type": "output_text", "text": text]]],
            ]]],
        ]
    }

    func testToolRoundSendsReasoningAndCallsBackWithTheirOutputs() async throws {
        SSEStub.enqueue(status: 200, lines: sseLines(Self.toolRound))
        SSEStub.enqueue(status: 200, lines: sseLines(Self.answer("Two found.")))
        let streamed = TextCollector()

        let added = try await model().respond(
            messages: [.system("You are Ask Mail."), .user("Find invoices")], tools: [search],
            onText: { await streamed.add($0) }, executeTool: { "out-\($0.id)" }
        )

        let text = await streamed.text
        XCTAssertEqual(text, "Two found.")
        XCTAssertEqual(added, [
            .assistant(text: "", toolCalls: [
                AgentToolCall(id: "call_a", name: "search_mail", argumentsJSON: #"{"query":"invoice"}"#),
                AgentToolCall(id: "call_b", name: "search_mail", argumentsJSON: #"{"query":"receipt"}"#),
            ]),
            .tool(callID: "call_a", name: "search_mail", content: "out-call_a"),
            .tool(callID: "call_b", name: "search_mail", content: "out-call_b"),
            .assistant(text: "Two found.", toolCalls: []),
        ])

        let request = SSEStub.requests[0]
        XCTAssertEqual(request.url?.absoluteString, "https://api.openai.com/v1/responses")
        XCTAssertEqual(request.value(forHTTPHeaderField: "Authorization"), "Bearer sk-oa")
        let first = try request.sseJSONBody()
        XCTAssertEqual(first["instructions"] as? String, "You are Ask Mail.")
        XCTAssertEqual(first["store"] as? Bool, false)
        XCTAssertEqual(first["stream"] as? Bool, true)
        XCTAssertEqual(first["tool_choice"] as? String, "auto")
        XCTAssertEqual(first["input"] as? [[String: String]], [["role": "user", "content": "Find invoices"]])
        let tool = try XCTUnwrap((first["tools"] as? [[String: Any]])?.first)
        XCTAssertEqual(tool["type"] as? String, "function")
        XCTAssertEqual(tool["name"] as? String, "search_mail")
        XCTAssertNil(first["temperature"])

        let input = try XCTUnwrap(try SSEStub.requests[1].sseJSONBody()["input"] as? [[String: Any]])
        XCTAssertEqual(input.map { ($0["type"] as? String) ?? ($0["role"] as? String) },
                       ["user", "reasoning", "function_call", "function_call", "function_call_output", "function_call_output"])
        XCTAssertEqual(input[1]["encrypted_content"] as? String, "ENC")
        XCTAssertEqual(input[4]["call_id"] as? String, "call_a")
        XCTAssertEqual(input[5]["output"] as? String, "out-call_b")
    }

    func testEarlierTurnsBecomeInputItems() {
        let call = AgentToolCall(id: "c1", name: "search_mail", argumentsJSON: "{}")
        let items = OpenAIChatModel.Turn.items(for: [
            .system("S"), .user("Q1"), .assistant(text: "Looking.", toolCalls: [call, AgentToolCall(id: "lost", name: "x", argumentsJSON: "{}")]),
            .tool(callID: "c1", name: "search_mail", content: "r"), .assistant(text: "A1", toolCalls: []), .user("Q2"),
        ])
        XCTAssertEqual(items.map { ($0["type"] as? String) ?? ($0["role"] as? String) },
                       ["user", "assistant", "function_call", "function_call_output", "assistant", "user"])
    }

    func testIncompleteAndFailedRepliesAreTyped() async {
        SSEStub.enqueue(status: 200, lines: sseLines([
            ["type": "response.incomplete", "response": ["status": "incomplete", "incomplete_details": ["reason": "max_output_tokens"], "output": []]],
        ]))
        SSEStub.enqueue(status: 200, lines: sseLines([
            ["type": "response.failed", "response": ["status": "failed", "error": ["code": "rate_limit_exceeded", "message": "slow down"]]],
        ]))
        SSEStub.enqueue(status: 429, lines: [#"{"error":{"message":"You exceeded your current quota","type":"insufficient_quota","code":"insufficient_quota"}}"#])
        for expected in [RemoteAIError.Reason.truncatedBeforeAnswer, .requestFailed(status: 429, message: "slow down"),
                         .requestFailed(status: 402, message: "You exceeded your current quota")] {
            do {
                _ = try await model().respond(messages: [.user("x")], tools: [], onText: { _ in }, executeTool: { _ in "" })
                XCTFail("expected failure")
            } catch {
                XCTAssertEqual((error as? RemoteAIError)?.reason, expected)
            }
        }
    }

    func testAContentFilteredReplyIsFlaggedNotEmpty() async {
        SSEStub.enqueue(status: 200, lines: sseLines([
            ["type": "response.incomplete", "response": ["status": "incomplete", "incomplete_details": ["reason": "content_filter"], "output": []]],
        ]))
        do {
            _ = try await model().respond(messages: [.user("x")], tools: [], onText: { _ in }, executeTool: { _ in "" })
            XCTFail("expected failure")
        } catch {
            XCTAssertEqual((error as? RemoteAIError)?.failure, .flagged)
        }
    }

    func testOutOfRoundsAsksForAnAnswerWithToolsOff() async throws {
        SSEStub.enqueue(status: 200, lines: sseLines(Self.toolRound))
        SSEStub.enqueue(status: 200, lines: sseLines(Self.answer("Here is what I found.")))
        let config = URLSessionConfiguration.ephemeral
        config.protocolClasses = [SSEStub.self]
        let chatModel = OpenAIChatModel(configuration: RemoteAIConfiguration(apiKey: "k", modelID: "m"),
                                        session: URLSession(configuration: config), maxRounds: 1)
        let added = try await chatModel.respond(messages: [.user("x")], tools: [search], onText: { _ in }, executeTool: { _ in "r" })
        XCTAssertEqual(added.last, .assistant(text: "Here is what I found.", toolCalls: []))
        let closing = try SSEStub.requests[1].sseJSONBody()
        XCTAssertEqual(closing["tool_choice"] as? String, "none")
        let last = (closing["input"] as? [[String: Any]])?.last
        XCTAssertEqual(last?["content"] as? String, OpenRouterChatModel.answerNowPrompt)
    }
}
